package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestProviderFailuresBeforeAnyOutput(t *testing.T) {
	h := start(t, options{config: func(c *Config) {
		c.ProviderIdleTimeout = 150 * time.Millisecond
		c.RequestTimeout = 400 * time.Millisecond
	}})
	h.forgiving = true
	tests := map[string]struct {
		stream       bool
		script, code string
		status       int
		noRetry      bool
		retryAfter   string
	}{
		"rate limited":             {false, `{"status":429,"retry_after":"7"}`, "no_healthy_deployment", 503, false, "7"},
		"overloaded":               {true, `{"status":529}`, "no_healthy_deployment", 503, false, ""},
		"server error":             {false, `{"status":500}`, "provider_error", 502, false, ""},
		"credential rejected":      {false, `{"status":401}`, "provider_error", 502, true, ""},
		"request rejected":         {true, `{"status":400}`, "provider_error", 502, true, ""},
		"redirect":                 {false, `{"status":302}`, "provider_error", 502, true, ""},
		"disconnect mid-body":      {false, `{"disconnect_after":0}`, "provider_outcome_unknown", 502, true, ""},
		"short body":               {false, `{"end_after":0}`, "provider_error", 502, true, ""},
		"silent stream":            {true, `{"hang_after":0}`, "provider_outcome_unknown", 502, true, ""},
		"slow non-streaming reply": {false, `{"first_delay_ms":5000}`, "deadline_exceeded", 504, true, ""},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			resp := h.post(chatBody(test.stream, "fake:"+test.script, ""))
			e := readError(t, resp.Body)
			if resp.StatusCode != test.status || e.Code != test.code {
				t.Errorf("got %d %s, want %d %s", resp.StatusCode, e.Code, test.status, test.code)
			}
			if got := resp.Header.Get("X-Should-Retry") == "false"; got != test.noRetry {
				t.Errorf("x-should-retry false = %v, want %v", got, test.noRetry)
			}
			if got := resp.Header.Get("Retry-After"); got != test.retryAfter {
				t.Errorf("Retry-After = %q, want %q", got, test.retryAfter)
			}
			if strings.Contains(e.Message, "scripted") {
				t.Errorf("provider text leaked: %q", e.Message)
			}
			if e.RequestID == "" || e.RequestID != resp.Header.Get("X-Request-Id") {
				t.Errorf("request ID %q does not match header", e.RequestID)
			}
		})
	}
}

func TestUnreachableProviderIsNotReportedAsUncertain(t *testing.T) {
	closed := httptest.NewServer(http.NotFoundHandler())
	h := start(t, options{provider: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})})
	closed.Close()
	h.policies.Current().Deployments[0].BaseURL = closed.URL
	resp := h.post(chatBody(false, "hi", ""))
	if e := readError(t, resp.Body); resp.StatusCode != http.StatusBadGateway || e.Code != "provider_error" {
		t.Errorf("got %d %+v", resp.StatusCode, e)
	}
}

// Covers FS-04: a long silence keeps the connection open, and does not hide a later answer.
func TestKeepAliveDuringSilence(t *testing.T) {
	h := start(t, options{config: func(c *Config) { c.KeepAliveInterval = 20 * time.Millisecond }})
	resp := h.post(chatBody(true, `fake:{"text":"ok","first_delay_ms":200}`, ""))
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	body := string(raw)
	if resp.StatusCode != http.StatusOK || strings.Count(body, ": keep-alive\n\n") < 2 || !strings.HasSuffix(body, "data: [DONE]\n\n") {
		t.Errorf("status %d, body %q", resp.StatusCode, body)
	}
}

func TestFailureAfterKeepAliveArrivesInTheStream(t *testing.T) {
	h := start(t, options{config: func(c *Config) { c.KeepAliveInterval = 20 * time.Millisecond }})
	got := readStream(t, h.post(chatBody(true, `fake:{"first_delay_ms":150,"status":500}`, "")))
	if got.done || got.err == nil || got.err.Code != "provider_error" {
		t.Errorf("got %+v", got)
	}
}

func TestUsageChunkIsForwardedOnlyOnRequest(t *testing.T) {
	h := start(t, options{})
	if got := readStream(t, h.post(chatBody(true, "hi", ""))); !got.complete() || got.usageChunks != 0 {
		t.Errorf("without include_usage: %+v", got)
	}
	if got := readStream(t, h.post(chatBody(true, "hi", `"stream_options":{"include_usage":true},`))); !got.complete() || got.usageChunks != 1 {
		t.Errorf("with include_usage: %+v", got)
	}
	if got := readStream(t, h.post(chatBody(true, `fake:{"text":"x","omit_usage":true}`, ""))); !got.complete() {
		t.Errorf("missing usage broke the stream: %+v", got)
	}
}

