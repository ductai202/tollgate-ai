package server

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/ductai202/tollgate-ai/gateway/internal/fakeprovider"
	"github.com/ductai202/tollgate-ai/gateway/internal/policy"
	"github.com/ductai202/tollgate-ai/gateway/internal/sse"
)

const (
	devToken  = "tgw_k_dev_dededededededededededededededededededededededededededededededede"
	chatPath  = "/v1/chat/completions"
	waitLimit = 5 * time.Second
)

// harness runs a real gateway in front of a real fake provider, over loopback.
type harness struct {
	forgiving bool // forgets failures before each request, for tests that provoke many
	t         *testing.T
	url       string
	addr      string
	server    *Server
	policies  *policy.Store
	provider  *fakeprovider.Provider
	logs      *syncBuffer
	spans     *tracetest.InMemoryExporter
	reader    *sdkmetric.ManualReader
	client    *http.Client
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// anyCase lets the client-side test structs go without a tag on every field.
var anyCase = json.MatchCaseInsensitiveNames(true)

type options struct {
	config   func(*Config)
	snapshot func(string) string
	provider http.Handler // replaces the fake provider
	speaks   string       // the provider name in the snapshot, served over TLS
	gate     Gate
}

// oneAttempt is for tests of a single call.
func oneAttempt(c *Config) { c.MaxAttempts = 1 }

func start(t *testing.T, opts options) *harness {
	t.Helper()
	h := &harness{
		t: t, provider: &fakeprovider.Provider{}, logs: &syncBuffer{},
		spans:  tracetest.NewInMemoryExporter(),
		reader: sdkmetric.NewManualReader(),
		client: &http.Client{Transport: &http.Transport{}, Timeout: 30 * time.Second},
	}
	var handler http.Handler = h.provider
	if opts.provider != nil {
		handler = opts.provider
	}
	upstream := httptest.NewUnstartedServer(handler)
	upstream.Config.ErrorLog = slog.NewLogLogger(slog.DiscardHandler, slog.LevelError)
	if opts.speaks != "" {
		upstream.StartTLS()
	} else {
		upstream.Start()
	}
	t.Cleanup(upstream.Close)

	raw, err := os.ReadFile("../../../contracts/snapshot/examples/development.json")
	if err != nil {
		t.Fatal(err)
	}
	host := upstream.Listener.Addr().String()
	document := strings.Replace(string(raw), "127.0.0.1:9090", host, 1)
	credentials := func(string) (string, error) { return "", errors.New("no credential") }
	if opts.speaks != "" {
		document = speaking(t, document, opts.speaks)
		credentials = func(string) (string, error) { return providerKey, nil }
	}
	if opts.snapshot != nil {
		document = opts.snapshot(document)
	}
	snapshot, err := policy.Parse([]byte(document), policy.Options{AllowedHosts: []string{host}, AllowInsecureFake: true, EnforceLimits: opts.gate != nil})
	if err != nil {
		t.Fatal(err)
	}

	h.policies = policy.Fixed(snapshot)
	config := DefaultConfig()
	config.DrainTimeout = 100 * time.Millisecond
	if opts.config != nil {
		opts.config(&config)
	}
	traces := sdktrace.NewTracerProvider(sdktrace.WithSyncer(h.spans))
	h.server = New(config, h.policies, credentials, opts.gate, slog.New(slog.NewJSONHandler(h.logs, nil)), traces, sdkmetric.NewMeterProvider(sdkmetric.WithReader(h.reader)))
	if opts.speaks != "" {
		h.server.upstream.Transport.(*http.Transport).TLSClientConfig = upstream.Client().Transport.(*http.Transport).TLSClientConfig
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	h.addr = listener.Addr().String()
	h.url = "http://" + h.addr
	served := make(chan error, 1)
	go func() { served <- h.server.Serve(listener) }()
	t.Cleanup(func() {
		h.client.CloseIdleConnections()
		h.server.Shutdown()
		if err := <-served; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("Serve: %v", err)
		}
	})
	return h
}

const providerKey = "canary-provider-credential"

// speaking turns the example snapshot into one for a real provider's API.
func speaking(t *testing.T, document, name string) string {
	t.Helper()
	capabilities := `"tools", "tool_choice_forced", "parallel_tool_calls", "json_schema", "mid_conversation_system"`
	for _, change := range [][2]string{
		{`"provider": "fake"`, `"provider": "` + name + `"`},
		{`"http://`, `"https://`},
		{`"credential_ref": "none"`, `"credential_ref": "provider-key"`},
		{`"tools", "tool_choice_forced", "parallel_tool_calls", "temperature", "top_p", "json_object", "json_schema"`, capabilities},
	} {
		if !strings.Contains(document, change[0]) {
			t.Fatalf("example does not contain %q", change[0])
		}
		document = strings.Replace(document, change[0], change[1], 1)
	}
	return document
}

func chatBody(stream bool, content, extra string) string {
	quoted, err := json.Marshal(content)
	if err != nil {
		panic(err)
	}
	streaming := ""
	if stream {
		streaming = `"stream":true,`
	}
	return `{"model":"chat-default",` + streaming + extra + `"messages":[{"role":"user","content":` + string(quoted) + `}]}`
}

func (h *harness) request(ctx context.Context, body string) *http.Request {
	h.t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.url+chatPath, strings.NewReader(body))
	if err != nil {
		h.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+devToken)
	req.Header.Set("Content-Type", "application/json")
	return req
}

