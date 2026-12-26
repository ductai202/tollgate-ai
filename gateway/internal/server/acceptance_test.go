package server

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// The numbers match the acceptance table in docs/ROADMAP.md.

func TestAcceptance01StreamingMatchesNonStreaming(t *testing.T) {
	h := start(t, options{})
	const script = `fake:{"text":"Xin chào 👋 world","chunk_runes":3,"tool_call":{"name":"lookup","arguments":"{\"city\":\"Huế\"}"}}`
	whole := readCompletion(t, h.post(chatBody(false, script, "")))
	parts := readStream(t, h.post(chatBody(true, script, "")))

	if !parts.complete() {
		t.Fatalf("stream did not complete: %+v", parts)
	}
	message := whole.Choices[0].Message
	if *message.Content != "Xin chào 👋 world" || parts.content != *message.Content {
		t.Errorf("content: streamed %q, whole %q", parts.content, *message.Content)
	}
	if len(message.ToolCalls) != 1 || message.ToolCalls[0].Function.Arguments != `{"city":"Huế"}` {
		t.Fatalf("tool calls = %+v", message.ToolCalls)
	}
	call := message.ToolCalls[0].Function
	if parts.toolName != call.Name || parts.toolArguments != call.Arguments {
		t.Errorf("tool call: streamed %q %q, whole %+v", parts.toolName, parts.toolArguments, call)
	}
	if parts.finish != whole.Choices[0].FinishReason {
		t.Errorf("finish reason: streamed %q, whole %q", parts.finish, whole.Choices[0].FinishReason)
	}
	if whole.Model != "chat-default" || !parts.models["chat-default"] || len(parts.models) != 1 || len(parts.ids) != 1 {
		t.Errorf("upstream identity leaked: %q %v %v", whole.Model, parts.models, parts.ids)
	}
}

func TestAcceptance02ByteByByteStream(t *testing.T) {
	h := start(t, options{})
	got := readStream(t, h.post(chatBody(true, `fake:{"text":"chào 👋 bạn","chunk_runes":1,"split_bytes":1}`, "")))
	if !got.complete() || got.content != "chào 👋 bạn" {
		t.Errorf("got %+v", got)
	}
}

func TestAcceptance03InterruptedStreamIsNeverComplete(t *testing.T) {
	h := start(t, options{})
	h.forgiving = true
	// Events: role, "a", "b", "c", finish, usage, [DONE].
	const events = 7
	for _, failure := range []string{"disconnect_after", "end_after", "malformed_after"} {
		for position := range events {
			t.Run(fmt.Sprintf("%s=%d", failure, position), func(t *testing.T) {
				script := fmt.Sprintf(`fake:{"text":"abc","chunk_runes":1,%q:%d}`, failure, position)
				resp := h.post(chatBody(true, script, ""))
				if resp.StatusCode != http.StatusOK {
					if e := readError(t, resp.Body); position > 1 || resp.StatusCode != http.StatusBadGateway { // a role alone is no output
						t.Errorf("status %d, error %+v", resp.StatusCode, e)
					}
					return
				}
				got := readStream(t, resp)
				if got.done || got.complete() {
					t.Error("partial stream looks complete")
				}
				if got.err == nil || got.err.Code != "stream_interrupted" {
					t.Errorf("error = %+v, want stream_interrupted", got.err)
				}
			})
		}
	}
	eventually(t, "log lines", func() bool { return strings.Count(h.logs.String(), `"msg":"request"`) == 3*events })
	if strings.Contains(h.logs.String(), `"outcome":"completed"`) {
		t.Error("an interrupted stream was logged as completed")
	}
}

func TestAcceptance04ClientDisconnectCancelsProvider(t *testing.T) {
	h := start(t, options{})
	readCompletion(t, h.post(chatBody(false, "warm up", "")))
	h.client.CloseIdleConnections()
	time.Sleep(50 * time.Millisecond)
	before := runtime.NumGoroutine()

	const clients = 20
	for range clients {
		ctx, cancel := context.WithCancel(t.Context())
		resp := h.do(h.request(ctx, chatBody(true, `fake:{"text":"abc","chunk_runes":1,"hang_after":2}`, "")))
		if _, err := io.ReadFull(resp.Body, make([]byte, 10)); err != nil {
			t.Fatal(err)
		}
		cancel()
	}
	cancelled := time.Now()
	eventually(t, "provider cancellation", func() bool { return h.provider.Stats().Cancelled == clients })
	if elapsed := time.Since(cancelled); elapsed > time.Second {
		t.Errorf("cancellation took %v, want at most 1s", elapsed)
	}
	h.client.CloseIdleConnections()
	eventually(t, "goroutines to exit", func() bool {
		h.server.upstream.CloseIdleConnections()
		return runtime.NumGoroutine() <= before+2
	})
	eventually(t, "a log line for each client", func() bool {
		return strings.Count(h.logs.String(), `"outcome":"client_cancelled","status"`) == clients
	})
}

