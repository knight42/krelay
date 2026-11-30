// Command krelay is a standalone CLI and kubectl plugin that forwards local TCP/UDP
// ports to targets reachable from inside a Kubernetes cluster. It launches a
// krelay-server Job in the cluster and exchanges traffic with it over a
// tailcat (WireGuard + DERP) tunnel, bypassing the apiserver for data.
package main

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/tailscale/tailcat"
	"k8s.io/cli-runtime/pkg/genericclioptions"
	"k8s.io/client-go/kubernetes"
	_ "k8s.io/client-go/plugin/pkg/client/auth"
	"tailscale.com/tailcfg"
	"tailscale.com/types/key"
	"tailscale.com/types/logger"

	"github.com/knight42/krelay/pkg/kube"
	"github.com/knight42/krelay/pkg/ports"
	"github.com/knight42/krelay/pkg/resolver"
)

var (
	version = "dev"
	commit  = "unknown"
	date    = "unknown"
)

type options struct {
	standalone bool
	cf         *genericclioptions.ConfigFlags

	printVersion     bool
	address          string
	targetsFile      string
	serverImage      string
	serverPullPolicy string
	serverNamespace  string
	derpMapURL       string
	// serverToken, if set, skips creating the server Job and connects to an
	// already-running krelay-server. Intended for development and testing.
	serverToken string
	verbosity   int

	// controlPersist is how long the SSH mux daemon outlives its last
	// session; 0 disables the daemon entirely.
	controlPersist time.Duration
	// sshMux marks this process as the mux daemon (internal, see sshmux.go).
	sshMux bool
	// flags is the parsed command line, used to re-exec the mux daemon with
	// the same settings.
	flags *pflag.FlagSet
}

// derpMapArg returns the krelay-server flag conveying the DERP map choice.
// A file:// URL names a file on this machine, which the server pod cannot
// read, so its contents are validated and passed inline instead of the URL.
func derpMapArg(derpMapURL string) (string, error) {
	path, ok := strings.CutPrefix(derpMapURL, "file://")
	if !ok {
		return "--derp-map-url=" + derpMapURL, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read DERP map %s: %w", derpMapURL, err)
	}
	// Validate here: a bad map would otherwise only surface as a server
	// pod crash after the Job is created.
	var dm tailcfg.DERPMap
	if err := json.Unmarshal(data, &dm); err != nil {
		return "", fmt.Errorf("invalid DERP map JSON in %s: %w", path, err)
	}
	if len(dm.Regions) == 0 {
		return "", fmt.Errorf("DERP map %s has no regions", path)
	}
	compact := jsontext.Value(data)
	if err := compact.Compact(); err != nil {
		return "", fmt.Errorf("invalid DERP map JSON in %s: %w", path, err)
	}
	return "--derp-map-json=" + string(compact), nil
}

// startServer creates the krelay-server Job and returns the ServerJob handle.
// When nodeName is non-empty, the pod is scheduled on that node with hostPID
// and privileged access for SSH mode. The caller must Close it when done.
func startServer(ctx context.Context, o *options, priv key.NodePrivate, nodeName string) (*kube.ServerJob, error) {
	restCfg, err := o.cf.ToRESTConfig()
	if err != nil {
		return nil, err
	}
	cs, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		return nil, err
	}
	derpArg, err := derpMapArg(o.derpMapURL)
	if err != nil {
		return nil, err
	}
	args := []string{
		"--allowed-client=" + priv.Public().String(),
		derpArg,
	}
	if nodeName != "" {
		args = append(args, "--ssh")
	}
	return kube.RunServerJob(ctx, cs, kube.ServerOptions{
		Namespace:  o.serverNamespace,
		Image:      o.serverImage,
		PullPolicy: o.serverPullPolicy,
		Args:       args,
		NodeName:   nodeName,
	})
}

