package server

import (
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ductai202/tollgate-ai/gateway/internal/fakeprovider"
)

const (
	answerText  = "Xin chào, world 🌍"
	weatherTool = `"tools":[{"type":"function","function":{"name":"get_weather","parameters":{"type":"object","properties":{"city":{"type":"string"}}}}}],`
	secretText  = "canary-provider-account-details"
)

// dialect is one provider's side of the conversation.
type dialect struct {
	name       string // empty for the fake provider
	path       string
	authorized func(http.Header) bool
	replies    map[string]string // "text" and "tool", each as ".sse" and ".json"
	midStream  string            // an error event
	broke      string            // a 429 that means a spending limit, not a rate limit
}

func dialects(t *testing.T) map[string]dialect {
	t.Helper()
	fixtures := func(name string) map[string]string {
		replies := map[string]string{}
		for _, file := range []string{"text.sse", "text.json", "tool.sse", "tool.json"} {
			raw, err := os.ReadFile("testdata/" + name + "/" + file)
			if err != nil {
				t.Fatal(err)
			}
			replies[file] = string(raw)
		}
		return replies
	}
	openAIError := `data: {"error":{"message":"` + secretText + `","type":"server_error","code":null,"param":null}}` + "\n\n"
	return map[string]dialect{
		"fake": {
			path: chatPath, authorized: func(h http.Header) bool { return h.Get("Authorization") == "" },
			replies: fakeReplies(t), midStream: openAIError,
		},
		"openai": {
			name: "openai", path: chatPath,
			authorized: func(h http.Header) bool { return h.Get("Authorization") == "Bearer "+providerKey },
			replies:    fixtures("openai"), midStream: openAIError,
			broke: `{"error":{"message":"` + secretText + `","type":"insufficient_quota","code":"credit_balance_exhausted","param":null}}`,
		},
		"anthropic": {
			name: "anthropic", path: "/v1/messages",
			authorized: func(h http.Header) bool {
				return h.Get("X-Api-Key") == providerKey && h.Get("Anthropic-Version") == "2026-10-21" && h.Get("Authorization") == ""
			},
			replies:   fixtures("anthropic"),
			midStream: "event: error\ndata: " + `{"type":"error","error":{"type":"overloaded_error","message":"` + secretText + `"}}` + "\n\n",
			broke:     `{"type":"error","error":{"type":"rate_limit_error","message":"` + secretText + `","details":{"error_code":"enforced_spend_limit_reached"}}}`,
		},
	}
}

// fakeReplies records the fake provider, so it is held to the same suite.
func fakeReplies(t *testing.T) map[string]string {
	t.Helper()
	replies := map[string]string{}
	for name, script := range map[string]string{
		"text": `{"text":"` + answerText + `","chunk_runes":6}`,
		"tool": `{"tool_call":{"name":"get_weather","arguments":"{\"city\": \"Hà Nội\"}"}}`,
	} {
		for kind, stream := range map[string]bool{".sse": true, ".json": false} {
			recorder := httptest.NewRecorder()
			body := chatBody(stream, "fake:"+script, "")
			if stream {
				body = chatBody(true, "fake:"+script, `"stream_options":{"include_usage":true},`)
			}
			(&fakeprovider.Provider{}).ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, chatPath, strings.NewReader(body)))
			if recorder.Code != http.StatusOK {
				t.Fatalf("fake provider: %d %s", recorder.Code, recorder.Body)
			}
			replies[name+kind] = strings.ReplaceAll(recorder.Body.String(), "call_fake", "call_1")
		}
	}
	return replies
}

// upstream answers every call with one prepared reply, and keeps the last request.
type upstream struct {
	dialect   dialect
	mu        sync.Mutex
	last      string
	reply     string // a reply name, or empty to use status and body
	status    int
	header    map[string]string
	body      string
	cut       int  // send only this many events, if not negative
	reset     bool // then drop the connection, instead of ending cleanly
	injection string
}