func TestAcceptance05StalledClientIsBoundedAndDisconnected(t *testing.T) {
	h := start(t, options{config: func(c *Config) { c.WriteTimeout = 300 * time.Millisecond }})
	conn, err := net.Dial("tcp", h.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()

	// The provider offers 2 GiB in 64 KiB chunks. The client never reads.
	const chunk, count = 64 << 10, 32 << 10
	script := fmt.Sprintf(`fake:{"text":%q,"repeat":%d}`, strings.Repeat("x", chunk), count)
	body := chatBody(true, script, "")
	if _, err := fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: test\r\nAuthorization: Bearer %s\r\nContent-Length: %d\r\n\r\n%s", chatPath, devToken, len(body), body); err != nil {
		t.Fatal(err)
	}

	eventually(t, "bytes to flow", func() bool { return h.provider.Stats().BytesWritten > 0 })
	var peak uint64
	eventually(t, "the provider call to be cancelled", func() bool {
		var memory runtime.MemStats
		runtime.ReadMemStats(&memory)
		peak = max(peak, memory.HeapInuse)
		return h.provider.Stats().Cancelled == 1
	})
	// Socket buffers absorb a few MiB. Anything near the offered size means buffering.
	if sent := h.provider.Stats().BytesWritten; sent > 64<<20 {
		t.Errorf("gateway accepted %d MiB for a client that reads nothing", sent>>20)
	}
	if peak > 64<<20 {
		t.Errorf("heap peaked at %d MiB", peak>>20)
	}
	eventually(t, "the log line", func() bool { return strings.Contains(h.logs.String(), `"outcome":"client_stalled"`) })
}

func TestAcceptance06InvalidKeysLookTheSame(t *testing.T) {
	h := start(t, options{snapshot: func(s string) string {
		record := s[strings.Index(s, `"keys": [`)+len(`"keys": [`) : strings.Index(s, `"limits"`)]
		record = record[:strings.LastIndex(record, "]")]
		expired := strings.Replace(strings.Replace(record, "k_dev", "k_old", 1), `"expires_at": null`, `"expires_at": "2020-01-01T00:00:00Z"`, 1)
		return strings.Replace(s, `"keys": [`, `"keys": [`+expired+",", 1)
	}})
	tests := map[string]string{
		"missing":      "",
		"wrong scheme": "Basic " + devToken,
		"malformed":    "Bearer nonsense",
		"unknown":      "Bearer " + strings.Replace(devToken, "k_dev", "k_none", 1),
		"wrong secret": "Bearer tgw_k_dev_" + strings.Repeat("ab", 32),
		"expired":      "Bearer " + strings.Replace(devToken, "k_dev", "k_old", 1),
	}
	messages := map[string]bool{}
	for name, header := range tests {
		for _, path := range []string{chatPath, "/v1/models"} {
			req := h.request(t.Context(), chatBody(false, "hi", ""))
			if path != chatPath {
				req.Method, req.URL.Path = http.MethodGet, path
			}
			req.Header.Set("Authorization", header)
			resp := h.do(req)
			e := readError(t, resp.Body)
			if resp.StatusCode != http.StatusUnauthorized || e.Code != "invalid_api_key" {
				t.Errorf("%s on %s: %d %+v", name, path, resp.StatusCode, e)
			}
			messages[e.Message] = true
		}
	}
	if len(messages) != 1 {
		t.Errorf("failures can be told apart: %v", messages)
	}
	if started := h.provider.Stats().Started; started != 0 {
		t.Errorf("provider received %d unauthorized requests", started)
	}
}

func TestAcceptance07FieldsAreRejectedByName(t *testing.T) {
	h := start(t, options{})
	tests := map[string]struct{ extra, code, param string }{
		"unknown":        {`"surprise":1,`, "unknown_parameter", "surprise"},
		"unsupported":    {`"logit_bias":{},`, "unsupported_parameter", "logit_bias"},
		"not a capacity": {`"seed":1,`, "no_capable_deployment", "seed"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			resp := h.post(chatBody(false, "hi", test.extra))
			e := readError(t, resp.Body)
			if resp.StatusCode != http.StatusBadRequest || e.Code != test.code || e.Param == nil || *e.Param != test.param {
				t.Errorf("got %d %+v", resp.StatusCode, e)
			}
		})
	}
	if started := h.provider.Stats().Started; started != 0 {
		t.Errorf("provider received %d rejected requests", started)
	}
}

