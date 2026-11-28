package main

import (
	"log/slog"
	"net"

	"github.com/knight42/krelay/pkg/protocol"
	"github.com/knight42/krelay/pkg/slogutil"
	"github.com/knight42/krelay/pkg/tunnel"
)

func handleUDPConn(clientConn net.PacketConn, cliAddr net.Addr, dataCh chan []byte, untrack func(), t *tunnel.Tunnel, dstAddrPort protocol.AddrPort) {
	requestID := protocol.NewRequestID()
	l := slog.With(slog.String(slogutil.KeyRequestID, requestID))
	defer l.Debug("handleUDPConn exit")
	defer untrack()
	l.Info("Handling udp connection",
		slog.String(slogutil.KeyDestAddr, dstAddrPort.String()),
		slog.String(slogutil.KeyLocalAddr, clientConn.LocalAddr().String()),
		slog.String("clientAddr", cliAddr.String()),
	)

	stream, err := t.Dial(requestID, protocol.UDP, dstAddrPort)
	if err != nil {
		l.Error("Fail to dial", slogutil.Error(err))
		return
	}

	upClosed := make(chan struct{})
	go func() {
		var (
			data []byte
			ok   bool
		)
		for {
			select {
			case data, ok = <-dataCh:
				if !ok {
					return
				}
			case <-upClosed:
				return
			}
			if _, err := stream.Write(data); err != nil {
				return
			}
		}
	}()

	// Relay replies until the server ends the session.
	buf := make([]byte, protocol.MaxUDPFrameLen)
	for {
		n, err := protocol.ReadUDPFrame(stream, buf)
		if err != nil {
			break
		}
		if _, err := clientConn.WriteTo(buf[:n], cliAddr); err != nil {
			break
		}
	}
	l.Debug("Server close connection")
	close(upClosed)

	if err := stream.Close(); err != nil {
		l.Error("Unexpected error from stream", slogutil.Error(err))
	}
}
