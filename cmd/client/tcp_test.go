package main

import (
	"io"
	"net"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/streaming/pkg/httpstream"
	"k8s.io/streaming/pkg/httpstream/spdy"

	"github.com/knight42/krelay/pkg/protocol"
	"github.com/knight42/krelay/pkg/tunnel"
)

// fakePortForward plays the far end of the port-forward connection: the
// container runtime plus krelay-server. The first data stream is a download
// that keeps sending after the local client hangs up; later ones echo.
type fakePortForward struct {
	clientHungUp chan struct{}
	dataStreams  atomic.Int32
}

func (p *fakePortForward) newStream(stream httpstream.Stream, replySent <-chan struct{}) error {
	go func() {
		<-replySent
		if stream.Headers().Get(corev1.StreamType) == corev1.StreamTypeError {
			// No forwarding error to report.
			_ = stream.Close()
			return
		}
		p.serveData(stream)
	}()
	return nil
}

func (p *fakePortForward) serveData(stream httpstream.Stream) {
	defer stream.Close()

	var hdr protocol.Header
	if err := hdr.FromReader(stream); err != nil {
		return
	}
	ack := protocol.Acknowledgement{Code: protocol.AckCodeOK}
	if _, err := stream.Write(ack.Marshal()); err != nil {
		return
	}

	if p.dataStreams.Add(1) > 1 {
		_, _ = io.Copy(stream, stream)
		return
	}

	_, _ = stream.Write([]byte("chunk"))
	<-p.clientHungUp
	// The rest of the download is already on the wire when the hang-up happens.
	for range 4 {
		if _, err := stream.Write([]byte("chunk")); err != nil {
			return
		}
	}
}

// spdystream hands every frame to one of five workers by stream id, and a worker
// blocks until someone reads a DATA frame for a stream that is still open. A
// cancelled download must not leave such a stream behind, or every later
// connection whose streams map to that worker fails after a 30s CreateStream
// timeout. synctest's fake clock makes that timeout instant.
func TestHandleTCPConn_CancelledDownloadDoesNotStallLaterConnections(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clientEnd, peerEnd := net.Pipe()
		peer := &fakePortForward{clientHungUp: make(chan struct{})}
		peerConn, err := spdy.NewServerConnection(peerEnd, peer.newStream)
		require.NoError(t, err)
		defer peerConn.Close()
		serverConn, err := spdy.NewClientConnection(clientEnd)
		require.NoError(t, err)
		defer serverConn.Close()

		dst := protocol.AddrPortFrom(protocol.AddrFromHost("backend"), 80)

		app, local := net.Pipe()
		go handleTCPConn(local, tunnel.New(serverConn), dst)
		_, err = io.ReadFull(app, make([]byte, len("chunk")))
		require.NoError(t, err, "the download never started")
		require.NoError(t, app.Close())
		close(peer.clientHungUp)

		// Stream ids advance by two per stream, so four more connections cover every worker.
		for i := range 4 {
			app, local := net.Pipe()
			go handleTCPConn(local, tunnel.New(serverConn), dst)

			_, err := app.Write([]byte("ping"))
			require.NoError(t, err, "connection %d was accepted but never forwarded", i)
			buf := make([]byte, 4)
			_, err = io.ReadFull(app, buf)
			require.NoError(t, err, "connection %d was accepted but never forwarded", i)
			assert.Equal(t, "ping", string(buf))
			require.NoError(t, app.Close())
		}
	})
}
