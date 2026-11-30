package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"os"
	"strconv"
	"time"

	"github.com/tailscale/tailcat"
	"tailscale.com/net/socks5"
	"tailscale.com/types/logger"
)

func socksListenAddress(address string, args []string) (string, error) {
	if len(args) > 1 {
		return "", fmt.Errorf("usage: %s socks [PORT]; running a command is not supported", programName())
	}
	if net.ParseIP(address) == nil {
		return "", fmt.Errorf("invalid listen IP address %q", address)
	}
	port := uint64(1080)
	if len(args) == 1 {
		var err error
		port, err = strconv.ParseUint(args[0], 10, 16)
		if err != nil {
			return "", fmt.Errorf("invalid SOCKS port %q: expected 0–65535", args[0])
		}
	}
	return net.JoinHostPort(address, strconv.FormatUint(port, 10)), nil
}

// runSOCKS exposes the existing cluster-side dial protocol as a local SOCKS5
// proxy. Both dialers pass hostnames unchanged so DNS runs in the server pod.
func (o *options) runSOCKS(ctx context.Context, args []string) error {
	addr, err := socksListenAddress(o.address, args)
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w; choose another port or use socks 0", addr, err)
	}
	defer ln.Close()

	s, err := o.startTunnelSession(ctx, sessionOptions{})
	if err != nil {
		return err
	}
	defer s.Close()
	tc := s.tc

	ss := &socks5.Server{
		Logf: logger.WithPrefix(log.Printf, "socks5: "),
		Dialer: func(dialCtx context.Context, network, dest string) (net.Conn, error) {
			// Bound UDP dials too, and cancel pending dials when the proxy stops.
			dialCtx, cancel := context.WithTimeout(dialCtx, 15*time.Second)
			defer cancel()
			stop := context.AfterFunc(ctx, cancel)
			defer stop()
			switch network {
			case "tcp":
				conn, err := dialTunnel(dialCtx, tc, dest)
				if err != nil {
					return nil, err
				}
				return socksTunnelConn{conn}, nil
			case "udp":
				return dialUDPTunnel(dialCtx, tc, dest)
			default:
				return nil, fmt.Errorf("unsupported SOCKS network %q", network)
			}
		},
	}
	stop := context.AfterFunc(ctx, func() { _ = ln.Close() })
	defer stop()
	fmt.Fprintf(os.Stderr, "\nSOCKS5 ready at %s\n  Proxy pod namespace: %s\n  DNS: resolved inside the cluster\n\n  curl --proxy socks5h://%s http://api.%s.svc:8080\n\nPress Ctrl-C to stop and remove the proxy pod.\n\n", ln.Addr(), o.serverNamespace, ln.Addr(), o.serverNamespace)
	slog.Warn("UDP datagrams larger than the tunnel MTU are dropped", slog.Int("maxPayload", tailcat.MaxUDPPayload))
	serveErr := make(chan error, 1)
	go func() { serveErr <- ss.Serve(socksListener{ln}) }()
	select {
	case reason := <-s.podGone:
		return fmt.Errorf("krelay-server pod %s %s", s.sj.PodName, reason)
	case err := <-serveErr:
		if err != nil && ctx.Err() == nil {
			return fmt.Errorf("serve SOCKS5: %w", err)
		}
		return nil
	}
}

// socksListener wraps SOCKS clients so tailscale's SOCKS5 server relays CONNECT
// streams like tailcat.ProxyConns. Its handleTCP returns as soon as either
// io.Copy direction ends and closes both conns, dropping replies to clients
// that half-close; both copies dispatch to socksClientConn's WriteTo/ReadFrom.
type socksListener struct{ net.Listener }

func (l socksListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &socksClientConn{Conn: c, toBackendDone: make(chan struct{}), toClientDone: make(chan struct{})}, nil
}

// socksTunnelConn marks a tunnel conn dialed for CONNECT. Embedding only
// net.Conn hides any WriteTo, so io.Copy from it reaches socksClientConn.ReadFrom.
type socksTunnelConn struct{ net.Conn }

type socksClientConn struct {
	net.Conn
	toBackendDone, toClientDone chan struct{} // closed when that direction's copy ends
}

// WriteTo copies the client's data to w: the client-to-backend direction for
// CONNECT, or draining the control conn for UDP ASSOCIATE.
func (c *socksClientConn) WriteTo(w io.Writer) (int64, error) {
	if t, ok := w.(socksTunnelConn); ok {
		return relayOneWay(t.Conn, c.Conn, c.toBackendDone, c.toClientDone)
	}
	return io.Copy(w, c.Conn)
}

// ReadFrom copies r to the client: the backend-to-client direction for CONNECT.
func (c *socksClientConn) ReadFrom(r io.Reader) (int64, error) {
	if t, ok := r.(socksTunnelConn); ok {
		return relayOneWay(c.Conn, t.Conn, c.toClientDone, c.toBackendDone)
	}
	return io.Copy(c.Conn, r)
}

// relayOneWay copies src to dst. After a clean EOF it half-closes dst and waits
// for the opposite direction; on error it returns at once, and the SOCKS
// server's closing both conns unblocks the opposite direction.
func relayOneWay(dst, src net.Conn, done chan<- struct{}, peerDone <-chan struct{}) (int64, error) {
	n, err := io.Copy(dst, src)
	if err != nil {
		close(done)
		return n, err
	}
	// Like tailcat.ProxyConns, ignore a failed half-close: it only means dst's
	// peer is already gone.
	_ = dst.(interface{ CloseWrite() error }).CloseWrite()
	close(done)
	<-peerDone
	return n, nil
}
