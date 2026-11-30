package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	gossh "golang.org/x/crypto/ssh"
	"golang.org/x/term"
)

const serverSSHPort = 22

// exitCodeError carries a remote command's exit status so main can exit with
// the same code, letting callers script against `kubectl relay ssh/NODE -- CMD`
// exactly like ssh.
type exitCodeError struct{ code int }

func (e exitCodeError) Error() string {
	return fmt.Sprintf("remote command exited with code %d", e.code)
}

// runSSH implements `kubectl relay ssh/NODE [-- COMMAND]`. It connects to the
// built-in SSH server of a krelay-server pod scheduled on the target node
// (privileged + hostPID), which uses nsenter to run sessions in the host
// namespaces. Without a command it opens an interactive shell on the local
// terminal; with a command it runs it and propagates the exit code, like ssh.
//
// The connection normally goes through the shared mux daemon (see sshmux.go);
// with --control-persist=0 or --server-token this process establishes its own
// tunnel and tears it down on exit.
func (o *options) runSSH(ctx context.Context, nodeName, command string) error {
	return o.withSSHConn(ctx, nodeName, func(conn net.Conn) error {
		if command != "" {
			return runSSHExec(ctx, conn, command, os.Stdin, os.Stdout, os.Stderr)
		}
		return runSSHShell(ctx, conn)
	})
}

// withSSHConn shares tunnel ownership and cleanup between SSH and file copies.
func (o *options) withSSHConn(ctx context.Context, nodeName string, run func(net.Conn) error) error {
	if o.controlPersist > 0 && o.serverToken == "" {
		conn, err := o.muxDial(ctx, nodeName)
		if err != nil {
			return err
		}
		defer conn.Close()
		return run(conn)
	}
	tn, err := o.startTunnelSession(ctx, sessionOptions{nodeName: nodeName, quietPathLogs: true})
	if err != nil {
		return err
	}
	defer tn.Close()
	dialCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	conn, err := tn.tc.DialTCPPort(dialCtx, serverSSHPort)
	cancel()
	if err != nil {
		return fmt.Errorf("dial SSH port on krelay-server: %w", err)
	}
	defer conn.Close()
	return run(conn)
}

// sshClientConfig returns the client config for the krelay-server SSH server.
// Host key verification is deliberately skipped: the transport is already
// end-to-end encrypted and keyed to this client, and the server generates a
// fresh host key on every run and accepts any client, so the SSH layer
// carries no trust of its own.
func sshClientConfig() *gossh.ClientConfig {
	return &gossh.ClientConfig{
		// The username is ignored by the server (nsenter always lands in
		// the host namespaces as root).
		User:            "root",
		HostKeyCallback: gossh.InsecureIgnoreHostKey(),
	}
}

// newSSHClient performs the SSH handshake over conn and returns a client that
// owns conn; the caller must Close it. Until then, canceling ctx (SIGINT,
// SIGTERM) closes conn: the only way to interrupt the handshake and session
// calls, which all block on conn I/O.
func newSSHClient(ctx context.Context, conn net.Conn) (*gossh.Client, error) {
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	cc, chans, reqs, err := gossh.NewClientConn(conn, "krelay-server", sshClientConfig())
	if err != nil {
		stop()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("SSH handshake canceled: %w", ctxErr)
		}
		return nil, fmt.Errorf("SSH handshake: %w", err)
	}
	client := gossh.NewClient(cc, chans, reqs)
	go func() {
		_ = client.Wait()
		stop()
	}()
	return client, nil
}

