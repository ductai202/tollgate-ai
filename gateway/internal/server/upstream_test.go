package server

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// A firewall can forget a connection without telling either side.
func TestADeadProviderConnectionIsReplaced(t *testing.T) {
	provider := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, r.Proto)
	}))
	provider.EnableHTTP2 = true
	provider.StartTLS()
	defer provider.Close()

	var connections atomic.Int32
	var firstIsDead atomic.Bool
	config := DefaultConfig()
	config.ProviderPing = 100 * time.Millisecond
	client := newUpstreamClient(config)
	transport := client.Transport.(*http.Transport)
	defer transport.CloseIdleConnections()
	transport.TLSClientConfig = provider.Client().Transport.(*http.Transport).TLSClientConfig
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, network, address)
		if connections.Add(1) == 1 {
			return &forgotten{conn, &firstIsDead}, err
		}
		return conn, err
	}
	ask := func() (string, error) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, provider.URL, http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err != nil {
			return "", err
		}
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		return string(body), err
	}
	if got, err := ask(); got != "HTTP/2.0" || err != nil {
		t.Fatalf("first = %q, %v", got, err)
	}
	firstIsDead.Store(true)
	time.Sleep(500 * time.Millisecond)
	if got, err := ask(); got != "HTTP/2.0" || err != nil {
		t.Errorf("after the silence = %q, %v", got, err)
	}
	if n := connections.Load(); n != 2 {
		t.Errorf("%d connections", n)
	}
}

// forgotten swallows what is written once it is dead, so no answer ever comes.
type forgotten struct {
	net.Conn
	dead *atomic.Bool
}

func (c *forgotten) Write(p []byte) (int, error) {
	if c.dead.Load() {
		return len(p), nil
	}
	return c.Conn.Write(p)
}
