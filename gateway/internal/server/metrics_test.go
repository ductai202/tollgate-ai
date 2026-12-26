package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/ductai202/tollgate-ai/gateway/internal/admission"
	"github.com/ductai202/tollgate-ai/gateway/internal/fakeprovider"
)

// point is one series: a number, or how many values a histogram has and their sum.
type point struct {
	count uint64
	sum   float64
}

// metric reads a metric. The key is its labels, sorted by name, like "alias=a,stream=true".
func (h *harness) metric(name string) map[string]point {
	h.t.Helper()
	var all metricdata.ResourceMetrics
	if err := h.reader.Collect(context.Background(), &all); err != nil {
		h.t.Fatal(err)
	}
	points := map[string]point{}
	for _, scope := range all.ScopeMetrics {
		for _, m := range scope.Metrics {
			if m.Name != name {
				continue
			}
			switch data := m.Data.(type) {
			case metricdata.Sum[int64]:
				for _, p := range data.DataPoints {
					points[labels(p.Attributes)] = point{sum: float64(p.Value)}
				}
			case metricdata.Gauge[int64]:
				for _, p := range data.DataPoints {
					points[labels(p.Attributes)] = point{sum: float64(p.Value)}
				}
			case metricdata.Gauge[float64]:
				for _, p := range data.DataPoints {
					points[labels(p.Attributes)] = point{sum: p.Value}
				}
			case metricdata.Histogram[float64]:
				for _, p := range data.DataPoints {
					points[labels(p.Attributes)] = point{p.Count, p.Sum}
				}
			default:
				h.t.Fatalf("%s is a %T", name, data)
			}
		}
	}
	return points
}

func labels(set attribute.Set) string { return set.Encoded(attribute.DefaultEncoder()) }

// expect waits until a metric has exactly these series, because a request is counted
// after its client has the answer.
func (h *harness) expect(name string, want map[string]float64) {
	h.t.Helper()
	got := map[string]float64{}
	matches := func() bool {
		clear(got)
		for key, p := range h.metric(name) {
			got[key] = p.sum
		}
		return fmt.Sprint(got) == fmt.Sprint(want)
	}
	for deadline := time.Now().Add(waitLimit); !matches(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			h.t.Fatalf("%s = %v, want %v", name, got, want)
		}
	}
}

func TestMetricsTellHowRequestsEnd(t *testing.T) {
	h := start(t, options{config: oneAttempt})
	answer(t, h.post(chatBody(false, "hi", "")), false)
	answer(t, h.post(chatBody(true, "hi", "")), true)
	_ = h.post(chatBody(false, `fake:{"status":500}`, ""))
	_, _ = io.Copy(io.Discard, h.post(chatBody(true, `fake:{"text":"abc","chunk_runes":1,"disconnect_after":2}`, "")).Body)
	wrong := h.request(t.Context(), chatBody(false, "hi", ""))
	wrong.Header.Set("Authorization", "Bearer wrong")
	_ = h.do(wrong)
	for path, method := range map[string]string{"/v1/models": http.MethodGet, "/nowhere": http.MethodPost} { // not measured
		req, _ := http.NewRequestWithContext(t.Context(), method, h.url+path, http.NoBody)
		_ = h.do(req)
	}
	h.expect("tollgate.requests", map[string]float64{
		"alias=chat-default,outcome=completed,stream=false":                                1,
		"alias=chat-default,outcome=completed,stream=true":                                 1,
		"alias=chat-default,error_code=provider_error,outcome=provider_error,stream=false": 1,
		"alias=chat-default,error_code=stream_interrupted,outcome=partial,stream=true":     1,
		"alias=none,error_code=invalid_api_key,outcome=rejected,stream=false":              1,
	})
	h.expect("tollgate.provider.calls", map[string]float64{
		"deployment=d_fake,kind=first,outcome=completed":      2,
		"deployment=d_fake,kind=first,outcome=provider_error": 1,
		"deployment=d_fake,kind=first,outcome=partial":        1,
	})
	h.expect("tollgate.requests.active", map[string]float64{"stream=false": 0, "stream=true": 0})
	for name, want := range map[string]map[string]uint64{
		"tollgate.request.duration":  {"alias=chat-default,stream=false": 2, "alias=chat-default,stream=true": 2, "alias=none,stream=false": 1},
		"tollgate.provider.duration": {"deployment=d_fake,stream=false": 2, "deployment=d_fake,stream=true": 2},
		"tollgate.first_output":      {"deployment=d_fake": 2},
		"tollgate.overhead":          {"stream=false": 1, "stream=true": 2}, // only where there was an answer
	} {
		got := map[string]uint64{}
		for key, p := range h.metric(name) {
			got[key] = p.count
		}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("%s = %v, want %v", name, got, want)
		}
	}
}