func TestOutputLimitIsSentAndReported(t *testing.T) {
	h := start(t, options{})
	for extra, want := range map[string]string{"": "1024", `"max_tokens":5,`: "5"} {
		resp := h.post(chatBody(false, "hi", extra))
		readCompletion(t, resp)
		if got := resp.Header.Get("X-Tollgate-Max-Output-Tokens"); got != want {
			t.Errorf("header = %q, want %q", got, want)
		}
		if sent := string(h.provider.LastRequest()); !strings.Contains(sent, `"max_completion_tokens":`+want) || !strings.Contains(sent, `"model":"fake-1"`) {
			t.Errorf("provider received %s", sent)
		}
	}
}

func TestPolicyRejections(t *testing.T) {
	t.Run("model", func(t *testing.T) {
		h := start(t, options{})
		resp := h.post(strings.Replace(chatBody(false, "hi", ""), "chat-default", "other", 1))
		if e := readError(t, resp.Body); resp.StatusCode != http.StatusForbidden || e.Code != "model_not_allowed" {
			t.Errorf("got %d %+v", resp.StatusCode, e)
		}
	})
	t.Run("region", func(t *testing.T) {
		h := start(t, options{snapshot: func(s string) string {
			return strings.Replace(s, `"allowed_regions": ["local"]`, `"allowed_regions": ["eu"]`, 1)
		}})
		resp := h.post(chatBody(false, "hi", ""))
		if e := readError(t, resp.Body); resp.StatusCode != http.StatusForbidden || e.Code != "region_not_allowed" {
			t.Errorf("got %d %+v", resp.StatusCode, e)
		}
		if h.provider.Stats().Started != 0 {
			t.Error("a disallowed region was called")
		}
	})
}

func TestRequestBodyLimit(t *testing.T) {
	h := start(t, options{config: func(c *Config) { c.MaxRequestBytes = 1000 }})
	resp := h.post(chatBody(false, strings.Repeat("x", 2000), ""))
	if e := readError(t, resp.Body); resp.StatusCode != http.StatusRequestEntityTooLarge || e.Code != "request_too_large" {
		t.Errorf("got %d %+v", resp.StatusCode, e)
	}
}

func TestSlowRequestBodyTimesOut(t *testing.T) {
	h := start(t, options{config: func(c *Config) { c.BodyTimeout = 100 * time.Millisecond }})
	reader, writer := io.Pipe()
	defer func() { _ = writer.Close() }()
	req := h.request(t.Context(), "")
	req.Body, req.ContentLength = reader, 100
	resp := h.do(req)
	if e := readError(t, resp.Body); resp.StatusCode != http.StatusRequestTimeout || e.Code != "request_timeout" {
		t.Errorf("got %d %+v", resp.StatusCode, e)
	}
}

func TestOversizedProviderOutputIsRefused(t *testing.T) {
	h := start(t, options{config: func(c *Config) { c.MaxEventBytes, c.MaxResponseBytes = 1000, 1000 }})
	script := `fake:{"text":"` + strings.Repeat("x", 3000) + `"}`
	resp := h.post(chatBody(true, script, ""))
	if e := readError(t, resp.Body); resp.StatusCode != http.StatusBadGateway || e.Code != "provider_outcome_unknown" {
		t.Errorf("stream: %d %+v", resp.StatusCode, e)
	}
	resp = h.post(chatBody(false, script, ""))
	if e := readError(t, resp.Body); resp.StatusCode != http.StatusBadGateway || e.Code != "provider_error" {
		t.Errorf("non-streaming: %d %+v", resp.StatusCode, e)
	}
}

func TestModelsListsOnlyAllowedAliases(t *testing.T) {
	h := start(t, options{snapshot: func(s string) string {
		start, end := strings.Index(s, `"aliases": [`+"\n"), strings.Index(s, `"deployments": [`+"\n")
		alias := s[start+len(`"aliases": [`) : strings.LastIndex(s[:end], "]")]
		return strings.Replace(s, alias, alias+","+strings.Replace(alias, "chat-default", "private", 1), 1)
	}})
	req := h.request(t.Context(), "")
	req.Method, req.URL.Path, req.Body, req.ContentLength = http.MethodGet, "/v1/models", nil, 0
	resp := h.do(req)
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if body := string(raw); resp.StatusCode != http.StatusOK || !strings.Contains(body, `"id":"chat-default"`) || strings.Contains(body, "private") {
		t.Errorf("got %d %s", resp.StatusCode, body)
	}
}

func TestUnknownPathIsAStructuredError(t *testing.T) {
	h := start(t, options{})
	req := h.request(t.Context(), "{}")
	req.URL.Path = "/v1/embeddings"
	resp := h.do(req)
	if e := readError(t, resp.Body); resp.StatusCode != http.StatusNotFound || e.Code != "not_found" {
		t.Errorf("got %d %+v", resp.StatusCode, e)
	}
}

