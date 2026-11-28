package main

import (
	"errors"
	"io"
	"log/slog"
	"net"

	"github.com/knight42/krelay/pkg/protocol"
	"github.com/knight42/krelay/pkg/slogutil"
	"github.com/knight42/krelay/pkg/tunnel"
)

func handleTCPConn(clientConn net.Conn, t *tunnel.Tunnel, dstAddrPort protocol.AddrPort) {
	defer clientConn.Close()

	requestID := protocol.NewRequestID()
	l := slog.With(slog.String(slogutil.KeyRequestID, requestID))
	defer l.Debug("handleTCPConn exit")
	l.Info("Handling tcp connection",
		slog.String(slogutil.KeyDestAddr, dstAddrPort.String()),
		slog.String(slogutil.KeyLocalAddr, clientConn.LocalAddr().String()),
		slog.String("clientAddr", clientConn.RemoteAddr().String()),
	)

	stream, err := t.Dial(requestID, protocol.TCP, dstAddrPort)
	if err != nil {
		l.Error("Fail to dial", slogutil.Error(err))
		return
	}

	localError := make(chan struct{})
	remoteDone := make(chan struct{})

	go func() {
		// Copy from the remote side to the local port.
		if _, err := io.Copy(clientConn, stream); err != nil && !errors.Is(err, net.ErrClosed) {
			l.Error("Fail to copy from remote stream to local connection", slogutil.Error(err))
		}

		// inform the select below that the remote copy is done
		close(remoteDone)
	}()

	go func() {
		// inform server we're not sending any more data after copy unblocks
		defer func() { _ = stream.CloseWrite() }()

		// Copy from the local port to the remote side.
		if _, err := io.Copy(stream, clientConn); err != nil && !errors.Is(err, net.ErrClosed) {
			l.Error("Fail to copy from local connection to remote stream", slogutil.Error(err))
			// break out of the select below without waiting for the other copy to finish
			close(localError)
		}
	}()

	// wait for either a local->remote error or for copying from remote->local to finish
	select {
	case <-remoteDone:
	case <-localError:
	}

	if err := stream.Close(); err != nil {
		l.Error("Unexpected error from stream", slogutil.Error(err))
	}
}