func TestActiveRequestsAreCounted(t *testing.T) {
	h := start(t, options{})
	ctx, leave := context.WithCancel(t.Context())
	defer leave()
	h.do(h.request(ctx, chatBody(true, `fake:{"text":"abc","chunk_runes":1,"hang_after":2}`, "")))
	h.expect("tollgate.requests.active", map[string]float64{"stream=true": 1})
	leave()
	h.expect("tollgate.requests.active", map[string]float64{"stream=true": 0})
}

// Whoever can send requests must not be able to fill the memory of the monitoring.
func TestAClientCannotAddSeries(t *testing.T) {
	h := start(t, options{})
	for i := range 50 {
		_ = h.post(strings.Replace(chatBody(false, "hi", ""), "chat-default", fmt.Sprintf("canary-%d", i), 1))
	}
	h.expect("tollgate.requests", map[string]float64{"alias=none,error_code=model_not_allowed,outcome=rejected,stream=false": 50})
}

func TestMetricsTellARetryFromAFallback(t *testing.T) {
	h, p := perform(t, stage{deployments: []string{"a", "b"}, scripts: map[string][]string{"a": {status(503)}, "b": {status(503)}}})
	answer(t, h.post(chatBody(false, "hi", "")), false)
	if p.calls() != "a b b" {
		t.Fatalf("calls = %s", p.calls())
	}
	h.expect("tollgate.provider.calls", map[string]float64{
		"deployment=d_a,kind=first,outcome=provider_error":    1,
		"deployment=d_b,kind=fallback,outcome=provider_error": 1,
		"deployment=d_b,kind=retry,outcome=completed":         1,
	})
}

// The overhead must not hide in the time of others, and theirs must not count as ours.
func TestOverheadIsOnlyOurOwnTime(t *testing.T) {
	const theirs, ours = 300 * time.Millisecond, 120 * time.Millisecond
	slowBody := func(h *harness, body string) *http.Request {
		reader, writer := io.Pipe()
		go func() {
			_, _ = io.WriteString(writer, body[:10])
			time.Sleep(theirs)
			_, _ = io.WriteString(writer, body[10:])
			_ = writer.Close()
		}()
		req := h.request(t.Context(), "")
		req.Body, req.ContentLength = reader, -1
		return req
	}
	for name, test := range map[string]struct {
		content  string
		slow     bool
		admitted time.Duration
	}{
		"slow provider":      {`fake:{"text":"abc","first_delay_ms":300}`, false, 0},
		"slow provider body": {`fake:{"text":"abc","chunk_runes":1,"chunk_delay_ms":100}`, false, 0},
		"slow client":        {"hi", true, 0},
		"slow Redis":         {"hi", false, ours},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, stream %v", name, stream), func(t *testing.T) {
				gate := &scriptedGate{admit: func(context.Context) (admission.Decision, error) {
					time.Sleep(test.admitted)
					return admission.Decision{}, nil
				}}
				h := start(t, options{gate: gate})
				body := chatBody(stream, test.content, "")
				req := h.request(t.Context(), body)
				if test.slow {
					req = slowBody(h, body)
				}
				answer(t, h.do(req), stream)
				took := h.metric("tollgate.overhead")[fmt.Sprintf("stream=%v", stream)]
				least, most := test.admitted.Seconds(), (test.admitted + ours - 20*time.Millisecond).Seconds()
				if took.count != 1 || took.sum < least || took.sum > most {
					t.Errorf("overhead = %+v, want %v to %v s", took, least, most)
				}
			})
		}
	}
}

func TestAPauseBeforeARetryIsNotOverhead(t *testing.T) {
	h, _ := perform(t, stage{deployments: []string{"a"}, scripts: map[string][]string{"a": {`{"status":503,"retry_after":"1"}`}}})
	answer(t, h.post(chatBody(true, "hi", "")), true)
	if took := h.metric("tollgate.overhead")["stream=true"]; took.count != 1 || took.sum > .5 {
		t.Errorf("overhead = %+v", took)
	}
}

