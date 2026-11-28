// Package tunnel carries relay streams to krelay-server over one Kubernetes
// port-forward connection.
package tunnel

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/streaming/pkg/httpstream"

	"github.com/knight42/krelay/pkg/protocol"
	"github.com/knight42/krelay/pkg/slogutil"
)

// Tunnel opens relay streams over a port-forward connection to krelay-server.
type Tunnel struct {
	conn httpstream.Connection
}

func New(conn httpstream.Connection) *Tunnel {
	return &Tunnel{conn: conn}
}

// Done is closed when the connection to krelay-server is lost.
func (t *Tunnel) Done() <-chan bool {
	return t.conn.CloseChan()
}

// Dial opens a stream that krelay-server relays to dst over proto.
func (t *Tunnel) Dial(reqID string, proto byte, dst protocol.AddrPort) (*Stream, error) {
	s, err := t.open(reqID)
	if err != nil {
		return nil, err
	}
	hdr := protocol.Header{
		RequestID: reqID,
		Protocol:  proto,
		Port:      dst.Port(),
		Addr:      dst.Addr(),
	}
	if _, err := s.Write(hdr.Marshal()); err != nil {
		_ = s.Close()
		return nil, fmt.Errorf("write header: %w", err)
	}
	var ack protocol.Acknowledgement
	if err := ack.FromReader(s); err != nil {
		_ = s.Close()
		return nil, fmt.Errorf("receive ack: %w", err)
	}
	if ack.Code != protocol.AckCodeOK {
		_ = s.Close()
		return nil, fmt.Errorf("connect: %w", ack.Code)
	}
	return s, nil
}

// KeepAlive sends a heartbeat every interval until the connection is lost or a
// heartbeat fails.
func (t *Tunnel) KeepAlive(interval time.Duration) {
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		select {
		case <-t.Done():
			return
		case <-tick.C:
			if err := t.heartbeat(); err != nil {
				slog.Error("Fail to send heartbeat", slogutil.Error(err))
				return
			}
		}
	}
}

func (t *Tunnel) heartbeat() error {
	reqID := protocol.NewRequestID()
	s, err := t.open(reqID)
	if err != nil {
		return err
	}
	go func() {
		if err := s.wait(); err != nil {
			slog.Warn("Heartbeat stream error", slogutil.Error(err))
		}
	}()
	hdr := protocol.Header{
		RequestID: reqID,
		Protocol:  protocol.Keepalive,
	}
	_, err = s.Write(hdr.Marshal())
	_ = s.CloseWrite()
	return err
}

// open creates the error and data stream pair that carries one relay stream.
func (t *Tunnel) open(reqID string) (*Stream, error) {
	headers := http.Header{}
	headers.Set(corev1.StreamType, corev1.StreamTypeError)
	headers.Set(corev1.PortHeader, strconv.Itoa(protocol.ServerPort))
	headers.Set(corev1.PortForwardRequestIDHeader, reqID)
	errStream, err := t.conn.CreateStream(headers)
	if err != nil {
		return nil, fmt.Errorf("create error stream: %w", err)
	}
	// we're not writing to this stream
	_ = errStream.Close()

	headers.Set(corev1.StreamType, corev1.StreamTypeData)
	data, err := t.conn.CreateStream(headers)
	if err != nil {
		t.conn.RemoveStreams(errStream)
		return nil, fmt.Errorf("create data stream: %w", err)
	}

	s := &Stream{data: data, done: make(chan struct{})}
	go func() {
		message, err := io.ReadAll(errStream)
		// The connection tracks every stream it creates until it is removed.
		// The pair is done once its error stream ends.
		t.conn.RemoveStreams(errStream, data)
		errMsg := string(message)
		switch {
		case err != nil:
			errMsg = err.Error()
			s.err = fmt.Errorf("error reading from error stream: %w", err)
		case len(message) > 0:
			s.err = fmt.Errorf("an error occurred forwarding: %v", errMsg)
		}
		close(s.done)

		// check if the spdy connection is corrupted
		if ok, _ := filepath.Match("*network namespace for sandbox * is closed", errMsg); ok {
			_ = t.conn.Close()
		}
	}()
	return s, nil
}

// Stream is a relay stream to one destination.
type Stream struct {
	data httpstream.Stream
	// done is closed once the port-forward ends the stream, after err is set
	// to what it reported.
	done chan struct{}
	err  error
}

func (s *Stream) Read(p []byte) (int, error) {
	return s.data.Read(p)
}

func (s *Stream) Write(p []byte) (int, error) {
	return s.data.Write(p)
}

// CloseWrite tells krelay-server that no more data follows.
func (s *Stream) CloseWrite() error {
	return s.data.Close()
}

// Close releases the stream, then waits for the port-forward to end it and
// returns the error it reported, if any.
func (s *Stream) Close() error {
	// A stream that is open but no longer read parks the spdystream frame
	// worker its id maps to on the next inbound DATA frame, stalling every
	// other stream on that worker.
	_ = s.data.Reset()
	return s.wait()
}

func (s *Stream) wait() error {
	<-s.done
	return s.err
}