// pluginMode parses the kubectl plugin's flat syntax: `socks [PORT]`,
// `ssh/NODE [-- COMMAND]`, or port forwarding.
func (o *options) pluginMode(ctx context.Context, cmd *cobra.Command, args []string) error {
	if len(args) > 0 && args[0] == "socks" {
		return o.socksMode(ctx, cmd, args[1:])
	}
	if len(args) > 0 {
		if nodeName, ok := parseSSHTarget(args[0]); ok {
			return o.sshMode(ctx, nodeName, args[1:])
		}
	}
	return o.forwardMode(ctx, cmd, args)
}

func (o *options) forwardMode(ctx context.Context, _ *cobra.Command, args []string) error {
	namespace, _, err := o.cf.ToRawKubeConfigLoader().Namespace()
	if err != nil {
		return fmt.Errorf("get namespace: %w", err)
	}
	return o.runPortForward(ctx, args, namespace)
}

// sshMode serves nodeName as the mux daemon when re-executed with --ssh-mux.
// Otherwise, like ssh, the command words are joined into one command line for
// the remote shell; none opens an interactive shell.
func (o *options) sshMode(ctx context.Context, nodeName string, command []string) error {
	if o.sshMux {
		return o.runSSHMux(ctx, nodeName)
	}
	return o.runSSH(ctx, nodeName, strings.Join(command, " "))
}

func (o *options) socksMode(ctx context.Context, cmd *cobra.Command, args []string) error {
	if cmd.Flags().Changed("namespace") {
		return errors.New("-n/--namespace does not apply to SOCKS mode; use --server.namespace for the proxy pod namespace")
	}
	if cmd.Flags().Changed("file") {
		return errors.New("-f/--file cannot be combined with SOCKS mode")
	}
	return o.runSOCKS(ctx, args)
}

func (o *options) runPortForward(ctx context.Context, args []string, namespace string) error {
	var err error
	var specs []targetSpec
	if o.targetsFile != "" {
		if len(args) != 0 {
			return errors.New("a targets file and TYPE/NAME with ports cannot be specified at the same time")
		}
		specs, err = parseTargetsFile(o.targetsFile, namespace, o.address)
		if err != nil {
			return err
		}
	} else {
		if len(args) < 2 {
			return errors.New("TYPE/NAME and a list of ports are required")
		}
		specs = []targetSpec{{
			resource:   args[0],
			ports:      args[1:],
			namespace:  namespace,
			listenAddr: o.address,
		}}
	}

	restCfg, err := o.cf.ToRESTConfig()
	if err != nil {
		return err
	}
	cs, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		return err
	}

	var fwds []*forwarder
	for _, spec := range specs {
		t, err := resolver.ParseTarget(spec.resource, spec.namespace)
		if err != nil {
			return err
		}
		getter, namedPorts, err := resolver.Resolve(ctx, cs, t)
		if err != nil {
			return fmt.Errorf("resolve %s: %w", spec.resource, err)
		}
		pairs, err := ports.Parse(spec.ports, namedPorts)
		if err != nil {
			return fmt.Errorf("parse ports of %s: %w", spec.resource, err)
		}
		for _, pair := range pairs {
			fwds = append(fwds, &forwarder{
				target:     t,
				getter:     getter,
				ports:      pair,
				listenAddr: spec.listenAddr,
			})
		}
	}

	bound := 0
	for _, f := range fwds {
		if err := f.listen(); err != nil {
			slog.Error("Fail to listen", slog.String("address", f.listenAddr), slog.Any("port", f.ports.Local), slog.Any("error", err))
			continue
		}
		defer f.close()
		bound++
	}
	if bound == 0 {
		return errors.New("unable to listen on any of the requested ports")
	}
	for _, f := range fwds {
		if f.bound() && f.ports.Proto == ports.ProtocolUDP {
			// Measured behavior, not just documentation: oversized datagrams
			// are dropped silently on both the direct and the DERP path.
			slog.Warn("UDP datagrams larger than the tunnel MTU are dropped",
				slog.Int("maxPayload", tailcat.MaxUDPPayload))
			break
		}
	}

	// Start loading the DERP map now so the region code is usually ready,
	// at no extra latency, by the time the tunnel logs mention the region.
	regions := startDERPRegionResolver(ctx, http.DefaultClient, o.derpMapURL)

	priv := key.NewNode()
	token := o.serverToken
	var sj *kube.ServerJob
	if token == "" {
		sj, err = startServer(ctx, o, priv, "")
		if err != nil {
			return err
		}
		defer sj.Close()

		tokenCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		token, err = sj.ReadToken(tokenCtx)
		cancel()
		if err != nil {
			return fmt.Errorf("read connection token from pod logs: %w", err)
		}
		slog.Debug("Got connection token", slog.String("token", token))
	}

	tcLogf := logger.Discard
	if o.verbosity >= 5 {
		tcLogf = logger.WithPrefix(log.Printf, "tailcat: ")
	}
	tc := &tailcat.Client{
		Server: tailcat.Addr(token),
		Key:    priv,
		Logf:   tcLogf,
	}
	defer tc.Close()

	slog.Info("Establishing tunnel to krelay-server")
	establishCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	err = establishTunnel(establishCtx, tc, regions)
	cancel()
	if err != nil {
		return fmt.Errorf("establish tunnel: %w", err)
	}

	// Canceled on return before the listeners close, so accept loops exit quietly.
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	podGone := watchServerPod(ctx, sj)
	go maintainHeartbeat(ctx, tc)
	go monitorPath(ctx, tc, regions, false)
	for _, f := range fwds {
		if f.bound() {
			go f.run(ctx, tc)
		}
	}

	select {
	case <-ctx.Done():
		return nil
	case reason := <-podGone:
		return fmt.Errorf("krelay-server pod %s %s", sj.PodName, reason)
	}
}