func (u *upstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	u.mu.Lock()
	defer u.mu.Unlock()
	u.last = string(raw)
	if r.URL.Path != u.dialect.path || !u.dialect.authorized(r.Header) {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	for name, value := range u.header {
		w.Header().Set(name, value)
	}
	if u.reply == "" {
		w.WriteHeader(u.status)
		_, _ = io.WriteString(w, u.body)
		return
	}
	var request struct{ Stream bool }
	_ = json.Unmarshal(raw, &request, anyCase)
	if !request.Stream {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, u.dialect.replies[u.reply+".json"])
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	_ = http.NewResponseController(w).Flush()
	all := strings.SplitAfter(u.dialect.replies[u.reply+".sse"], "\n\n")
	before, after := all, []string(nil)
	if u.cut >= 0 {
		before, after = all[:u.cut], all[u.cut:]
	}
	if u.injection != "" { // the provider carries on as if nothing had happened
		before = append(append(slices.Clone(before), u.injection), after...)
	}
	for _, event := range before {
		_, _ = io.WriteString(w, event)
		_ = http.NewResponseController(w).Flush()
	}
	if u.reset {
		_ = http.NewResponseController(w).Flush()
		panic(http.ErrAbortHandler)
	}
}

func (u *upstream) set(change func()) {
	u.mu.Lock()
	defer u.mu.Unlock()
	change()
}

// forEachProvider runs the same check against every provider. This is the
// conformance suite: a new adapter must pass all of it.
func forEachProvider(t *testing.T, check func(*testing.T, *harness, *upstream)) {
	for name, d := range dialects(t) {
		t.Run(name, func(t *testing.T) {
			u := &upstream{dialect: d, cut: -1}
			h := start(t, options{provider: u, speaks: d.name, config: oneAttempt})
			h.forgiving = true
			check(t, h, u)
		})
	}
}

func events(u *upstream, reply string) int {
	return strings.Count(u.dialect.replies[reply+".sse"], "\n\n")
}

func TestConformanceText(t *testing.T) {
	forEachProvider(t, func(t *testing.T, h *harness, u *upstream) {
		u.set(func() { u.reply = "text" })
		whole := readCompletion(t, h.post(chatBody(false, "hi", "")))
		if got := whole.Choices[0].Message.Content; got == nil || *got != answerText {
			t.Errorf("content = %v", got)
		}
		if whole.Choices[0].FinishReason != "stop" || whole.Model != "chat-default" || !strings.HasPrefix(whole.ID, "chatcmpl-req_") {
			t.Errorf("completion = %+v", whole)
		}
		if whole.Usage == nil || whole.Usage.TotalTokens == 0 {
			t.Error("usage is missing")
		}
		for _, usage := range []bool{false, true} {
			extra := ""
			if usage {
				extra = `"stream_options":{"include_usage":true},`
			}
			s := readStream(t, h.post(chatBody(true, "hi", extra)))
			if !s.complete() || s.content != answerText || s.finish != "stop" {
				t.Errorf("stream = %+v", s)
			}
			if len(s.ids) != 1 || len(s.models) != 1 || !s.models["chat-default"] {
				t.Errorf("ids %v, models %v", s.ids, s.models)
			}
			if (s.usageChunks == 1) != usage {
				t.Errorf("usage requested %v, got %d usage chunks", usage, s.usageChunks)
			}
		}
	})
}

func TestConformanceUsageIsATotalNotASum(t *testing.T) {
	for _, name := range []string{"openai", "anthropic"} { // the fake provider counts for itself
		t.Run(name, func(t *testing.T) {
			u := &upstream{dialect: dialects(t)[name], cut: -1, reply: "text"}
			h := start(t, options{provider: u, speaks: name})
			for _, stream := range []bool{false, true} {
				resp := h.post(chatBody(stream, "hi", ""))
				_, _ = io.Copy(io.Discard, resp.Body)
			}
			eventually(t, "both log lines", func() bool { return strings.Count(h.logs.String(), `"msg":"request"`) == 2 })
			if got := strings.Count(h.logs.String(), `"prompt_tokens":12,"completion_tokens":9`); got != 2 {
				t.Errorf("%d of 2 requests recorded 12 and 9 tokens: %s", got, h.logs)
			}
		})
	}
}

func TestConformanceToolCall(t *testing.T) {
	forEachProvider(t, func(t *testing.T, h *harness, u *upstream) {
		u.set(func() { u.reply = "tool" })
		city := func(arguments string) string {
			var decoded struct{ City string }
			if err := json.Unmarshal([]byte(arguments), &decoded, anyCase); err != nil {
				t.Errorf("arguments %q: %v", arguments, err)
			}
			return decoded.City
		}
		whole := readCompletion(t, h.post(chatBody(false, "weather?", weatherTool)))
		calls := whole.Choices[0].Message.ToolCalls
		if len(calls) != 1 || calls[0].ID != "call_1" || calls[0].Function.Name != "get_weather" || city(calls[0].Function.Arguments) != "Hà Nội" {
			t.Errorf("tool calls = %+v", calls)
		}
		if whole.Choices[0].FinishReason != "tool_calls" {
			t.Errorf("finish = %q", whole.Choices[0].FinishReason)
		}
		s := readStream(t, h.post(chatBody(true, "weather?", weatherTool)))
		if !s.complete() || s.finish != "tool_calls" || s.toolName != "get_weather" || city(s.toolArguments) != "Hà Nội" {
			t.Errorf("stream = %+v", s)
		}
	})
}

// Covers INV-06 and INV-14, FS-01 and FS-02.
func TestConformanceCutAtEveryEventBoundary(t *testing.T) {
	forEachProvider(t, func(t *testing.T, h *harness, u *upstream) {
		for _, reply := range []string{"text", "tool"} {
			for cut := range events(u, reply) {
				for _, reset := range []bool{false, true} {
					u.set(func() { u.reply, u.cut, u.reset = reply, cut, reset })
					resp := h.post(chatBody(true, "hi", weatherTool))
					label := fmt.Sprintf("%s cut after %d events, reset %v", reply, cut, reset)
					if resp.StatusCode != http.StatusOK {
						if e := readError(t, resp.Body); e.Code != "provider_outcome_unknown" || resp.Header.Get("X-Should-Retry") != "false" {
							t.Errorf("%s: %d %+v", label, resp.StatusCode, e)
						}
						continue
					}
					s := readStream(t, resp)
					if s.done || s.err == nil || s.err.Code != "stream_interrupted" {
						t.Errorf("%s: looks complete: %+v", label, s)
					}
				}
			}
		}
	})
}

// Covers FS-09 and T-10: an error after output is explicit and says nothing private.
func TestConformanceErrorAfterEveryEvent(t *testing.T) {
	forEachProvider(t, func(t *testing.T, h *harness, u *upstream) {
		for cut := range events(u, "text") {
			for _, injection := range []string{u.dialect.midStream, "data: {broken " + secretText + "\n\n"} {
				u.set(func() { u.reply, u.cut, u.injection = "text", cut, injection })
				resp := h.post(chatBody(true, "hi", ""))
				raw, err := io.ReadAll(resp.Body)
				if err != nil {
					t.Fatal(err)
				}
				if body := string(raw); !strings.Contains(body, `"error"`) || strings.Contains(body, "[DONE]") || strings.Contains(body, secretText) {
					t.Errorf("after %d events: %s", cut, body)
				}
			}
		}
		if strings.Contains(h.logs.String(), secretText) {
			t.Error("provider text reached the logs")
		}
	})
}

func TestConformanceRefusedCalls(t *testing.T) {
	type refusal struct {
		status            int
		header            map[string]string
		body              string
		want              int
		code, after, stop string
	}
	private := `{"error":{"message":"` + secretText + `"}}`
	tests := map[string]refusal{
		"rate limited":    {429, map[string]string{"Retry-After": "7"}, private, 503, "no_healthy_deployment", "7", ""},
		"unavailable":     {503, nil, private, 503, "no_healthy_deployment", "", ""},
		"overloaded":      {529, nil, private, 503, "no_healthy_deployment", "", ""},
		"told to stop":    {503, map[string]string{"X-Should-Retry": "false"}, private, 503, "no_healthy_deployment", "", "false"},
		"failed for good": {500, map[string]string{"X-Should-Retry": "false"}, private, 502, "provider_error", "", "false"},
		"internal error":  {500, nil, private, 502, "provider_error", "", ""},
		"bad credential":  {401, nil, private, 502, "provider_error", "", "false"},
		"bad request":     {400, nil, private, 502, "provider_error", "", "false"},
		"redirect":        {307, map[string]string{"Location": "https://evil.test/"}, private, 502, "provider_error", "", "false"},
	}
	forEachProvider(t, func(t *testing.T, h *harness, u *upstream) {
		cases := map[string]refusal{}
		for name, test := range tests {
			cases[name] = test
		}
		if u.dialect.broke != "" {
			cases["out of funds"] = refusal{429, nil, u.dialect.broke, 503, "no_healthy_deployment", "", "false"}
		}
		for name, test := range cases {
			for _, stream := range []bool{false, true} {
				u.set(func() { u.reply, u.status, u.header, u.body = "", test.status, test.header, test.body })
				resp := h.post(chatBody(stream, "hi", ""))
				got := readError(t, resp.Body)
				if resp.StatusCode != test.want || got.Code != test.code || strings.Contains(got.Message, secretText) {
					t.Errorf("%s, stream %v: %d %+v", name, stream, resp.StatusCode, got)
				}
				if a, s := resp.Header.Get("Retry-After"), resp.Header.Get("X-Should-Retry"); s != test.stop || test.after != "" && a != test.after {
					t.Errorf("%s, stream %v: Retry-After %q, X-Should-Retry %q", name, stream, a, s)
				}
			}
		}
	})
}

// A provider that refuses the call and then stalls has still refused it.
func TestConformanceRefusalWithStalledBody(t *testing.T) {
	for name, d := range dialects(t) {
		t.Run(name, func(t *testing.T) {
			stalled := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Retry-After", "7")
				w.WriteHeader(http.StatusTooManyRequests)
				_ = http.NewResponseController(w).Flush()
				<-r.Context().Done()
			})
			h := start(t, options{provider: stalled, speaks: d.name, config: func(c *Config) {
				c.ProviderIdleTimeout, c.RequestTimeout = 800*time.Millisecond, 4*time.Second
			}})
			var group sync.WaitGroup
			for i := range 10 {
				group.Go(func() {
					began := time.Now()
					resp, err := h.client.Do(h.request(t.Context(), chatBody(i%2 == 0, "hi", "")))
					if err != nil {
						t.Error(err)
						return
					}
					defer func() { _ = resp.Body.Close() }()
					if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") != "7" || time.Since(began) > 3*time.Second {
						t.Errorf("stream %v: status %d after %v", i%2 == 0, resp.StatusCode, time.Since(began))
					}
				})
			}
			group.Wait()
		})
	}
}