// runSSHExec runs one command on the node over an established SSH transport,
// keeping stdout and stderr separate and reporting the remote exit status as
// an exitCodeError. No PTY is allocated, mirroring `ssh HOST COMMAND`.
// Canceling ctx (Ctrl-C, SIGTERM) interrupts sess.Run by closing the
// transport and yields a non-zero exit.
func runSSHExec(ctx context.Context, conn net.Conn, command string, stdin io.Reader, stdout, stderr io.Writer) error {
	client, err := newSSHClient(ctx, conn)
	if err != nil {
		return err
	}
	defer client.Close()

	sess, err := client.NewSession()
	if err != nil {
		return fmt.Errorf("open SSH session: %w", err)
	}
	defer sess.Close()

	// Stdin goes through a pipe instead of sess.Stdin: the session's own
	// stdin copier is waited on by sess.Wait, which would then block on a
	// pending stdin read after the remote command exits.
	inPipe, err := sess.StdinPipe()
	if err != nil {
		return err
	}
	go func() {
		_, _ = io.Copy(inPipe, stdin)
		_ = inPipe.Close()
	}()
	sess.Stdout = stdout
	sess.Stderr = stderr

	err = sess.Run(command)
	// A command that completed (err == nil or a remote exit status) before
	// the cancellation raced in still reports its real outcome.
	var exitErr *gossh.ExitError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &exitErr):
		return exitCodeError{code: exitErr.ExitStatus()}
	case ctx.Err() != nil:
		return fmt.Errorf("session canceled: %w", ctx.Err())
	default:
		return fmt.Errorf("run remote command: %w", err)
	}
}

// runSSHShell opens an interactive shell on the node using an in-process SSH
// client over the given connection.
func runSSHShell(ctx context.Context, conn net.Conn) error {
	client, err := newSSHClient(ctx, conn)
	if err != nil {
		return err
	}
	defer client.Close()

	sess, err := client.NewSession()
	if err != nil {
		return fmt.Errorf("open SSH session: %w", err)
	}
	defer sess.Close()

	// Stdin goes through a pipe instead of sess.Stdin: the session's own
	// stdin copier is waited on by sess.Wait, which would then block on a
	// pending os.Stdin read after the remote shell exits.
	stdin, err := sess.StdinPipe()
	if err != nil {
		return err
	}
	go func() {
		_, _ = io.Copy(stdin, os.Stdin)
		_ = stdin.Close()
	}()
	sess.Stdout = os.Stdout
	sess.Stderr = os.Stderr

	if fd := int(os.Stdin.Fd()); term.IsTerminal(fd) {
		oldState, err := term.MakeRaw(fd)
		if err != nil {
			return fmt.Errorf("set raw terminal: %w", err)
		}
		defer term.Restore(fd, oldState) //nolint:errcheck

		width, height, err := term.GetSize(fd)
		if err != nil {
			width, height = 80, 24
		}
		termType := os.Getenv("TERM")
		if termType == "" {
			termType = "xterm"
		}
		// The server ignores terminal modes (it applies the pty defaults).
		if err := sess.RequestPty(termType, height, width, gossh.TerminalModes{}); err != nil {
			return fmt.Errorf("request pty: %w", err)
		}

		winch := make(chan os.Signal, 1)
		signal.Notify(winch, syscall.SIGWINCH)
		defer signal.Stop(winch)
		go func() {
			for range winch {
				if w, h, err := term.GetSize(fd); err == nil {
					_ = sess.WindowChange(h, w)
				}
			}
		}()
	}

	if err := sess.Shell(); err != nil {
		return fmt.Errorf("start remote shell: %w", err)
	}

	done := make(chan error, 1)
	go func() { done <- sess.Wait() }()
	select {
	case <-ctx.Done():
		return nil
	case err := <-done:
		var exitErr *gossh.ExitError
		if err == nil || errors.As(err, &exitErr) {
			// The shell's own exit status is not a krelay failure.
			return nil
		}
		return fmt.Errorf("SSH session: %w", err)
	}
}

// parseSSHTarget extracts the node name from an "ssh/NODE" argument.
func parseSSHTarget(arg string) (nodeName string, isSSH bool) {
	typ, name, ok := strings.Cut(arg, "/")
	if !ok || name == "" {
		return "", false
	}
	if !strings.EqualFold(typ, "ssh") {
		return "", false
	}
	return name, true
}
