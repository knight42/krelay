package main

import (
	"net"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/streaming/pkg/httpstream"
	"k8s.io/streaming/pkg/httpstream/spdy"

	"github.com/knight42/krelay/pkg/ports"
	"github.com/knight42/krelay/pkg/protocol"
	"github.com/knight42/krelay/pkg/remoteaddr"
	"github.com/knight42/krelay/pkg/tunnel"
)

// fakeUDPPeer plays the far end of the port-forward connection. It rejects the
// first UDP session, as krelay-server does when the destination does not
// resolve, and reports every datagram that later sessions forward.
type fakeUDPPeer struct {
	rejected    chan struct{}
	datagrams   chan string
	dataStreams atomic.Int32
}

func (p *fakeUDPPeer) newStream(stream httpstream.Stream, replySent <-chan struct{}) error {
	go func() {
		<-replySent
		if stream.Headers().Get(corev1.StreamType) == corev1.StreamTypeError {
			_ = stream.Close()
			return
		}
		p.serveData(stream)
	}()
	return nil
}

func (p *fakeUDPPeer) serveData(stream httpstream.Stream) {
	defer stream.Close()

	var hdr protocol.Header
	if err := hdr.FromReader(stream); err != nil {
		return
	}
	if p.dataStreams.Add(1) == 1 {
		ack := protocol.Acknowledgement{Code: protocol.AckCodeNoSuchHost}
		_, _ = stream.Write(ack.Marshal())
		close(p.rejected)
		return
	}
	ack := protocol.Acknowledgement{Code: protocol.AckCodeOK}
	if _, err := stream.Write(ack.Marshal()); err != nil {
		return
	}
	buf := make([]byte, protocol.MaxUDPFrameLen)
	for {
		n, err := protocol.ReadUDPFrame(stream, buf)
		if err != nil {
			return
		}
		p.datagrams <- string(buf[:n])
	}
}

// Every client of a forwarded UDP port shares one read loop. A client whose
// session fails must not stop that loop from serving the others. The loop runs
// on real sockets, so synctest's clock only moves once it is parked for good.
func TestPortForwarderUDP_FailedSessionDoesNotStallOtherClients(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clientEnd, peerEnd := net.Pipe()
		peer := &fakeUDPPeer{rejected: make(chan struct{}), datagrams: make(chan string, 1)}
		peerConn, err := spdy.NewServerConnection(peerEnd, peer.newStream)
		require.NoError(t, err)
		defer peerConn.Close()
		serverConn, err := spdy.NewClientConnection(clientEnd)
		require.NoError(t, err)
		defer serverConn.Close()

		fwd := &portForwarder{
			addrGetter: remoteaddr.NewStaticAddr(protocol.AddrFromHost("dns")),
			ports:      ports.PortPair{RemotePort: 53, Protocol: ports.ProtocolUDP},
			listenAddr: "127.0.0.1",
		}
		require.NoError(t, fwd.listen())
		defer fwd.udpListener.Close()
		go fwd.run(tunnel.New(serverConn))

		send := func(payload string) {
			c, err := net.Dial(ports.ProtocolUDP, fwd.udpListener.LocalAddr().String())
			require.NoError(t, err)
			defer c.Close()
			_, err = c.Write([]byte(payload))
			require.NoError(t, err)
		}

		send("from client A")
		<-peer.rejected
		send("from client B")

		select {
		case got := <-peer.datagrams:
			assert.Equal(t, "from client B", got)
		case <-time.After(time.Minute):
			t.Fatal("client B's datagram never reached the server")
		}
	})
}
