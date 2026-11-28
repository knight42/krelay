package main

import (
	"io"
	"log/slog"
	"net"
	"sync"
	"time"

	"github.com/knight42/krelay/pkg/protocol"
	"github.com/knight42/krelay/pkg/slogutil"
)

const tcpBufferSize = 32768

var (
	tcpPool = newBufferPool(tcpBufferSize)
	udpPool = newBufferPool(protocol.MaxUDPFrameLen)
)

// This does the actual data transfer.
// The broker only closes the Read side.
func tcpBroker(dst, src net.Conn, srcClosed chan struct{}) {
	defer src.Close()
	bufPtr := tcpPool.Get().(*[]byte)
	defer tcpPool.Put(bufPtr)

	buf := *bufPtr
	// We can handle errors in a finer-grained manner by inlining io.Copy (it's
	// simple, and we drop the ReaderFrom or WriterTo checks for
	// net.Conn->net.Conn transfers, which aren't needed). This would also let
	// us adjust buffer size.
	_, _ = io.CopyBuffer(dst, src, buf)

	close(srcClosed)
}

// proxyTCP is excerpt from https://stackoverflow.com/a/27445109/4725840
func proxyTCP(reqID string, downConn, upConn *net.TCPConn) {
	l := slog.With(slog.String(slogutil.KeyRequestID, reqID))
	defer l.Debug("proxyTCP exit")

	// channels to wait on the close event for each connection
	upClosed := make(chan struct{})
	downClosed := make(chan struct{})

	go tcpBroker(upConn, downConn, downClosed)
	go tcpBroker(downConn, upConn, upClosed)

	// wait for one half of the proxy to exit, then trigger a shutdown of the
	// other half by calling CloseRead(). This will break the read loop in the
	// broker and allow us to fully close the connection cleanly without a
	// "use of closed network connection" error.
	var waitFor chan struct{}
	select {
	case <-downClosed:
		l.Debug("Client close connection")
		// the client closed first and any more packets from the server aren't
		// useful, so we can optionally SetLinger(0) here to recycle the port
		// faster.
		_ = upConn.SetLinger(0)
		_ = upConn.CloseRead()
		waitFor = upClosed
	case <-upClosed:
		l.Debug("Server close connection")
		_ = downConn.CloseRead()
		waitFor = downClosed
	}

	// Wait for the other connection to close.
	// This "waitFor" pattern isn't required, but gives us a way to track the
	// connection and ensure all copies terminate correctly; we can trigger
	// stats on entry and deferred exit of this function.
	<-waitFor
}

func proxyUDP(reqID string, downConn *net.TCPConn, upConn net.Conn) {
	l := slog.With(slog.String(slogutil.KeyRequestID, reqID))
	defer l.Debug("proxyUDP exit")

	downClosed := make(chan struct{})
	upClosed := make(chan struct{})

	const (
		idleTimeout = time.Second * 110
		readTimeout = time.Second * 5
	)

	a := newAlarm(idleTimeout)
	a.Start()

	go func() {
		bufPtr := udpPool.Get().(*[]byte)
		defer udpPool.Put(bufPtr)
		defer close(downClosed)

		buf := *bufPtr
		for {
			_ = downConn.SetReadDeadline(time.Now().Add(readTimeout))
			n, err := protocol.ReadUDPFrame(downConn, buf)
			if err != nil {
				if isTimeoutError(err) && !a.Done() {
					continue
				}
				return
			}
			_, err = upConn.Write(buf[:n])
			if err != nil {
				return
			}
			a.Reset()
		}
	}()

	go func() {
		bufPtr := udpPool.Get().(*[]byte)
		defer udpPool.Put(bufPtr)
		defer close(upClosed)

		buf := *bufPtr
		for {
			_ = upConn.SetReadDeadline(time.Now().Add(readTimeout))
			n, err := upConn.Read(buf[protocol.UDPFrameHeaderLen:])
			if err != nil {
				if isTimeoutError(err) && !a.Done() {
					continue
				}
				return
			}
			_, err = downConn.Write(protocol.UDPFrame(buf, n))
			if err != nil {
				return
			}
			a.Reset()
		}
	}()

	var waitFor chan struct{}
	select {
	case <-downClosed:
		l.Debug("Client close connection")
		_ = upConn.Close()
		waitFor = upClosed
	case <-upClosed:
		l.Debug("Server close connection")
		_ = downConn.CloseRead()
		waitFor = downClosed
	}

	<-waitFor
}

func isTimeoutError(err error) bool {
	netErr, ok := err.(net.Error)
	return ok && netErr.Timeout()
}

func newBufferPool(size int) sync.Pool {
	return sync.Pool{
		New: func() any {
			buf := make([]byte, size)
			return &buf
		},
	}
}
