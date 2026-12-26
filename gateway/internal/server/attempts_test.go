package server

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ductai202/tollgate-ai/gateway/internal/admission"
	"github.com/ductai202/tollgate-ai/gateway/internal/provider"
	"github.com/ductai202/tollgate-ai/gateway/internal/redistest"
)

const (
	good       = `{"text":"from %s","chunk_runes":3}`
	noFunds    = "no funds"
	noUse      = "no use" // a 503 that says that a repeat cannot help
	budgetGone = "budget_exceeded"
)

// play is a provider that follows one script for each call of a deployment, and
// then answers well. It writes everything that happens, in order.
type play struct {
	mu      sync.Mutex
	scripts map[string][]string
	events  []string
	last    time.Time
	gaps    []time.Duration // between calls
	real    http.Handler
}

func (p *play) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var request map[string]any
	if err := json.UnmarshalRead(r.Body, &request); err != nil {
		panic(err)
	}
	deployment := strings.TrimPrefix(request["model"].(string), "model of ")
	p.mu.Lock()
	script := fmt.Sprintf(good, deployment)
	if left := p.scripts[deployment]; len(left) > 0 {
		script, p.scripts[deployment] = left[0], left[1:]
	}
	p.events = append(p.events, "call "+deployment)
	if !p.last.IsZero() {
		p.gaps = append(p.gaps, time.Since(p.last))
	}
	p.last = time.Now()
	p.mu.Unlock()
	if script == noFunds {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"type":"insufficient_quota"}}`))
		return
	}
	if script == noUse {
		w.Header().Set("X-Should-Retry", "false")
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	messages := request["messages"].([]any)
	messages[len(messages)-1].(map[string]any)["content"] = "fake:" + script
	raw, err := json.Marshal(request)
	if err != nil {
		panic(err)
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))
	p.real.ServeHTTP(w, r)
}

func (p *play) note(event string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.events = append(p.events, event)
}

func (p *play) calls() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var list []string
	for _, event := range p.events {
		if deployment, ok := strings.CutPrefix(event, "call d_"); ok {
			list = append(list, deployment)
		}
	}
	return strings.Join(list, " ")
}

type stage struct {
	scripts     map[string][]string
	deployments []string // default: a and b
	uncertain   bool     // retry_uncertain
	config      func(*Config)
	gate        Gate
	snapshot    func(string) string
}

// perform starts a gateway whose alias has these deployments, by priority.
func perform(t *testing.T, s stage) (*harness, *play) {
	t.Helper()
	if s.deployments == nil {
		s.deployments = []string{"a", "b"}
	}
	var deployments []object
	scripts := map[string][]string{}
	for _, name := range s.deployments {
		deployments = append(deployments, object{"id": "d_" + name, "price": price(1_000_000)})
		scripts["d_"+name] = slices.Clone(s.scripts[name])
	}
	p := &play{scripts: scripts}
	h := start(t, options{
		provider: p, gate: s.gate,
		config: func(c *Config) {
			c.ProviderIdleTimeout = 400 * time.Millisecond // enough for a busy machine
			if s.config != nil {
				s.config(c)
			}
		},
		snapshot: func(document string) string {
			document = models("priority", deployments...)(document)
			if s.uncertain {
				document = strings.Replace(document, `"retry_uncertain":false`, `"retry_uncertain":true`, 1)
			}
			if s.snapshot != nil {
				document = s.snapshot(document)
			}
			return document
		},
	})
	p.real = h.provider
	return h, p
}

// answer reads a whole answer, in either form.
func answer(t *testing.T, resp *http.Response, stream bool) string {
	t.Helper()
	if stream {
		got := readStream(t, resp)
		if !got.complete() {
			t.Fatalf("incomplete: %+v", got)
		}
		return got.content
	}
	return *readCompletion(t, resp).Choices[0].Message.Content
}

func status(code int) string { return fmt.Sprintf(`{"status":%d}`, code) }

// Covers the table of the design, and INV-08: what is charged for the failed call.
func TestEachFailureIsRepeatedOnlyWhereItMay(t *testing.T) {
	const (
		never = iota
		elsewhere
		anywhere
		ifAllowed
	)
	type failure struct {
		script  string
		again   int
		charged bool
	}
	failures := map[string]failure{
		"429": {status(429), anywhere, false}, "503": {status(503), anywhere, false}, "529": {status(529), anywhere, false},
		"500": {status(500), anywhere, true}, "502": {status(502), anywhere, true}, "504": {status(504), anywhere, true},
		"401": {status(401), elsewhere, false}, "403": {status(403), elsewhere, false}, "404": {status(404), elsewhere, false},
		"no funds": {noFunds, elsewhere, false}, "no use": {noUse, elsewhere, false},
		"400": {status(400), never, false}, "422": {status(422), never, false}, "408": {status(408), never, true},
		"lost connection": {`{"disconnect_after":0}`, ifAllowed, true},
	}
	streamed := map[string]failure{
		"silence": {`{"hang_after":0}`, ifAllowed, true}, "broken event": {`{"malformed_after":0}`, ifAllowed, true},
		"early end": {`{"end_after":0}`, ifAllowed, true}, "lost after the role": {`{"disconnect_after":1}`, ifAllowed, true},
	}
	for _, stream := range []bool{false, true} {
		cases := map[string]failure{}
		for name, f := range failures {
			cases[name] = f
		}
		if stream {
			for name, f := range streamed {
				cases[name] = f
			}
		}
		for name, f := range cases {
			for _, uncertain := range []bool{false, true} {
				for _, only := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s, stream %v, uncertain %v, only one %v", name, stream, uncertain, only), func(t *testing.T) {
						t.Parallel()
						gate := &scriptedGate{}
						s := stage{scripts: map[string][]string{"a": {f.script}}, uncertain: uncertain, gate: gate}
						want, from := "a b", "from d_b"
						if only {
							s.deployments, want, from = []string{"a"}, "a a", "from d_a"
						}
						repeat := f.again == anywhere || f.again == elsewhere && !only || f.again == ifAllowed && uncertain
						h, p := perform(t, s)
						resp := h.post(chatBody(stream, "hi", ""))
						if repeat {
							if got := answer(t, resp, stream); got != from {
								t.Errorf("answer = %q", got)
							}
						} else {
							want = "a"
							if resp.StatusCode < 500 {
								t.Errorf("status %d", resp.StatusCode)
							}
						}
						if got := p.calls(); got != want {
							t.Errorf("calls: %s, want %s", got, want)
						}
						eventually(t, "settlements", func() bool { return len(gate.settled()) == len(strings.Fields(want)) })
						first := gate.settled()[0]
						if (first.result != nil) != f.charged {
							t.Fatalf("the failed call was charged %+v", first.result)
						}
						if f.charged && (first.result.Kind != admission.UncertainHold || first.result.Cost != gate.admitted[0].Cost || first.result.Cost == 0) {
							t.Errorf("charged %+v of %d", first.result, gate.admitted[0].Cost)
						}
					})
				}
			}
		}
	}
}

// Covers INV-07 and INV-14: whatever the client has received decides. Nothing of a
// failed attempt may stay, and nothing is repeated once a part of the answer is out.
func TestOutputOfTwoAttemptsNeverMixes(t *testing.T) {
	for _, output := range []string{`"text":"wrong","chunk_runes":1`, `"text":"","tool_call":{"name":"pay","arguments":"{\"sum\":1}"}`} {
		for _, failure := range []string{"disconnect_after", "end_after", "malformed_after", "hang_after"} {
			for position := range 7 {
				t.Run(fmt.Sprintf("%s %d, %s", failure, position, output[8:13]), func(t *testing.T) {
					t.Parallel()
					h, p := perform(t, stage{uncertain: true, scripts: map[string][]string{"a": {fmt.Sprintf(`{%s,"%s":%d}`, output, failure, position)}}})
					got := readStream(t, h.post(chatBody(true, "hi", "")))
					switch calls := p.calls(); calls {
					case "a b":
						if got.content != "from d_b" || got.toolName != "" || !got.complete() {
							t.Errorf("mixed: %+v", got)
						}
						if position > 1 && !strings.Contains(output, `"text":""`) {
							t.Error("repeated after output")
						}
					case "a":
						if strings.Contains(got.content, "from") || got.content == "" && got.toolName == "" {
							t.Errorf("got %+v", got)
						}
					default:
						t.Errorf("calls: %s", calls)
					}
					if len(got.ids) != 1 || len(got.models) != 1 {
						t.Errorf("the client sees two answers: %v %v", got.ids, got.models)
					}
				})
			}
		}
	}
}

func TestAtMostThreeAttempts(t *testing.T) {
	always := []string{status(500), status(500), status(500), status(500)}
	scripts := map[string][]string{"a": always, "b": always, "c": always, "d": always}
	for want, deployments := range map[string][]string{"a b c": {"a", "b", "c", "d"}, "a b b": {"a", "b"}, "a a a": {"a"}} {
		h, p := perform(t, stage{deployments: deployments, scripts: scripts})
		resp := h.post(chatBody(false, "hi", ""))
		if e := readError(t, resp.Body); resp.StatusCode != http.StatusBadGateway || e.Code != "provider_error" {
			t.Errorf("status %d, %+v", resp.StatusCode, e)
		}
		if got := p.calls(); got != want {
			t.Errorf("calls: %s, want %s", got, want)
		}
	}
}

func TestADeploymentThatWasLeftOutIsNeverAFallback(t *testing.T) {
	h, p := perform(t, stage{deployments: []string{"a", "b", "c"}, scripts: map[string][]string{"a": {status(503)}}, snapshot: func(document string) string {
		var snapshot object
		if err := json.Unmarshal([]byte(document), &snapshot); err != nil {
			t.Fatal(err)
		}
		snapshot["deployments"].([]any)[1].(object)["region"] = "mars"
		raw, err := json.Marshal(snapshot)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}})
	if got := answer(t, h.post(chatBody(false, "hi", "")), false); got != "from d_c" || p.calls() != "a c" {
		t.Errorf("%q after %s", got, p.calls())
	}
}

func TestOnlyTheSameDeploymentIsWaitedFor(t *testing.T) {
	limited := `{"status":429,"retry_after":"1"}`
	h, p := perform(t, stage{scripts: map[string][]string{"a": {limited}}})
	answer(t, h.post(chatBody(false, "hi", "")), false)
	if p.gaps[0] > 500*time.Millisecond {
		t.Errorf("waited %v for another deployment", p.gaps[0])
	}
	h, p = perform(t, stage{deployments: []string{"a"}, scripts: map[string][]string{"a": {limited}}})
	answer(t, h.post(chatBody(false, "hi", "")), false)
	if p.gaps[0] < time.Second {
		t.Errorf("waited only %v", p.gaps[0])
	}
}

func TestALongWaitIsLeftToTheClient(t *testing.T) {
	h, p := perform(t, stage{deployments: []string{"a"}, scripts: map[string][]string{"a": {`{"status":429,"retry_after":"11"}`}}})
	resp := h.post(chatBody(false, "hi", ""))
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") != "11" || p.calls() != "a" {
		t.Errorf("status %d, Retry-After %q, calls %s", resp.StatusCode, resp.Header.Get("Retry-After"), p.calls())
	}
	h, p = perform(t, stage{deployments: []string{"a"}, scripts: map[string][]string{"a": {`{"status":429,"retry_after":"2"}`}}, config: func(c *Config) {
		c.RequestTimeout = time.Second
	}})
	started := time.Now()
	resp = h.post(chatBody(false, "hi", ""))
	if e := readError(t, resp.Body); e.Code != "no_healthy_deployment" || p.calls() != "a" || time.Since(started) > 700*time.Millisecond {
		t.Errorf("%+v after %v, calls %s", e, time.Since(started), p.calls())
	}
}

func TestBackoffIsRandomAndGrows(t *testing.T) {
	for number, most := range map[int]time.Duration{1: 200 * time.Millisecond, 2: 400 * time.Millisecond} {
		seen := map[time.Duration]bool{}
		longest := time.Duration(0)
		for range 500 {
			wait := backoff(number, 0)
			seen[wait], longest = true, max(longest, wait)
		}
		if len(seen) < 100 || longest > most || longest < most*3/4 {
			t.Errorf("repeat %d: %d values, the longest %v", number, len(seen), longest)
		}
		if got := backoff(number, 3*time.Second); got != 3*time.Second {
			t.Errorf("waits %v instead of 3 s", got)
		}
	}
}

func TestTheClientSeesOneQuietStreamDuringAWait(t *testing.T) {
	h, p := perform(t, stage{deployments: []string{"a"}, scripts: map[string][]string{"a": {`{"status":429,"retry_after":"1"}`}}, config: func(c *Config) {
		c.KeepAliveInterval = 100 * time.Millisecond
	}})
	resp := h.post(chatBody(true, "hi", ""))
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if n := bytes.Count(raw, []byte(": keep-alive")); n < 5 || n > 12 {
		t.Errorf("%d comments in one second", n)
	}
	if !bytes.HasSuffix(raw, []byte("data: [DONE]\n\n")) || bytes.Contains(raw, []byte("error")) || p.calls() != "a a" {
		t.Errorf("calls %s, stream %s", p.calls(), raw)
	}
}

func TestAnErrorAfterKeepAlivesEndsTheStream(t *testing.T) {
	h, _ := perform(t, stage{deployments: []string{"a"}, scripts: map[string][]string{"a": {`{"status":429,"retry_after":"1"}`, status(400)}}, config: func(c *Config) {
		c.KeepAliveInterval = 100 * time.Millisecond
	}})
	got := readStream(t, h.post(chatBody(true, "hi", "")))
	if got.err == nil || got.err.Code != "provider_error" || got.done {
		t.Errorf("got %+v", got)
	}
}

// notedGate writes admissions and closings into the same list as the calls.
type notedGate struct{ play *play }

func (g *notedGate) Admit(_ context.Context, request admission.Request) (admission.Decision, error) {
	g.play.note(fmt.Sprint("admit ", request.Attempt.Number, " ", request.Attempt.DeploymentID))
	return admission.Decision{}, nil
}

func (g *notedGate) Close(_ context.Context, request admission.Request, result *admission.Result) error {
	outcome := "free"
	if result != nil {
		outcome = result.Outcome
	}
	g.play.note(fmt.Sprint("close ", request.Attempt.Number, " ", outcome))
	return nil
}

// Covers INV-12. The old attempt is closed first, or it would hold the only lease.
func TestEveryAttemptHasItsOwnReservation(t *testing.T) {
	gate := &notedGate{}
	h, p := perform(t, stage{gate: gate, scripts: map[string][]string{"a": {status(500)}, "b": {status(503)}}})
	gate.play = p
	answer(t, h.post(chatBody(true, "hi", "")), true)
	const want = "admit 1 d_a, call d_a, close 1 provider_error, admit 2 d_b, call d_b, close 2 free, admit 3 d_b, call d_b, close 3 completed"
	eventually(t, "the last closing", func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return len(p.events) == 9
	})
	if got := strings.Join(p.events, ", "); got != want {
		t.Errorf("events: %s", got)
	}
}

func TestAttemptsShareOneSmallLimit(t *testing.T) {
	gate, err := admission.Connect(redistest.Address(t), admission.Options{Insecure: true, Lease: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gate.Disconnect() }()
	tenant := redistest.ID("t")
	h, p := perform(t, stage{gate: gate, scripts: map[string][]string{"a": {status(503)}, "b": {status(500)}}, snapshot: func(s string) string {
		s = strings.ReplaceAll(s, "t_dev", tenant)
		return strings.Replace(s, `"limits":[]`, `"limits":[{"scope":"tenant","id":"`+tenant+`","concurrency":1,"rpm":1,"burst":1,"monthly_budget_micro_usd":1000000}]`, 1)
	}})
	if got := answer(t, h.post(chatBody(false, "hi", "")), false); got != "from d_b" || p.calls() != "a b b" {
		t.Errorf("%q after %s", got, p.calls())
	}
	resp := h.post(chatBody(false, "hi", ""))
	if e := readError(t, resp.Body); e.Code != "rate_limited" {
		t.Errorf("the second request: %+v", e)
	}
}

func TestARetryThatIsNotAdmittedReturnsTheProvidersError(t *testing.T) {
	for name, refuse := range map[string]func() (admission.Decision, error){
		"budget": func() (admission.Decision, error) { return admission.Decision{Refused: admission.Budget}, nil },
		"Redis":  func() (admission.Decision, error) { return admission.Decision{}, admission.ErrNotAsked },
	} {
		var asked int
		gate := &scriptedGate{admit: func(context.Context) (admission.Decision, error) {
			if asked++; asked > 1 {
				return refuse()
			}
			return admission.Decision{}, nil
		}}
		h, p := perform(t, stage{gate: gate, scripts: map[string][]string{"a": {status(500)}}})
		resp := h.post(chatBody(false, "hi", ""))
		if e := readError(t, resp.Body); e.Code != "provider_error" || p.calls() != "a" {
			t.Errorf("%s: %+v, calls %s", name, e, p.calls())
		}
		eventually(t, "both reasons in the log", func() bool {
			logs := h.logs.String()
			return strings.Contains(logs, `"provider_status":500`) && strings.Contains(logs, "attempt 2 was not admitted") &&
				(name != "budget" || strings.Contains(logs, budgetGone))
		})
		if closed := len(gate.settled()); closed != 1 {
			t.Errorf("%s: %d reservations closed", name, closed)
		}
	}
}

// The last error may be harmless to repeat, although an earlier attempt was not.
func TestOneUncertainAttemptMakesTheWholeAnswerUncertain(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for script, want := range map[string]string{`{"disconnect_after":0}`: "false", status(503): ""} {
			overloaded := []string{status(503), status(503)}
			h, _ := perform(t, stage{uncertain: true, scripts: map[string][]string{"a": {script}, "b": overloaded}})
			resp := h.post(chatBody(stream, "hi", ""))
			if e := readError(t, resp.Body); e.Code != "no_healthy_deployment" || resp.Header.Get("X-Should-Retry") != want {
				t.Errorf("after %s: %+v, X-Should-Retry %q", script, e, resp.Header.Get("X-Should-Retry"))
			}
		}
	}
}

func TestNothingIsRepeatedForAClientThatLeft(t *testing.T) {
	h, p := perform(t, stage{deployments: []string{"a"}, scripts: map[string][]string{"a": {`{"status":429,"retry_after":"1"}`}}})
	ctx, leave := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer leave()
	if resp, err := h.client.Do(h.request(ctx, chatBody(false, "hi", ""))); err == nil {
		_ = resp.Body.Close()
	}
	eventually(t, "the end", func() bool { return strings.Contains(h.logs.String(), `"outcome":"client_cancelled"`) })
	time.Sleep(time.Second)
	if p.calls() != "a" {
		t.Errorf("calls %s", p.calls())
	}
}

func TestShutdownEndsAWait(t *testing.T) {
	h, p := perform(t, stage{deployments: []string{"a"}, scripts: map[string][]string{"a": {`{"status":429,"retry_after":"9"}`}}})
	ended := make(chan wireError, 1)
	go func() {
		resp, err := h.client.Do(h.request(t.Context(), chatBody(false, "hi", "")))
		if err != nil {
			ended <- wireError{Message: err.Error()}
			return
		}
		defer func() { _ = resp.Body.Close() }()
		ended <- readError(t, resp.Body)
	}()
	eventually(t, "the first call", func() bool { return p.calls() == "a" })
	time.Sleep(50 * time.Millisecond)
	h.server.Shutdown()
	select {
	case e := <-ended:
		if e.Code != "no_healthy_deployment" {
			t.Errorf("error = %+v", e)
		}
	case <-time.After(waitLimit):
		t.Fatal("the wait outlived the gateway")
	}
}

// A provider that never says anything useful must not fill the memory.
func TestHeldBackOutputIsBounded(t *testing.T) {
	released := make(chan struct{})
	h := start(t, options{
		snapshot: func(s string) string {
			return strings.Replace(s, `"retry_uncertain": false`, `"retry_uncertain": true`, 1)
		},
		provider: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			for range 3000 {
				_, _ = w.Write([]byte(`data: {"id":"x","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}` + "\n\n"))
			}
			_ = http.NewResponseController(w).Flush()
			<-released
			panic(http.ErrAbortHandler)
		}),
	})
	resp := h.post(chatBody(true, "hi", "")) // returns when the first chunk arrives, although there is no content yet
	close(released)
	if got := readStream(t, resp); got.err == nil || got.err.Code != "stream_interrupted" || got.chunks < 3000 {
		t.Errorf("%d chunks, then %+v", got.chunks, got.err)
	}
}