// The time of a call that failed is not ours either, nor the silence that is filled with keep-alives.
func TestAFailedOrSilentProviderIsNotOverhead(t *testing.T) {
	const slow = `{"status":503,"first_delay_ms":300}`
	often := func(c *Config) { c.KeepAliveInterval = 40 * time.Millisecond }
	for name, test := range map[string]struct {
		slow   string // the first call of the first deployment
		stream bool
		config func(*Config)
		calls  string
	}{
		"slow refusal":            {slow: slow, calls: "a b"},
		"slow refusal, stream":    {slow: slow, stream: true, calls: "a b"},
		"nobody answers":          {slow: `{"text":"abc","first_delay_ms":60000}`, stream: true, calls: "a b"},
		"silence with keep-alive": {slow: `{"text":"abc","first_delay_ms":300}`, stream: true, config: often, calls: "a"},
	} {
		t.Run(name, func(t *testing.T) {
			h, p := perform(t, stage{uncertain: true, scripts: map[string][]string{"a": {test.slow}}, config: test.config})
			answer(t, h.post(chatBody(test.stream, "hi", "")), test.stream)
			if p.calls() != test.calls {
				t.Fatalf("calls = %s", p.calls())
			}
			if took := h.metric("tollgate.overhead")[fmt.Sprintf("stream=%v", test.stream)]; took.count != 1 || took.sum > .15 {
				t.Errorf("overhead = %+v", took)
			}
		})
	}
}

// Without an answer there is no status, so this is another way through the code.
func TestAProviderThatHangsUpIsNotOverhead(t *testing.T) {
	calls := 0
	h := start(t, options{provider: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls++; calls == 1 {
			time.Sleep(300 * time.Millisecond)
			panic(http.ErrAbortHandler)
		}
		(&fakeprovider.Provider{}).ServeHTTP(w, r)
	}), snapshot: func(document string) string {
		return strings.Replace(document, `"retry_uncertain": false`, `"retry_uncertain": true`, 1)
	}})
	answer(t, h.post(chatBody(false, "hi", "")), false)
	if took := h.metric("tollgate.overhead")["stream=false"]; calls != 2 || took.count != 1 || took.sum > .15 {
		t.Errorf("%d calls, overhead = %+v", calls, took)
	}
}

func TestTheDurationOfACallIsInSeconds(t *testing.T) {
	h := start(t, options{})
	answer(t, h.post(chatBody(false, `fake:{"text":"abc","first_delay_ms":300}`, "")), false)
	h.expect("tollgate.requests.active", map[string]float64{"stream=false": 0})
	for name, series := range map[string]string{"tollgate.provider.duration": "deployment=d_fake,stream=false", "tollgate.request.duration": "alias=chat-default,stream=false"} {
		if took := h.metric(name)[series]; took.count != 1 || took.sum < .3 || took.sum > 3 {
			t.Errorf("%s = %+v", name, took)
		}
	}
}

// A charge that reaches Redis only later is still one charge.
func TestAChargeIsCountedOnce(t *testing.T) {
	gate := &scriptedGate{close: func(_ context.Context, call int) error {
		if call < 3 {
			return admission.ErrNotAsked
		}
		return nil
	}}
	h := start(t, options{gate: gate, snapshot: priced})
	answer(t, h.post(chatBody(false, "hi", "")), false)
	eventually(t, "the settlement", func() bool { return len(gate.settled()) == 1 })
	charged := gate.settled()[0].result
	h.expect("tollgate.cost.micro_usd", map[string]float64{"alias=chat-default,basis=" + charged.Basis + ",deployment=d_fake": float64(charged.Cost)})
}

// refusals gives the counters of all reasons, with 1 for those that are named.
func refusals(happened ...string) map[string]float64 {
	counts := map[string]float64{}
	for _, reason := range []string{"revoked", "concurrency", "rate", "tokens", "budget", "not_rebuilt", "backlog", "unavailable"} {
		counts["reason="+reason] = 0
	}
	for _, reason := range happened {
		counts["reason="+reason] = 1
	}
	return counts
}