func (h *harness) do(req *http.Request) *http.Response {
	h.t.Helper()
	if h.forgiving {
		h.server.circuits.mu.Lock()
		h.server.circuits.all = map[string]*circuit{}
		h.server.circuits.mu.Unlock()
	}
	resp, err := h.client.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func (h *harness) post(body string) *http.Response {
	h.t.Helper()
	return h.do(h.request(h.t.Context(), body))
}

type wireError struct {
	Message, Type, Code string
	Param               *string
	RequestID           string `json:"request_id"`
}

func readError(t *testing.T, r io.Reader) wireError {
	t.Helper()
	var body struct {
		Error wireError `json:"error"`
	}
	if err := json.UnmarshalRead(r, &body, anyCase); err != nil {
		t.Fatalf("error body: %v", err)
	}
	return body.Error
}

type completion struct {
	ID, Object, Model string
	Choices           []struct {
		Message struct {
			Content   *string
			ToolCalls []struct {
				ID       string
				Function struct{ Name, Arguments string }
			} `json:"tool_calls"`
		}
		FinishReason string `json:"finish_reason"`
	}
	Usage *struct {
		TotalTokens int `json:"total_tokens"`
	}
}

func readCompletion(t *testing.T, resp *http.Response) completion {
	t.Helper()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %+v", resp.StatusCode, readError(t, resp.Body))
	}
	var c completion
	if err := json.UnmarshalRead(resp.Body, &c, anyCase); err != nil {
		t.Fatal(err)
	}
	if len(c.Choices) != 1 {
		t.Fatalf("got %d choices", len(c.Choices))
	}
	return c
}

// streamed is everything a client learned from one stream.
type streamed struct {
	content, toolName, toolArguments, finish string
	chunks, usageChunks                      int
	done                                     bool
	err                                      *wireError
	ids, models                              map[string]bool
}

// complete is how a careful client decides that it has the whole answer.
func (s streamed) complete() bool { return s.done && s.err == nil && s.finish != "" }

func readStream(t *testing.T, resp *http.Response) streamed {
	t.Helper()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %+v", resp.StatusCode, readError(t, resp.Body))
	}
	if got := resp.Header.Get("Content-Type"); got != "text/event-stream" {
		t.Errorf("Content-Type = %q", got)
	}
	result := streamed{ids: map[string]bool{}, models: map[string]bool{}}
	reader := sse.NewReader(resp.Body, 1<<20)
	for {
		event, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return result
		}
		if err != nil {
			t.Fatalf("client stream: %v", err)
		}
		if result.done || result.err != nil {
			t.Fatalf("event after the terminal event: %s", event.Data)
		}
		if string(event.Data) == "[DONE]" {
			result.done = true
			continue
		}
		var chunk struct {
			ID, Model string
			Error     *wireError
			Choices   []struct {
				Delta struct {
					Content   string
					ToolCalls []struct {
						Function struct{ Name, Arguments string }
					} `json:"tool_calls"`
				}
				FinishReason *string `json:"finish_reason"`
			}
			Usage *struct{}
		}
		if err := json.Unmarshal(event.Data, &chunk, anyCase); err != nil {
			t.Fatalf("chunk %s: %v", event.Data, err)
		}
		if chunk.Error != nil {
			result.err = chunk.Error
			continue
		}
		result.chunks++
		result.ids[chunk.ID], result.models[chunk.Model] = true, true
		if chunk.Usage != nil {
			result.usageChunks++
		}
		for _, choice := range chunk.Choices {
			result.content += choice.Delta.Content
			for _, call := range choice.Delta.ToolCalls {
				result.toolName += call.Function.Name
				result.toolArguments += call.Function.Arguments
			}
			if choice.FinishReason != nil {
				result.finish = *choice.FinishReason
			}
		}
	}
}

func eventually(t *testing.T, what string, condition func() bool) {
	t.Helper()
	for deadline := time.Now().Add(waitLimit); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if condition() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}