func TestEveryAttemptIsInLogAndTrace(t *testing.T) {
	h, _ := perform(t, stage{scripts: map[string][]string{"a": {status(500)}}})
	answer(t, h.post(chatBody(false, "hi", "")), false)
	eventually(t, "the attempts", func() bool {
		logs := h.logs.String()
		return strings.Contains(logs, `"attempts":[{"deployment":"d_a","outcome":"provider_error","provider_status":500`) &&
			strings.Contains(logs, `{"deployment":"d_b","outcome":"completed","provider_status":200`) && strings.Contains(logs, `"deployment":"d_b"`)
	})
	var calls []string
	for _, span := range h.spans.GetSpans() {
		if span.Name != "provider.call" {
			continue
		}
		for _, a := range span.Attributes {
			if a.Key == "tollgate.deployment" || a.Key == "tollgate.attempt" {
				calls = append(calls, a.Value.String())
			}
		}
	}
	if got := strings.Join(calls, " "); got != "1 d_a 2 d_b" {
		t.Errorf("spans: %s", got)
	}
}

// Covers INV-12: the reservation, and the charge, are those of the deployment that is called.
func TestEveryAttemptHasItsOwnPrice(t *testing.T) {
	gate := &scriptedGate{}
	h, _ := perform(t, stage{gate: gate, scripts: map[string][]string{"a": {status(500)}, "b": {status(500), status(500)}}, snapshot: models("priority",
		object{"id": "d_a", "price": price(1_000_000)}, object{"id": "d_b", "price": price(5_000_000)})})
	_ = h.post(chatBody(false, "hi", ""))
	eventually(t, "settlements", func() bool { return len(gate.settled()) == 3 })
	for i, each := range []int64{1, 5, 5} {
		reserved, closed := gate.admitted[i], gate.settled()[i].result
		if want := each * reserved.Attempt.OutputTokens; reserved.Cost != want || closed == nil || closed.Cost != want {
			t.Errorf("attempt %d reserved %d and was charged %+v, want %d", i+1, reserved.Cost, closed, want)
		}
	}
}