func TestProbes(t *testing.T) {
	h := start(t, options{})
	probe := func(path string) int {
		recorder := httptest.NewRecorder()
		h.server.OpsHandler(func() string { return "" }).ServeHTTP(recorder, httptest.NewRequestWithContext(context.Background(), http.MethodGet, path, nil))
		return recorder.Code
	}
	if live, ready := probe("/livez"), probe("/readyz"); live != 200 || ready != 200 {
		t.Errorf("running: livez %d, readyz %d", live, ready)
	}
	h.server.Shutdown()
	if live, ready := probe("/livez"), probe("/readyz"); live != 200 || ready != 503 {
		t.Errorf("stopped: livez %d, readyz %d", live, ready)
	}
}

// Covers T-05: a provider cannot send the gateway, or a prompt, to another host.
func TestRedirectsAreNotFollowed(t *testing.T) {
	reached := make(chan struct{}, 1)
	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached <- struct{}{} }))
	defer elsewhere.Close()
	h := start(t, options{provider: http.RedirectHandler(elsewhere.URL, http.StatusTemporaryRedirect)})
	resp := h.post(chatBody(false, "hi", ""))
	if e := readError(t, resp.Body); resp.StatusCode != http.StatusBadGateway || e.Code != "provider_error" {
		t.Errorf("got %d %+v", resp.StatusCode, e)
	}
	select {
	case <-reached:
		t.Error("the gateway followed a redirect to another host")
	default:
	}
}

func TestDoneWithoutFinishReasonIsIncomplete(t *testing.T) {
	h := start(t, options{})
	got := readStream(t, h.post(chatBody(true, `fake:{"text":"abc","omit_finish":true}`, "")))
	if got.done || got.err == nil || got.err.Code != "stream_interrupted" {
		t.Errorf("got %+v", got)
	}
}

func TestSlowClientIsNotMistakenForASilentProvider(t *testing.T) {
	h := start(t, options{config: func(c *Config) { c.ProviderIdleTimeout = 400 * time.Millisecond }})
	script := `fake:{"text":"` + strings.Repeat("x", 64<<10) + `","repeat":400}` // more than socket buffers hold
	resp := h.post(chatBody(true, script, ""))
	time.Sleep(time.Second)
	if got := readStream(t, resp); !got.complete() || len(got.content) != 400*64<<10 {
		t.Errorf("complete = %v, %d bytes, error %+v", got.complete(), len(got.content), got.err)
	}
}

// Covers FS-04: every event of the provider starts the wait again, so a long answer is no silence.
func TestASlowStreamIsNotMistakenForASilentProvider(t *testing.T) {
	h := start(t, options{config: func(c *Config) { c.ProviderIdleTimeout = 400 * time.Millisecond }})
	got := readStream(t, h.post(chatBody(true, `fake:{"text":"abcdefghijkl","chunk_runes":1,"chunk_delay_ms":60}`, "")))
	if !got.complete() || got.content != "abcdefghijkl" {
		t.Errorf("got %+v", got)
	}
}

// Covers FS-03 and FS-09: when the gateway gives up on a stream, it tells the client and ends the provider's call.
func TestAStreamThatGoesWrongEndsTheProviderCall(t *testing.T) {
	for name, script := range map[string]string{
		"silent after some output": `{"text":"abc","chunk_runes":1,"hang_after":2}`,
		"event that is too large":  `{"text":"` + strings.Repeat("x", 3000) + `","repeat":1000,"chunk_delay_ms":10}`,
	} {
		t.Run(name, func(t *testing.T) {
			h := start(t, options{config: func(c *Config) { c.ProviderIdleTimeout, c.MaxEventBytes = 300*time.Millisecond, 1000 }})
			h.forgiving = true
			resp := h.post(chatBody(true, "fake:"+script, ""))
			if resp.StatusCode == http.StatusOK {
				if got := readStream(t, resp); got.done || got.err == nil || got.err.Code != "stream_interrupted" {
					t.Errorf("got %+v", got)
				}
			} else if e := readError(t, resp.Body); e.Code != "provider_outcome_unknown" {
				t.Errorf("got %d %+v", resp.StatusCode, e)
			}
			eventually(t, "the end of the provider's call", func() bool { return h.provider.Stats().Cancelled == 1 })
		})
	}
}

func TestStreamMayOutliveTheBodyTimeout(t *testing.T) {
	h := start(t, options{config: func(c *Config) { c.BodyTimeout = 100 * time.Millisecond }})
	got := readStream(t, h.post(chatBody(true, `fake:{"text":"abcdef","chunk_runes":1,"chunk_delay_ms":60}`, "")))
	if !got.complete() {
		t.Errorf("got %+v", got)
	}
}

func TestDeadlineDuringStream(t *testing.T) {
	h := start(t, options{config: func(c *Config) { c.RequestTimeout = 150 * time.Millisecond }})
	got := readStream(t, h.post(chatBody(true, `fake:{"text":"abc","chunk_runes":1,"hang_after":2}`, "")))
	if got.done || got.err == nil || got.err.Code != "deadline_exceeded" {
		t.Errorf("got %+v", got)
	}
}
