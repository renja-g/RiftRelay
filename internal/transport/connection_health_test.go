package transport

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestNewReplacesSilentlyDeadHTTP2Connection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		listener := &pipeListener{conns: make(chan net.Conn), closed: make(chan struct{})}
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, r.Proto)
		}))
		_ = server.Listener.Close()
		server.Listener = listener
		server.EnableHTTP2 = true
		server.StartTLS()
		defer server.Close()

		var dialed []*silentConn
		transport := New()
		defer transport.CloseIdleConnections()
		transport.TLSClientConfig = &tls.Config{RootCAs: server.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs}
		transport.DialContext = func(context.Context, string, string) (net.Conn, error) {
			client, remote := net.Pipe()
			listener.conns <- remote
			conn := &silentConn{Conn: client}
			dialed = append(dialed, conn)
			return conn, nil
		}

		get := func() (string, error) {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://example.com/", nil)
			if err != nil {
				return "", err
			}
			resp, err := transport.RoundTrip(req)
			if err != nil {
				return "", err
			}
			defer func() { _ = resp.Body.Close() }()
			body, err := io.ReadAll(resp.Body)
			return string(body), err
		}

		if got, err := get(); err != nil || got != "HTTP/2.0" {
			t.Fatalf("request on a healthy connection = %q, %v, want HTTP/2.0", got, err)
		}

		dialed[0].silent.Store(true)
		start := time.Now()
		if _, err := get(); err == nil {
			t.Fatal("request on a dead connection error = nil, want an error")
		}
		if got := time.Since(start); got >= defaultResponseHeaderTimeout {
			t.Errorf("dead connection detected after %v, want less than %v", got, defaultResponseHeaderTimeout)
		}

		if got, err := get(); err != nil || got != "HTTP/2.0" {
			t.Fatalf("request after a dead connection = %q, %v, want HTTP/2.0", got, err)
		}
		if got, want := len(dialed), 2; got != want {
			t.Errorf("dialed connections = %d, want %d", got, want)
		}
	})
}

// silentConn drops writes without an error once silent is set, like a
// connection whose packets no longer reach the other side.
type silentConn struct {
	net.Conn
	silent atomic.Bool
}

func (c *silentConn) Write(p []byte) (int, error) {
	if c.silent.Load() {
		return len(p), nil
	}
	return c.Conn.Write(p)
}

type pipeListener struct {
	conns  chan net.Conn
	closed chan struct{}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	select {
	case <-l.closed:
	default:
		close(l.closed)
	}
	return nil
}

func (l *pipeListener) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 443} }