func TestEveryAttemptHasItsOwnCredential(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	h := start(t, options{
		speaks:   "openai",
		snapshot: models("priority", object{"id": "d_a", "credential_ref": "key-a"}, object{"id": "d_b", "credential_ref": "key-b"}),
		provider: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			seen = append(seen, r.Header.Get("Authorization"))
			w.WriteHeader(http.StatusServiceUnavailable)
		}),
	})
	h.server.credentials = func(ref string) (string, error) { return "secret of " + ref, nil }
	_ = h.post(chatBody(false, "hi", ""))
	mu.Lock()
	defer mu.Unlock()
	if got := strings.Join(seen, ", "); got != "Bearer secret of key-a, Bearer secret of key-b, Bearer secret of key-b" {
		t.Errorf("credentials: %s", got)
	}
}

// The most common reason to move on: the provider cannot be reached at all.
func TestAProviderThatCannotBeReachedIsReplaced(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, only := range []bool{false, true} {
			gate := &scriptedGate{}
			s := stage{gate: gate}
			if only {
				s.deployments = []string{"a"}
			}
			h, p := perform(t, s)
			h.policies.Current().Deployments[0].BaseURL = "http://127.0.0.1:1"
			resp := h.post(chatBody(stream, "hi", ""))
			closed := 2
			if only { // it is tried again too
				closed = 3
				if resp.StatusCode != http.StatusBadGateway || resp.Header.Get("X-Should-Retry") != "" {
					t.Errorf("status %d, X-Should-Retry %q", resp.StatusCode, resp.Header.Get("X-Should-Retry"))
				}
			} else if got := answer(t, resp, stream); got != "from d_b" || p.calls() != "b" {
				t.Errorf("%q after %s", got, p.calls())
			}
			eventually(t, "settlements", func() bool { return len(gate.settled()) == closed })
			if first := gate.settled()[0].result; first != nil {
				t.Errorf("a call that was never sent was charged %+v", first)
			}
		}
	}
}