func TestAcceptance08ShutdownDrainsActiveStreams(t *testing.T) {
	h := start(t, options{config: func(c *Config) { c.DrainTimeout = waitLimit }})
	resp := h.post(chatBody(true, `fake:{"text":"abcdef","chunk_runes":1,"chunk_delay_ms":30}`, ""))
	stopped := make(chan struct{})
	go func() { h.server.Shutdown(); close(stopped) }()

	if got := readStream(t, resp); !got.complete() || got.content != "abcdef" {
		t.Errorf("drained stream = %+v", got)
	}
	<-stopped
	if _, err := net.DialTimeout("tcp", h.addr, time.Second); err == nil {
		t.Error("new connections are still accepted")
	}
}

func TestAcceptance08ShutdownEndsLongStreamsExplicitly(t *testing.T) {
	h := start(t, options{})
	resp := h.post(chatBody(true, `fake:{"text":"abc","chunk_runes":1,"hang_after":2}`, ""))
	go h.server.Shutdown()
	got := readStream(t, resp)
	if got.done || got.err == nil || got.err.Code != "stream_interrupted" {
		t.Errorf("cut-off stream = %+v", got)
	}
	eventually(t, "the log line", func() bool { return strings.Contains(h.logs.String(), `"outcome":"shutdown"`) })
}

func TestAcceptance09TelemetryHoldsNoSecretsOrContent(t *testing.T) {
	h := start(t, options{})
	const canary = "CANARY7f3a9"
	secret := devToken[strings.LastIndex(devToken, "_")+1:]
	bodies := []string{
		chatBody(false, canary, ""),
		chatBody(true, canary, `"stop":"`+canary+`",`),
		chatBody(true, `fake:{"text":"`+canary+`","disconnect_after":2}`, ""),
		chatBody(true, `fake:{"text":"`+canary+`","malformed_after":2}`, ""),
		chatBody(false, `fake:{"text":"`+canary+`","malformed_after":0}`, ""),
		chatBody(false, `fake:{"text":"`+canary+`","status":500}`, ""),
		chatBody(false, "hi", `"`+canary+`":1,`),
		strings.Replace(chatBody(false, "hi", ""), "chat-default", canary, 1),
		`{"model": ` + canary,
	}
	for _, body := range bodies {
		_, _ = io.Copy(io.Discard, h.post(body).Body)
	}
	wrong := h.request(t.Context(), chatBody(false, "hi", ""))
	wrong.Header.Set("Authorization", "Bearer tgw_"+canary+"_"+secret)
	wrong.Header.Set("X-Request-Id", canary)
	_, _ = io.Copy(io.Discard, h.do(wrong).Body)

	eventually(t, "all log lines", func() bool { return strings.Count(h.logs.String(), `"msg":"request"`) == len(bodies)+1 })
	spans := h.spans.GetSpans()
	if len(spans) < len(bodies) {
		t.Fatalf("only %d spans recorded", len(spans))
	}
	var metrics metricdata.ResourceMetrics
	if err := h.reader.Collect(t.Context(), &metrics); err != nil || len(metrics.ScopeMetrics) == 0 {
		t.Fatalf("metrics: %v", err)
	}
	telemetry := h.logs.String() + fmt.Sprintf("%+v %+v", spans, metrics)
	for name, forbidden := range map[string]string{"content": canary, "API key": secret, "provider detail": "scripted provider detail"} {
		if strings.Contains(telemetry, forbidden) {
			t.Errorf("telemetry contains %s", name)
		}
	}
}

// Test 10, refusing an unlisted provider host, is in internal/policy and cmd/gateway.

func TestEveryRequestRecordsPolicyVersion(t *testing.T) {
	h := start(t, options{snapshot: func(s string) string { return strings.Replace(s, `"version": 1,`, `"version": 1842,`, 1) }})
	resp := h.post(chatBody(false, "hi", ""))
	readCompletion(t, resp)
	if got := resp.Header.Get("X-Tollgate-Policy-Version"); got != "1842" {
		t.Errorf("header = %q", got)
	}
	eventually(t, "the log line", func() bool { return strings.Contains(h.logs.String(), `"policy_version":1842`) })
	var line struct {
		RequestID string `json:"request_id"`
		TraceID   string `json:"trace_id"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(h.logs.String())), &line); err != nil {
		t.Fatal(err)
	}
	if line.RequestID == "" || line.RequestID != resp.Header.Get("X-Request-Id") {
		t.Errorf("request ID: log %q, header %q", line.RequestID, resp.Header.Get("X-Request-Id"))
	}
	if spans := h.spans.GetSpans(); len(spans) != 3 || line.TraceID != spans[0].SpanContext.TraceID().String() {
		t.Errorf("trace %q does not match %d spans", line.TraceID, len(spans))
	}
}