// Prometheus sees no increase in a counter that begins with its first events,
// so a short outage would not be in any graph.
func TestCountersOfRefusalsExistBeforeTheFirstOne(t *testing.T) {
	h := start(t, options{})
	h.expect("tollgate.admissions.refused", refusals())
}

func TestMetricsOfLimitsAndMoney(t *testing.T) {
	refuse := admission.Reason("")
	var problem error
	gate := &scriptedGate{admit: func(context.Context) (admission.Decision, error) { return admission.Decision{Refused: refuse}, problem }}
	h := start(t, options{gate: gate, snapshot: priced})
	answer(t, h.post(chatBody(false, "hi", "")), false)
	_, _ = io.Copy(io.Discard, h.post(chatBody(true, `fake:{"text":"abc","chunk_runes":1,"disconnect_after":2}`, "")).Body)
	h.expect("tollgate.requests.active", map[string]float64{"stream=false": 0, "stream=true": 0})
	refuse = admission.Budget
	_ = h.post(chatBody(false, "hi", ""))
	refuse, problem = "", admission.ErrNotAsked
	_ = h.post(chatBody(false, "hi", ""))
	h.expect("tollgate.admissions.refused", refusals("budget", "unavailable"))

	tokens, cost, estimated := map[string]float64{}, map[string]float64{}, 0.0
	for i, s := range gate.settled() {
		basis := ",basis=" + s.result.Basis
		tokens["alias=chat-default"+basis+",deployment=d_fake,direction=input"] += float64(s.result.InputTokens)
		tokens["alias=chat-default"+basis+",deployment=d_fake,direction=output"] += float64(s.result.OutputTokens)
		cost["alias=chat-default"+basis+",deployment=d_fake"] += float64(s.result.Cost)
		if i == 0 {
			estimated = float64(s.result.Cost) / float64(gate.admitted[0].Cost)
		}
	}
	if len(cost) != 2 {
		t.Fatalf("cost = %v", cost)
	}
	h.expect("tollgate.tokens", tokens)
	h.expect("tollgate.cost.micro_usd", cost)
	if ratio := h.metric("tollgate.cost.ratio")["deployment=d_fake"]; ratio.count != 1 || ratio.sum != estimated {
		t.Errorf("ratio = %+v, want one of %v", ratio, estimated)
	}
	redis := h.metric("tollgate.redis.duration")
	if redis["operation=admit,result=ok"].count != 3 || redis["operation=admit,result=error"].count != 1 || redis["operation=close,result=ok"].count != 2 {
		t.Errorf("questions = %v", redis)
	}
}

func TestMetricsShowWhatWaits(t *testing.T) {
	broken := make(chan struct{})
	gate := &scriptedGate{close: func(context.Context, int) error {
		select {
		case <-broken:
			return nil
		default:
			return admission.ErrNotAsked
		}
	}}
	h := start(t, options{gate: gate})
	answer(t, h.post(chatBody(false, "hi", "")), false)
	h.expect("tollgate.settlements.waiting", map[string]float64{"": 1})
	close(broken)
	h.expect("tollgate.settlements.waiting", map[string]float64{"": 0})
}

// The reservation may exist although the answer was lost, so it waits too.
func TestAnAdmissionWithoutAnAnswerWaits(t *testing.T) {
	gate := &scriptedGate{
		admit: func(context.Context) (admission.Decision, error) {
			return admission.Decision{}, errors.New("answer lost")
		},
		close: func(context.Context, int) error { return admission.ErrNotAsked },
	}
	h := start(t, options{gate: gate})
	_ = h.post(chatBody(false, "hi", ""))
	h.expect("tollgate.settlements.waiting", map[string]float64{"": 1})
}

// Reading the metrics must not change what happens to requests.
func TestLookingAtACircuitDoesNotChangeIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := quietCircuits()
		opened(c)
		time.Sleep(c.wait("d") + memory - time.Second)
		probe, _ := c.enter("d", false)
		time.Sleep(2 * time.Second)
		if state := c.states()["d"]; state != circuitClosed {
			t.Errorf("state = %d, want closed, because the outage is old", state)
		}
		probe.bad(false)
		if c.wait("d") == 0 {
			t.Error("the failure of the probe was ignored")
		}
	})
}