// Covers INV-10: neither the provider credential nor hidden reasoning gets out.
func TestConformanceNothingPrivateLeaks(t *testing.T) {
	forEachProvider(t, func(t *testing.T, h *harness, u *upstream) {
		var seen strings.Builder
		for _, reply := range []string{"text", "tool"} {
			for _, stream := range []bool{false, true} {
				u.set(func() { u.reply = reply })
				resp := h.post(chatBody(stream, "canary-prompt", weatherTool))
				raw, _ := io.ReadAll(resp.Body)
				seen.Write(raw)
				fmt.Fprint(&seen, resp.Header)
			}
		}
		eventually(t, "spans", func() bool { return len(h.spans.GetSpans()) == 12 })
		fmt.Fprintf(&seen, "%s %+v", h.logs, h.spans.GetSpans())
		if strings.Contains(seen.String(), "canary") {
			t.Errorf("private text got out: %s", seen.String())
		}
	})
}

// The second step of a tool loop: the result goes back with the matching ID.
func TestConformanceToolResultRoundTrip(t *testing.T) {
	body := `{"model":"chat-default",` + weatherTool + `"messages":[
		{"role":"system","content":"Be brief."},
		{"role":"user","content":"weather?"},
		{"role":"assistant","content":null,"tool_calls":[
			{"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Hà Nội\"}"}},
			{"id":"call_2","type":"function","function":{"name":"get_weather","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"call_1","content":"20"},
		{"role":"tool","tool_call_id":"call_2","content":"30"},
		{"role":"user","content":"And tomorrow?"}]}`
	forEachProvider(t, func(t *testing.T, h *harness, u *upstream) {
		u.set(func() { u.reply = "text" })
		resp := h.post(body)
		readCompletion(t, resp)
		warning := map[string]string{"anthropic": "reasoning_not_preserved"}[u.dialect.name]
		if got := resp.Header.Get("X-Tollgate-Warning"); got != warning {
			t.Errorf("warning = %q, want %q", got, warning)
		}
		var sent, want struct{ Messages any }
		if err := json.Unmarshal([]byte(u.last), &sent, anyCase); err != nil {
			t.Fatal(err)
		}
		expected := body
		if u.dialect.name == "anthropic" {
			expected = `{"messages":[
				{"role":"user","content":[{"type":"text","text":"weather?"}]},
				{"role":"assistant","content":[
					{"type":"tool_use","id":"call_1","name":"get_weather","input":{"city":"Hà Nội"}},
					{"type":"tool_use","id":"call_2","name":"get_weather","input":{}}]},
				{"role":"user","content":[
					{"type":"tool_result","tool_use_id":"call_1","content":[{"type":"text","text":"20"}]},
					{"type":"tool_result","tool_use_id":"call_2","content":[{"type":"text","text":"30"}]},
					{"type":"text","text":"And tomorrow?"}]}]}`
		}
		if err := json.Unmarshal([]byte(expected), &want, anyCase); err != nil {
			t.Fatal(err)
		}
		if u.dialect.name != "anthropic" { // content null and absent mean the same
			for _, m := range want.Messages.([]any) {
				if m := m.(map[string]any); m["content"] == nil {
					delete(m, "content")
				}
			}
		}
		if !reflect.DeepEqual(sent, want) {
			t.Errorf("sent %v\nwant %v", sent, want)
		}
	})
}