func newCommand(name string) *cobra.Command {
	o := options{
		standalone: filepath.Base(name) == "krelay",
		cf:         genericclioptions.NewConfigFlags(true),
		// Set here, not only by the flag: krelay port-forward and socks send
		// the DERP map to the server without accepting --derp-map-url.
		derpMapURL: tailcat.DefaultDERPMapURL,
	}

	c := cobra.Command{
		Use: fmt.Sprintf("%s TYPE/NAME [options] [LOCAL_PORT:]REMOTE_PORT [...[LOCAL_PORT_N:]REMOTE_PORT_N]", displayName(name)),
		Long: `Forward local TCP/UDP ports to a pod, service, workload, IP or hostname
reachable from inside the cluster, run a local SOCKS5 proxy, or SSH into a cluster node.

Traffic flows over an end-to-end encrypted tailcat (WireGuard) tunnel
between this machine and a short-lived krelay-server pod, instead of
through the Kubernetes apiserver.

SOCKS mode (socks [PORT]):
  Listen on 127.0.0.1:1080 by default (PORT=0 picks an available port).
  Supports TCP CONNECT and UDP ASSOCIATE; hostnames resolve in the server
  pod. Use --server.namespace to select its namespace and --address to
  change the local bind address. Ctrl-C stops the proxy and removes the Job.

SSH mode (ssh/NODE [-- COMMAND]):
  Creates a privileged pod on the target node and uses nsenter to enter
  the host namespaces — like kubectl node-shell, but over WireGuard.
  Without a command it opens an interactive root shell; with a command
  it runs it and exits with the remote exit code, like ssh.

  Sessions to the same node share one server pod and tunnel through a
  background mux daemon (à la ssh ControlMaster), so repeated commands
  skip pod creation and tunnel setup. The daemon exits and deletes the
  pod after --control-persist without sessions.`,
		Example:      example(displayName(name)),
		Args:         cobra.ArbitraryArgs,
		RunE:         o.runE(o.pluginMode),
		SilenceUsage: true,
	}
	if !o.standalone {
		flags := c.Flags()
		flags.SortFlags = false
		o.addFlags(flags, flags, flags)
		return &c
	}

	c.Use = "krelay COMMAND"
	c.Long = "Forward ports, SSH into cluster nodes, copy files, or run a SOCKS5 proxy over an encrypted tunnel."
	c.Example = `  krelay port-forward svc/nginx 8080:80
  krelay ssh my-node-01
  krelay ssh my-node-01 -- journalctl -u kubelet -n 50
  krelay socks 1080`
	c.Args = cobra.NoArgs
	c.RunE = func(cmd *cobra.Command, _ []string) error {
		if o.printVersion {
			return writeVersion(cmd.OutOrStdout())
		}
		return cmd.Help()
	}
	forwardCmd := &cobra.Command{
		Use:   "port-forward TYPE/NAME [LOCAL_PORT:]REMOTE_PORT [...]",
		Short: "Forward local TCP/UDP ports into the cluster",
		RunE:  o.runE(o.forwardMode),
	}
	sshCmd := &cobra.Command{
		Use:   "ssh NODE [-- COMMAND]",
		Short: "Open a node shell or execute a command",
		Args:  cobra.MinimumNArgs(1),
		RunE: o.runE(func(ctx context.Context, _ *cobra.Command, args []string) error {
			return o.sshMode(ctx, args[0], args[1:])
		}),
	}
	socksCmd := &cobra.Command{
		Use:   "socks [PORT]",
		Short: "Run a local SOCKS5 proxy",
		RunE:  o.runE(o.socksMode),
	}
	recursive := false
	cpCmd := &cobra.Command{
		Use:     "cp [-r] SOURCE DESTINATION",
		Short:   "Copy files between this machine and a cluster node",
		Long:    "Copy files or directories over SSH. Exactly one path must use NODE:PATH.\nAn existing destination directory receives the source basename. Requires an SFTP-capable krelay-server image.",
		Example: "  krelay cp ./file node:/tmp/file\n  krelay cp node:/tmp/file ./file\n  krelay cp -r ./dir node:/tmp/",
		Args:    cobra.ExactArgs(2),
		RunE: o.runE(func(ctx context.Context, _ *cobra.Command, args []string) error {
			return o.runCopy(ctx, args[0], args[1], recursive)
		}),
	}
	cpCmd.Flags().BoolVarP(&recursive, "recursive", "r", false, "Copy directories recursively.")

	sshFlags := pflag.NewFlagSet("ssh", pflag.ContinueOnError)
	c.PersistentFlags().SortFlags = false
	o.addFlags(c.PersistentFlags(), forwardCmd.Flags(), sshFlags)
	sshCmd.Flags().AddFlagSet(sshFlags)
	cpCmd.Flags().AddFlagSet(sshFlags)
	c.AddCommand(forwardCmd, sshCmd, socksCmd, cpCmd)
	return &c
}