func TestEveryFormOfRetryAfterIsHonored(t *testing.T) {
	in := func(d time.Duration) string { return time.Now().Add(d).UTC().Format(http.TimeFormat) }
	for name, script := range map[string]string{
		"a date":           fmt.Sprintf(`{"status":429,"retry_after":%q}`, in(3*time.Second)), // the format has whole seconds
		"after a real 5xx": `{"status":500,"retry_after":"1"}`,
	} {
		h, p := perform(t, stage{deployments: []string{"a"}, scripts: map[string][]string{"a": {script}}})
		answer(t, h.post(chatBody(false, "hi", "")), false)
		if p.gaps[0] < time.Second {
			t.Errorf("%s: waited only %v", name, p.gaps[0])
		}
	}
	if got := parseRetryAfter(in(-time.Hour)); got != 0 {
		t.Errorf("a date in the past gives %v", got)
	}
	if got := parseRetryAfter(in(100 * time.Hour)); got != time.Hour {
		t.Errorf("a distant date gives %v", got)
	}
}

// Without the whole body, an empty account looks like a rate limit.
func TestAnUnreadableRefusalIsNotRepeatedThere(t *testing.T) {
	calls := make(chan struct{}, 9)
	h := start(t, options{provider: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls <- struct{}{}
		w.WriteHeader(http.StatusTooManyRequests)
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
	})})
	resp := h.post(chatBody(false, "hi", ""))
	if resp.StatusCode != http.StatusServiceUnavailable || len(calls) != 1 {
		t.Errorf("status %d after %d calls", resp.StatusCode, len(calls))
	}
}