func TestMetricsShowCircuitsAndPolicyAge(t *testing.T) {
	h := start(t, options{})
	c := h.server.circuits
	call(c, true)
	h.expect("tollgate.circuit.state", map[string]float64{"deployment=d": 0})
	opened(c)
	h.expect("tollgate.circuit.state", map[string]float64{"deployment=d": 2})
	c.mu.Lock()
	c.all["d"].until = time.Now()
	c.mu.Unlock()
	h.expect("tollgate.circuit.state", map[string]float64{"deployment=d": 1})

	h.policies.Confirm(h.policies.Current(), time.Now().Add(-10*time.Minute))
	if age := h.metric("tollgate.policy.age")[""].sum; age < 600 || age > 610 {
		t.Errorf("age = %v", age)
	}
}

// The ledger continues the trace of a request, but only of one that is kept.
func TestTheReservationCarriesTheTrace(t *testing.T) {
	gate := &scriptedGate{}
	h := start(t, options{gate: gate})
	req := h.request(t.Context(), chatBody(false, "hi", ""))
	const theirs = "0af7651916cd43dd8448eb211c80319c"
	req.Header.Set("Traceparent", "00-"+theirs+"-b7ad6b7169203331-01")
	answer(t, h.do(req), false)
	parent := gate.admitted[0].Attempt.TraceParent
	if !regexp.MustCompile(`^00-`+theirs+`-[0-9a-f]{16}-01$`).MatchString(parent) || strings.Contains(parent, "b7ad6b7169203331") {
		t.Errorf("trace_parent = %q", parent)
	}
	// A newer version of the standard has more flags. The usage event allows only the one for "kept".
	req = h.request(t.Context(), chatBody(false, "hi", ""))
	req.Header.Set("Traceparent", "00-"+theirs+"-b7ad6b7169203331-03")
	req.Header.Set("Tracestate", "canary=text")
	answer(t, h.do(req), false)
	if parent := gate.admitted[1].Attempt.TraceParent; !strings.HasSuffix(parent, "-01") {
		t.Errorf("trace_parent = %q", parent)
	}
	for _, span := range h.spans.GetSpans() {
		if state := span.SpanContext.TraceState().String(); state != "" {
			t.Errorf("%s has text of the client: %s", span.Name, state)
		}
	}
	req = h.request(t.Context(), chatBody(false, "hi", ""))
	req.Header.Set("Traceparent", "00-"+theirs+"-b7ad6b7169203331-00")
	answer(t, h.do(req), false)
	if parent := gate.admitted[2].Attempt.TraceParent; parent != "" {
		t.Errorf("trace_parent = %q for a trace that is not kept", parent)
	}
}

func TestATraceShowsEachStep(t *testing.T) {
	h := start(t, options{gate: &scriptedGate{}})
	answer(t, h.post(chatBody(true, "hi", "")), true)
	var names []string
	eventually(t, "the whole trace", func() bool {
		names = nil
		spans := h.spans.GetSpans()
		for _, s := range spans {
			names = append(names, s.Name)
			if s.SpanContext.TraceID() != spans[0].SpanContext.TraceID() {
				t.Errorf("%s is in another trace", s.Name)
			}
		}
		return len(names) == 5
	})
	if got := strings.Join(names, " "); got != "routing admission provider.call settlement chat.completions" {
		t.Errorf("spans = %s", got)
	}
}

func TestAClientThatLeavesSaysNothingAboutRedis(t *testing.T) {
	asked := make(chan struct{})
	gate := &scriptedGate{admit: func(ctx context.Context) (admission.Decision, error) {
		close(asked)
		<-ctx.Done()
		return admission.Decision{}, ctx.Err()
	}}
	h := start(t, options{gate: gate, config: func(c *Config) { c.AdmissionTimeout = waitLimit }})
	ctx, leave := context.WithCancel(t.Context())
	go func() {
		<-asked
		leave()
	}()
	if resp, err := h.client.Do(h.request(ctx, chatBody(false, "hi", ""))); err == nil {
		_ = resp.Body.Close()
		t.Fatal("got an answer")
	}
	h.expect("tollgate.requests", map[string]float64{"alias=chat-default,outcome=client_cancelled,stream=false": 1})
	h.expect("tollgate.admissions.refused", refusals())
	if redis := h.metric("tollgate.redis.duration"); redis["operation=admit,result=error"].count != 0 {
		t.Errorf("questions %v", redis)
	}
}
