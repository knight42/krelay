package main

import (
	"log/slog"
	"net"

	"k8s.io/streaming/pkg/httpstream"

	"github.com/knight42/krelay/pkg/protocol"
	"github.com/knight42/krelay/pkg/slogutil"
)

func handleUDPConn(clientConn net.PacketConn, cliAddr net.Addr, dataCh chan []byte, untrack func(), serverConn httpstream.Connection, dstAddrPort protocol.AddrPort) {
	requestID := protocol.NewRequestID()
	l := slog.With(slog.String(slogutil.KeyRequestID, requestID))
	defer l.Debug("handleUDPConn exit")
	defer untrack()
	l.Info("Handling udp connection",
		slog.String(slogutil.KeyDestAddr, dstAddrPort.String()),
		slog.String(slogutil.KeyLocalAddr, clientConn.LocalAddr().String()),
		slog.String("clientAddr", cliAddr.String()),
	)

	dataStream, errorChan, err := createStream(serverConn, requestID)
	if err != nil {
		l.Error("Fail to create stream", slogutil.Error(err))
		return
	}

	hdr := protocol.Header{
		RequestID: requestID,
		Protocol:  protocol.UDP,
		Port:      dstAddrPort.Port(),
		Addr:      dstAddrPort.Addr(),
	}
	_, err = dataStream.Write(hdr.Marshal())
	if err != nil {
		l.Error("Fail to write header", slogutil.Error(err))
		return
	}

	var ack protocol.Acknowledgement
	err = ack.FromReader(dataStream)
	if err != nil {
		l.Error("Fail to receive ack", slogutil.Error(err))
		return
	}
	if ack.Code != protocol.AckCodeOK {
		l.Error("Fail to connect", slogutil.Error(ack.Code))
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
			if _, err := dataStream.Write(data); err != nil {
				return
			}
		}
	}()

	go func() {
		defer l.Debug("Server close connection")
		defer close(upClosed)

		buf := make([]byte, protocol.MaxUDPFrameLen)
		for {
			n, err := protocol.ReadUDPFrame(dataStream, buf)
			if err != nil {
				return
			}

			_, err = clientConn.WriteTo(buf[:n], cliAddr)
			if err != nil {
				return
			}
		}
	}()

	// always expect something on errorChan (it may be nil)
	err = <-errorChan
	if err != nil {
		l.Error("Unexpected error from stream", slogutil.Error(err))
	}
}