func TestAClientThatLeavesDuringAdmissionIsRecordedAsSuch(t *testing.T) {
	ctx, leave := context.WithCancel(t.Context())
	defer leave()
	asked := 0
	gate := &scriptedGate{admit: func(ctx context.Context) (admission.Decision, error) {
		if asked++; asked == 1 {
			return admission.Decision{}, nil
		}
		leave()
		<-ctx.Done()
		return admission.Decision{}, ctx.Err()
	}}
	h, p := perform(t, stage{gate: gate, scripts: map[string][]string{"a": {status(500)}}})
	if resp, err := h.client.Do(h.request(ctx, chatBody(false, "hi", ""))); err == nil {
		_ = resp.Body.Close()
	}
	eventually(t, "the log line", func() bool { return strings.Contains(h.logs.String(), `"msg":"request"`) })
	if !strings.Contains(h.logs.String(), `"outcome":"client_cancelled","status"`) || p.calls() != "a" {
		t.Errorf("calls %s, log %s", p.calls(), h.logs.String())
	}
}

func TestAWaitNeverOutlivesTheRequest(t *testing.T) {
	ctx, leave := context.WithCancel(t.Context())
	leave()
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, "/", nil)
	if err != nil {
		t.Fatal(err)
	}
	ex := &exchange{r: r}
	for range 200 { // both are ready, and select takes either
		if ended := ex.pause(ctx, 0, &failure{}); ended == nil || ended.outcome != outcomeCancelled {
			t.Fatalf("ended = %+v", ended)
		}
	}
}

