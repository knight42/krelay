package main

import (
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"time"

	"k8s.io/streaming/pkg/httpstream"

	"github.com/knight42/krelay/pkg/constants"
	"github.com/knight42/krelay/pkg/ports"
	"github.com/knight42/krelay/pkg/remoteaddr"
	slogutil "github.com/knight42/krelay/pkg/slog"
	"github.com/knight42/krelay/pkg/xnet"
)

// udpSessionQueueLen bounds the datagrams queued for one UDP session. It mainly
// absorbs what the client sends while the session's streams are set up, about
// three round trips to the server pod.
const udpSessionQueueLen = 128

// udpDropWarningInterval is the minimum gap between warnings about dropped UDP
// packets.
const udpDropWarningInterval = 10 * time.Second

type portForwarder struct {
	addrGetter remoteaddr.Getter
	ports      ports.PortPair
	listenAddr string

	tcpListener net.Listener
	udpListener net.PacketConn
}

func (p *portForwarder) listen() error {
	bindAddr := net.JoinHostPort(p.listenAddr, strconv.Itoa(int(p.ports.LocalPort)))
	switch p.ports.Protocol {
	case constants.ProtocolTCP:
		l, err := net.Listen(constants.ProtocolTCP, bindAddr)
		if err != nil {
			return err
		}
		p.tcpListener = l
	case constants.ProtocolUDP:
		pc, err := net.ListenPacket(constants.ProtocolUDP, bindAddr)
		if err != nil {
			return err
		}
		p.udpListener = pc
	default:
		return fmt.Errorf("unknown protocol: %s", p.ports.Protocol)
	}
	return nil
}

func (p *portForwarder) run(streamConn httpstream.Connection) {
	switch {
	case p.tcpListener != nil:
		lis := p.tcpListener
		defer lis.Close()

		localAddr := lis.Addr().String()
		l := slog.With(
			slog.String(constants.LogFieldProtocol, p.ports.Protocol),
			slog.String(constants.LogFieldLocalAddr, localAddr),
		)
		l.Info("Forwarding",
			slogutil.Uint16(constants.LogFieldRemotePort, p.ports.RemotePort),
		)

		for {
			select {
			case <-streamConn.CloseChan():
				return
			default:
			}

			c, err := lis.Accept()
			if err != nil {
				l.Error("Fail to accept tcp connection", slogutil.Error(err))
				return
			}

			remoteAddr, err := p.addrGetter.Get()
			if err != nil {
				_ = c.Close()
				l.Error("Fail to get remote address", slogutil.Error(err))
				continue
			}
			go handleTCPConn(c, streamConn, xnet.AddrPortFrom(remoteAddr, p.ports.RemotePort))
		}

	case p.udpListener != nil:
		pc := p.udpListener
		defer pc.Close()

		udpConn := &xnet.UDPConn{UDPConn: pc.(*net.UDPConn)}
		localAddr := pc.LocalAddr().String()
		l := slog.With(
			slog.String(constants.LogFieldProtocol, p.ports.Protocol),
			slog.String(constants.LogFieldLocalAddr, localAddr),
		)
		l.Info("Forwarding",
			slogutil.Uint16(constants.LogFieldRemotePort, p.ports.RemotePort),
		)
		track := newConnTrack()
		var lastDropWarning time.Time

		// https://stackoverflow.com/questions/19658052/strange-behaviour-of-golang-udp-server
		_ = udpConn.SetReadBuffer(1048576) // 1 MiB

		buf := make([]byte, constants.UDPBufferSize)
		for {
			select {
			case <-streamConn.CloseChan():
				return
			default:
			}

			n, cliAddr, err := udpConn.ReadFrom(buf)
			if err != nil {
				l.Error("Fail to read udp packet",
					slogutil.Error(err),
				)
				return
			}
			data := make([]byte, n)
			copy(data, buf[:n])

			key := cliAddr.String()

			dataCh, ok := track.Get(key)
			if !ok {
				remoteAddr, err := p.addrGetter.Get()
				if err != nil {
					l.Error("Fail to get remote address",
						slogutil.Error(err),
					)
					continue
				}
				dataCh = make(chan []byte, udpSessionQueueLen)
				track.Set(key, dataCh)
				untrack := func() {
					track.Delete(key)
					l.Debug("Remove udp conn from conntrack table",
						slog.String("key", key),
					)
				}
				go handleUDPConn(udpConn, cliAddr, dataCh, untrack, streamConn, xnet.AddrPortFrom(remoteAddr, p.ports.RemotePort))
			}
			// This loop serves every client of the port, so it never waits on one
			// session: a datagram for a session that is still connecting, has
			// ended, or cannot keep up is dropped once its queue is full.
			select {
			case dataCh <- data:
			default:
				// Rate-limited so that a flooding client cannot flood the log too.
				if now := time.Now(); now.Sub(lastDropWarning) >= udpDropWarningInterval {
					lastDropWarning = now
					l.Warn("Dropping udp packets, session queue is full",
						slog.String("clientAddr", key),
					)
				}
			}
		}
	}
}