// addFlags defines every flag once, on the flag set of the commands that
// accept it: global flags apply to all commands, forward flags to port
// forwarding, and ssh flags to SSH sessions (ssh and cp). The plugin passes
// its single flag set for all three.
func (o *options) addFlags(global, forward, ssh *pflag.FlagSet) {
	global.StringVar(o.cf.KubeConfig, "kubeconfig", *o.cf.KubeConfig, "Path to the kubeconfig file to use for CLI requests.")
	global.StringVarP(o.cf.Namespace, "namespace", "n", *o.cf.Namespace, "If present, the namespace scope for this CLI request.")
	global.StringVar(o.cf.Context, "context", *o.cf.Context, "The name of the kubeconfig context to use.")
	global.StringVar(o.cf.ClusterName, "cluster", *o.cf.ClusterName, "The name of the kubeconfig cluster to use.")
	global.BoolVarP(&o.printVersion, "version", "V", false, "Print version info and exit.")
	global.StringVarP(&o.address, "address", "l", "127.0.0.1", "Address to listen on. Only accepts IP addresses as a value.")
	forward.StringVarP(&o.targetsFile, "file", "f", "", "Forward to the targets specified in the given file, with one target per line. \"-\" reads from stdin.")
	global.StringVar(&o.serverImage, "server.image", "ghcr.io/knight42/krelay-server:v2", "The krelay-server image to use.")
	global.StringVar(&o.serverPullPolicy, "server.pull-policy", "IfNotPresent", "Image pull policy of the krelay-server pod.")
	global.StringVar(&o.serverNamespace, "server.namespace", "default", "Namespace to create the krelay-server Job in.")
	ssh.StringVar(&o.derpMapURL, "derp-map-url", tailcat.DefaultDERPMapURL, "URL of the DERP map used to bootstrap the tunnel. Point this at your own DERP deployment to avoid third-party relays. A file:// URL is read locally and its contents are sent to the server pod.")
	ssh.DurationVar(&o.controlPersist, "control-persist", 10*time.Minute, "In SSH mode, how long the background mux daemon keeps the server pod and tunnel alive after the last session. 0 gives each invocation its own short-lived server instead.")
	global.IntVarP(&o.verbosity, "v", "v", 3, "Number for the log level verbosity. The bigger the more verbose.")
	global.StringVar(&o.serverToken, "server-token", "", "Connect to an existing krelay-server using this token instead of creating one.")
	_ = global.MarkHidden("server-token")
	global.BoolVar(&o.sshMux, "ssh-mux", false, "Run as the SSH mux daemon (internal).")
	_ = global.MarkHidden("ssh-mux")
}

