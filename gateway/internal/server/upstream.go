package server

import (
	"bytes"
	"context"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptrace"
	"sync/atomic"
	"time"

	"github.com/ductai202/tollgate-ai/gateway/internal/policy"
	"github.com/ductai202/tollgate-ai/gateway/internal/provider"
)

func newUpstreamClient(config Config) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			// No Proxy: an environment variable must not be able to redirect traffic.
			DialContext:         (&net.Dialer{Timeout: config.ConnectTimeout, KeepAlive: 15 * time.Second}).DialContext,
			TLSHandshakeTimeout: config.ConnectTimeout,
			ForceAttemptHTTP2:   true,
			// With HTTP/2, all requests share a connection. Without a check, one that died
			// silently would keep taking new requests until the operating system notices.
			HTTP2:               &http.HTTP2Config{SendPingTimeout: config.ProviderPing, PingTimeout: config.ProviderPing},
			MaxIdleConnsPerHost: 256,
			IdleConnTimeout:     90 * time.Second,
		},
		// A redirect could leave the host allowlist.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// send posts a request. The second result reports whether the provider may have
// received it, which decides if a failure is certain or not.
func (s *Server) send(ctx context.Context, deployment *policy.Deployment, adapter provider.Adapter, call *provider.Call, credential string) (*http.Response, bool, error) {
	var sent atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{WroteHeaders: func() { sent.Store(true) }})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, deployment.BaseURL+call.Path, bytes.NewReader(call.Body))
	if err != nil {
		return nil, false, err
	}
	maps.Copy(req.Header, call.Header)
	req.Header.Set("Content-Type", "application/json")
	if deployment.NeedsCredential() {
		adapter.Authorize(req.Header, credential)
	}
	resp, err := s.upstream.Do(req)
	return resp, sent.Load(), err
}

// watchdog calls expire when a single wait lasts longer than limit. Time spent
// elsewhere, such as waiting for a slow client, does not count.
type watchdog struct {
	timer *time.Timer
	limit time.Duration
}

func newWatchdog(limit time.Duration, expire func()) *watchdog {
	w := &watchdog{timer: time.AfterFunc(limit, expire), limit: limit}
	w.timer.Stop()
	return w
}

func (w *watchdog) start() { w.timer.Reset(w.limit) }
func (w *watchdog) stop()  { w.timer.Stop() }

// reader wraps r so that each Read is a watched wait.
func (w *watchdog) reader(r io.Reader) io.Reader { return watchedReader{r, w} }

type watchedReader struct {
	source io.Reader
	dog    *watchdog
}

func (r watchedReader) Read(p []byte) (int, error) {
	r.dog.start()
	defer r.dog.stop()
	return r.source.Read(p)
}