func TestTheSecondWaitCanBeLonger(t *testing.T) {
	var mu sync.Mutex
	var longest time.Duration
	t.Run("requests", func(t *testing.T) {
		for range 30 {
			t.Run("", func(t *testing.T) {
				t.Parallel()
				h, p := perform(t, stage{deployments: []string{"a"}, scripts: map[string][]string{"a": {status(503), status(503)}}})
				answer(t, h.post(chatBody(false, "hi", "")), false)
				mu.Lock()
				defer mu.Unlock()
				longest = max(longest, p.gaps[1])
			})
		}
	})
	if longest < 250*time.Millisecond { // of up to 400. By chance once in a million runs
		t.Errorf("the longest second wait was %v", longest)
	}
}

func TestAWarningBelongsToItsAttempt(t *testing.T) {
	recorder := httptest.NewRecorder()
	ex := &exchange{w: recorder}
	ex.begin(&attempt{call: &provider.Call{Warning: "careful"}})
	if got := recorder.Header().Get("X-Tollgate-Warning"); got != "careful" {
		t.Errorf("warning = %q", got)
	}
	ex.begin(&attempt{call: &provider.Call{}})
	if got := recorder.Header().Get("X-Tollgate-Warning"); got != "" {
		t.Errorf("the next attempt still warns: %q", got)
	}
}