// runE returns a cobra RunE that handles --version, applies the logging
// flags, and runs mode until SIGINT or SIGTERM.
func (o *options) runE(mode func(ctx context.Context, cmd *cobra.Command, args []string) error) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		if o.printVersion {
			return writeVersion(cmd.OutOrStdout())
		}
		o.flags = cmd.Flags()
		slog.SetLogLoggerLevel(logLevel(o.verbosity))
		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer cancel()
		return mode(ctx, cmd, args)
	}
}

func writeVersion(w io.Writer) error {
	err := json.MarshalWrite(w, struct {
		Version   string
		Commit    string
		BuildDate string
	}{version, commit, date})
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(w)
	return err
}

func main() {
	c := newCommand(os.Args[0])
	// Remote exit statuses are returned silently, like OpenSSH.
	c.SilenceErrors = true
	if err := c.Execute(); err != nil {
		if ec, ok := errors.AsType[exitCodeError](err); ok {
			os.Exit(ec.code)
		}
		fmt.Fprintln(os.Stderr, "Error:", err)
		os.Exit(1)
	}
}

func programName() string {
	return displayName(os.Args[0])
}

func displayName(argv0 string) string {
	name := filepath.Base(argv0)
	if name == "kubectl-relay" {
		return "kubectl relay"
	}
	return name
}

func example(name string) string {
	return fmt.Sprintf(`  # Forward local port 8080 to port 80 of service "nginx"
  %[1]s svc/nginx 8080:80

  # Forward local port 6379 to a hostname resolved inside the cluster
  %[1]s host/redis.cn-north-1.cache.amazonaws.com 6379

  # Forward local port 5000 to port 5000 of deployment "backend",
  # surviving rolling updates
  %[1]s deploy/backend 5000

  # Forward local port 5353 to port 53 of the IP 10.96.0.10
  %[1]s ip/10.96.0.10 5353:53

  # Start a local SOCKS5 proxy with cluster-side DNS
  %[1]s socks

  # Open a root shell on a cluster node
  %[1]s ssh/my-node-01

  # Run a single command on a cluster node, like ssh
  %[1]s ssh/my-node-01 -- journalctl -u kubelet -n 50

  # Forward multiple targets defined in a file
  %[1]s -f targets.txt`, name)
}

func logLevel(verbosity int) slog.Level {
	switch {
	case verbosity >= 4:
		return slog.LevelDebug
	case verbosity == 3:
		return slog.LevelInfo
	case verbosity == 2:
		return slog.LevelWarn
	default:
		return slog.LevelError
	}
}
