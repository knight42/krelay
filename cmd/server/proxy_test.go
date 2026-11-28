package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestProxyHTTPS(t *testing.T) {
	const msg = "Hello, World!"
	ts, tsURL, _ := newTLSServer(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(msg))
	})
	defer ts.Close()

	dialer := net.Dialer{Timeout: time.Second * 10}

	l := newTCPServer(t, func(c net.Conn) {
		upConn, err := dialer.DialContext(context.Background(), "tcp", tsURL.Host)
		if err != nil {
			t.Errorf("dial upstream: %v", err)
			return
		}

		proxyTCP("req-id", c.(*net.TCPConn), upConn.(*net.TCPConn))
	})
	defer l.Close()

	r := require.New(t)
	resp, err := ts.Client().Get("https://" + l.Addr().String())
	r.NoError(err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	r.NoError(err)
	r.Equal(msg, string(body))
}
