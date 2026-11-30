package main

import (
	"context"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"time"

	"github.com/tailscale/tailcat"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"tailscale.com/types/key"
	"tailscale.com/types/logger"

	"github.com/knight42/krelay/pkg/kube"
)

// tunnelSession is an established tunnel to a krelay-server. It owns the
// server Job, the tailcat client and their background goroutines.
type tunnelSession struct {
	tc *tailcat.Client
	sj *kube.ServerJob // nil when connecting to an existing server via --server-token
	// podGone reports why the server pod is gone (see watchServerPod).
	podGone <-chan string
	stop    context.CancelFunc
}

// Close stops the session's goroutines, closes the tunnel and deletes the Job.
func (s *tunnelSession) Close() {
	s.stop()
	s.tc.Close()
	if s.sj != nil {
		s.sj.Close()
	}
}

type sessionOptions struct {
	nodeName      string // pins the server Job to this node for SSH
	quietPathLogs bool   // logs tunnel path changes at debug level
}

// startTunnelSession connects to a new krelay-server Job or to the
// --server-token server. The caller must Close it.
func (o *options) startTunnelSession(ctx context.Context, opts sessionOptions) (*tunnelSession, error) {
	// Start loading the DERP map now so the region code is usually ready,
	// at no extra latency, by the time the tunnel logs mention the region.
	regions := startDERPRegionResolver(ctx, http.DefaultClient, o.derpMapURL)

	priv := key.NewNode()
	token := o.serverToken
	var sj *kube.ServerJob
	if token == "" {
		if opts.nodeName != "" {
			restCfg, err := o.cf.ToRESTConfig()
			if err != nil {
				return nil, err
			}
			cs, err := kubernetes.NewForConfig(restCfg)
			if err != nil {
				return nil, err
			}
			// Fail fast on a bad node name: the Job pins the pod via spec.nodeName,
			// which bypasses scheduling, so it would stay Pending forever.
			if _, err := cs.CoreV1().Nodes().Get(ctx, opts.nodeName, metav1.GetOptions{}); err != nil {
				return nil, fmt.Errorf("node %q: %w", opts.nodeName, err)
			}
		}

		var err error
		sj, err = startServer(ctx, o, priv, opts.nodeName)
		if err != nil {
			return nil, err
		}
		tokenCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		token, err = sj.ReadToken(tokenCtx)
		cancel()
		if err != nil {
			sj.Close()
			return nil, fmt.Errorf("read connection token from pod logs: %w", err)
		}
		slog.Debug("Got connection token")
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

	slog.Info("Establishing tunnel to krelay-server")
	establishCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	err := establishTunnel(establishCtx, tc, regions)
	cancel()
	if err != nil {
		tc.Close()
		if sj != nil {
			sj.Close()
		}
		return nil, fmt.Errorf("establish tunnel: %w", err)
	}

	ctx, stop := context.WithCancel(ctx)
	go maintainHeartbeat(ctx, tc)
	go monitorPath(ctx, tc, regions, opts.quietPathLogs)
	return &tunnelSession{tc: tc, sj: sj, podGone: watchServerPod(ctx, sj), stop: stop}, nil
}
