package server

import (
	"context"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ductai202/tollgate-ai/gateway/internal/admission"
	"github.com/ductai202/tollgate-ai/gateway/internal/api"
	"github.com/ductai202/tollgate-ai/gateway/internal/policy"
	"github.com/ductai202/tollgate-ai/gateway/internal/redistest"
)

// scriptedGate answers as told and remembers what it was asked.
type scriptedGate struct {
	admit func(context.Context) (admission.Decision, error)
	close func(context.Context, int) error // gets the number of the call, from 1

	mu       sync.Mutex
	admitted []admission.Request
	attempts int
	closed   []settled
}

type settled struct {
	name   string
	result *admission.Result
}

func (g *scriptedGate) Admit(ctx context.Context, request admission.Request) (admission.Decision, error) {
	g.mu.Lock()
	g.admitted = append(g.admitted, request)
	g.mu.Unlock()
	if g.admit == nil {
		return admission.Decision{}, nil
	}
	return g.admit(ctx)
}

func (g *scriptedGate) Close(ctx context.Context, request admission.Request, result *admission.Result) error {
	g.mu.Lock()
	g.attempts++
	attempt := g.attempts
	g.mu.Unlock()
	if g.close != nil {
		if err := g.close(ctx, attempt); err != nil {
			return err
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.closed = append(g.closed, settled{request.Attempt.Name(), result})
	return nil
}

func (g *scriptedGate) settled() []settled {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]settled(nil), g.closed...)
}

func TestARefusedAdmissionNeverReachesTheProvider(t *testing.T) {
	outage := errors.New("canary-redis-detail")
	for name, test := range map[string]struct {
		decision   admission.Decision
		err        error
		status     int
		code       string
		retryAfter string
		noRetry    string
		closes     int
	}{
		"revoked":           {admission.Decision{Refused: admission.Revoked}, nil, 401, "invalid_api_key", "", "", 0},
		"concurrency":       {admission.Decision{Refused: admission.Concurrency, RetryAfter: time.Second}, nil, 429, "concurrency_limited", "1", "", 0},
		"rate":              {admission.Decision{Refused: admission.Rate, RetryAfter: 1001 * time.Millisecond}, nil, 429, "rate_limited", "2", "", 0},
		"tokens":            {admission.Decision{Refused: admission.Tokens, RetryAfter: time.Millisecond}, nil, 429, "token_rate_limited", "1", "", 0},
		"larger than limit": {admission.Decision{Refused: admission.Tokens}, nil, 429, "token_rate_limited", "", "false", 0},
		"budget":            {admission.Decision{Refused: admission.Budget}, nil, 429, "budget_exceeded", "", "false", 0},
		"unknown reason":    {admission.Decision{Refused: "new"}, nil, 503, "admission_unavailable", "1", "", 0},
		"no connection":     {admission.Decision{}, admission.ErrNotAsked, 503, "admission_unavailable", "1", "", 0},
		"no answer":         {admission.Decision{}, outage, 503, "admission_unavailable", "1", "", 1},
	} {
		t.Run(name, func(t *testing.T) {
			gate := &scriptedGate{admit: func(context.Context) (admission.Decision, error) { return test.decision, test.err }}
			h := start(t, options{gate: gate})
			resp := h.post(chatBody(true, "hi", ""))
			header := resp.Header
			if resp.StatusCode != test.status || header.Get("Retry-After") != test.retryAfter || header.Get("X-Should-Retry") != test.noRetry {
				t.Errorf("status = %d, headers = %v", resp.StatusCode, header)
			}
			if e := readError(t, resp.Body); e.Code != test.code || strings.Contains(e.Message, "canary") {
				t.Errorf("error = %+v", e)
			}
			if n := h.provider.Stats().Started; n != 0 {
				t.Errorf("the provider got %d requests", n)
			}
			h.server.unsettled.Wait()
			closed := gate.settled()
			if len(closed) != test.closes || (test.closes == 1 && (closed[0].result != nil || closed[0].name != gate.admitted[0].Attempt.Name())) {
				t.Errorf("closed = %v", closed)
			}
		})
	}
}

func TestARevokedKeyLooksLikeAnUnknownOne(t *testing.T) {
	gate := &scriptedGate{admit: func(context.Context) (admission.Decision, error) {
		return admission.Decision{Refused: admission.Revoked}, nil
	}}
	h := start(t, options{gate: gate})
	revoked := readError(t, h.post(chatBody(false, "hi", "")).Body)
	req := h.request(t.Context(), chatBody(false, "hi", ""))
	req.Header.Set("Authorization", "Bearer "+strings.Replace(devToken, "dede", "0000", 1))
	unknown := readError(t, h.do(req).Body)
	revoked.RequestID, unknown.RequestID = "", ""
	if revoked != unknown {
		t.Errorf("revoked = %+v, unknown = %+v", revoked, unknown)
	}
}

func TestASilentRedisIsNotWaitedForLong(t *testing.T) {
	gate := &scriptedGate{admit: func(ctx context.Context) (admission.Decision, error) {
		<-ctx.Done()
		return admission.Decision{}, ctx.Err()
	}}
	h := start(t, options{gate: gate, config: func(c *Config) { c.AdmissionTimeout = 50 * time.Millisecond }})
	started := time.Now()
	resp := h.post(chatBody(false, "hi", ""))
	if resp.StatusCode != http.StatusServiceUnavailable || time.Since(started) > 2*time.Second {
		t.Errorf("status = %d after %s", resp.StatusCode, time.Since(started))
	}
}

func TestRefusedRequestsAskNothing(t *testing.T) {
	gate := &scriptedGate{}
	h := start(t, options{gate: gate})
	h.post(`{"model":"other","messages":[{"role":"user","content":"hi"}]}`)
	h.post("{}")
	if len(gate.admitted) != 0 {
		t.Errorf("admitted = %v", gate.admitted)
	}
}

func priced(snapshot string) string {
	return strings.Replace(snapshot, `"price": { "version": 1, "input_micro_usd_per_mtok": 0, "output_micro_usd_per_mtok": 0 }`,
		`"price": { "version": 4, "input_micro_usd_per_mtok": 3000000, "output_micro_usd_per_mtok": 15000000 }`, 1)
}

func TestTokenCountsStayInTheContract(t *testing.T) {
	estimate := admission.Attempt{InputTokens: 1, OutputTokens: 2}
	at := &attempt{reserved: &admission.Request{Attempt: estimate}, outcome: outcomeCompleted, deployment: &policy.Deployment{}}
	for reported, want := range map[int64][2]int64{math.MaxInt64: {admission.MostTokens, admission.MostTokens}, -5: {1, 2}, 7: {7, 7}} {
		at.usage = &api.Usage{PromptTokens: &reported, CompletionTokens: &reported}
		if got := at.result(); got.InputTokens != want[0] || got.OutputTokens != want[1] {
			t.Errorf("%d = %+v", reported, got)
		}
	}
}

func TestAClientCannotReserveMoreThanTheModelCanProduce(t *testing.T) {
	gate := &scriptedGate{}
	h := start(t, options{gate: gate, snapshot: priced})
	for _, field := range []string{"max_completion_tokens", "max_tokens"} {
		resp := h.post(chatBody(true, "hi", `"`+field+`":128001,`))
		if got := readError(t, resp.Body); resp.StatusCode != http.StatusBadRequest || got.Param == nil || *got.Param != field || !strings.Contains(got.Message, "128000") {
			t.Errorf("%s: %d %+v", field, resp.StatusCode, got)
		}
	}
	if len(gate.admitted) != 0 || h.provider.Stats().Started != 0 {
		t.Error("a request went on")
	}
	if resp := h.post(chatBody(false, "hi", `"max_tokens":128000,`)); resp.StatusCode != http.StatusOK {
		t.Errorf("at the limit = %d", resp.StatusCode)
	}
}

// Go picks at random if the end of the request and the news about it are ready
// at the same time, so one run would prove nothing.
func TestARequestThatWasNeverSentCostsNothing(t *testing.T) {
	var config net.ListenConfig
	silent, err := config.Listen(t.Context(), "tcp", "127.0.0.1:0") // takes connections, but never answers the TLS handshake
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = silent.Close() }()
	gate := &scriptedGate{}
	h := start(t, options{gate: gate, snapshot: priced})
	h.policies.Current().Deployments[0].BaseURL = "https://" + silent.Addr().String()
	const runs = 40
	ctx, leave := context.WithCancel(t.Context())
	defer leave()
	var clients sync.WaitGroup
	for i := range runs {
		clients.Go(func() {
			if resp, err := h.client.Do(h.request(ctx, chatBody(i%4 != 0, "hi", ""))); err == nil {
				_ = resp.Body.Close()
			}
		})
	}
	eventually(t, "all reservations", func() bool {
		gate.mu.Lock()
		defer gate.mu.Unlock()
		return len(gate.admitted) == runs
	})
	time.Sleep(100 * time.Millisecond) // some are now connecting, and others wait for the handshake
	leave()
	clients.Wait()
	eventually(t, "settlements", func() bool { return len(gate.settled()) == runs })
	for _, s := range gate.settled() {
		if s.result != nil {
			t.Errorf("charged %+v", s.result)
		}
	}
}

// Covers INV-08: only complete numbers from the end of an answer are believed.
func TestIncompleteUsageIsNotBelieved(t *testing.T) {
	answer := func(usage string) string {
		return `{"id":"x","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":` + usage + `}`
	}
	chunk := func(finish, usage string) string {
		return `data: {"id":"x","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":` + finish + `}],"usage":` + usage + "}\n\n"
	}
	const counts = `{"prompt_tokens":10,"completion_tokens":4,"total_tokens":14}`
	const early = `{"prompt_tokens":10,"completion_tokens":1,"total_tokens":11}`
	for name, test := range map[string]struct {
		body   string
		status int
		kind   string
		output int64 // 0 for the estimate
		free   bool
	}{
		"empty":                       {body: answer(`{}`), kind: admission.Settlement},
		"without output":              {body: answer(`{"prompt_tokens":10}`), kind: admission.Settlement},
		"complete":                    {body: answer(counts), kind: admission.Settlement, output: 4},
		"stream cut while it counts":  {body: chunk("null", early), kind: admission.UncertainHold},
		"stream that counts":          {body: chunk("null", early) + chunk(`"stop"`, counts) + "data: [DONE]\n\n", kind: admission.Settlement, output: 4},
		"stream cut after the counts": {body: chunk("null", early) + chunk(`"stop"`, counts), kind: admission.Settlement, output: 4},
		"timed out":                   {status: http.StatusRequestTimeout, kind: admission.UncertainHold},
		"created":                     {status: http.StatusCreated, body: answer(counts), kind: admission.UncertainHold},
		"refused":                     {status: http.StatusNotFound, free: true},
	} {
		t.Run(name, func(t *testing.T) {
			gate := &scriptedGate{}
			stream := strings.HasPrefix(test.body, "data:")
			h := start(t, options{gate: gate, snapshot: priced, provider: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if stream {
					w.Header().Set("Content-Type", "text/event-stream")
				}
				w.WriteHeader(max(test.status, http.StatusOK))
				_, _ = io.WriteString(w, test.body)
			})})
			_, _ = io.ReadAll(h.post(chatBody(stream, "hi", "")).Body)
			eventually(t, "settlement", func() bool { return len(gate.settled()) == 1 })
			got := gate.settled()[0].result
			if (got == nil) != test.free {
				t.Fatalf("result = %+v", got)
			}
			if test.free {
				return
			}
			want, basis := test.output, admission.ProviderReported
			if want == 0 {
				want, basis = 1024, admission.Estimated
			}
			if got.Kind != test.kind || got.Basis != basis || got.OutputTokens != want {
				t.Errorf("result = %+v", got)
			}
		})
	}
}

// Covers INV-08.
func TestChargesWhatWasReallyUsed(t *testing.T) {
	const (
		reported = "reported" // the numbers in the provider's answer
		held     = "held"     // the estimate, in full
		partial  = "partial"  // the same, and the ledger says that the client got a part of the answer
		kept     = "kept"     // the estimate too, but the answer is complete
		released = "released"
	)
	for name, test := range map[string]struct {
		script string
		stream bool
		want   string
	}{
		"answer":                {`{"text":"ok"}`, false, reported},
		"stream":                {`{"text":"ok"}`, true, reported},
		"answer without usage":  {`{"text":"ok","omit_usage":true}`, false, kept},
		"stream without usage":  {`{"text":"ok","omit_usage":true}`, true, kept},
		"cut stream":            {`{"text":"ok","disconnect_after":1}`, true, held},
		"cut after output":      {`{"text":"ok","disconnect_after":2}`, true, partial},
		"cut answer":            {`{"text":"ok","disconnect_after":1}`, false, held},
		"refused":               {`{"status":400}`, false, released},
		"refused stream":        {`{"status":429}`, true, released},
		"overloaded":            {`{"status":503}`, false, released},
		"overloaded, Anthropic": {`{"status":529}`, true, released},
		"failed":                {`{"status":500}`, false, held},
		"failed stream":         {`{"status":502}`, true, held},
		"proxy timed out":       {`{"status":504}`, false, held},
	} {
		t.Run(name, func(t *testing.T) {
			gate := &scriptedGate{}
			h := start(t, options{gate: gate, snapshot: priced, config: oneAttempt})
			resp := h.post(chatBody(test.stream, "fake:"+test.script, ""))
			_, _ = io.ReadAll(resp.Body)
			eventually(t, "settlement", func() bool { return len(gate.settled()) == 1 })
			reserved, got := gate.admitted[0], gate.settled()[0]
			attempt := reserved.Attempt
			if attempt.InputTokens < 20 || attempt.OutputTokens != 1024 || reserved.Cost != 3*attempt.InputTokens+15*attempt.OutputTokens {
				t.Errorf("reserved = %+v", reserved)
			}
			if attempt.RequestID != resp.Header.Get("X-Request-Id") || attempt.TenantID != "t_dev" || attempt.ProjectID != "p_dev" || attempt.KeyID != "k_dev" ||
				attempt.Alias != "chat-default" || attempt.DeploymentID != "d_fake" || attempt.PriceVersion != 4 || attempt.PolicyVersion != 1 {
				t.Errorf("attempt = %+v", attempt)
			}
			if got.name != attempt.Name() {
				t.Errorf("closed %s, want %s", got.name, attempt.Name())
			}
			if (got.result == nil) != (test.want == released) {
				t.Fatalf("result = %+v, want %s", got.result, test.want)
			}
			if got.result == nil {
				return
			}
			result := *got.result
			if result.Outcome == "" || (result.Outcome == outcomePartial) != (test.want == partial) {
				t.Errorf("outcome = %q, want %s", result.Outcome, test.want)
			}
			result.Outcome = ""
			want := admission.Result{Kind: admission.UncertainHold, Basis: admission.Estimated, InputTokens: attempt.InputTokens, OutputTokens: attempt.OutputTokens, Cost: reserved.Cost}
			switch test.want {
			case kept:
				want.Kind = admission.Settlement
			case reported:
				if result.OutputTokens <= 0 || result.InputTokens <= 0 || result.OutputTokens == attempt.OutputTokens {
					t.Errorf("tokens = %+v", result)
				}
				want = admission.Result{
					Kind: admission.Settlement, Basis: admission.ProviderReported, InputTokens: result.InputTokens, OutputTokens: result.OutputTokens,
					Cost: 3*result.InputTokens + 15*result.OutputTokens,
				}
			}
			if result != want {
				t.Errorf("result = %+v, want %+v", result, want)
			}
		})
	}
}

func TestAnUnreachableProviderCostsNoTokens(t *testing.T) {
	gate := &scriptedGate{}
	h := start(t, options{gate: gate, config: oneAttempt})
	h.policies.Current().Deployments[0].BaseURL = "http://127.0.0.1:1"
	h.post(chatBody(false, "hi", ""))
	eventually(t, "settlement", func() bool { return len(gate.settled()) == 1 })
	if result := gate.settled()[0].result; result != nil {
		t.Errorf("result = %+v", result)
	}
}

func TestAClientThatLeavesIsStillSettled(t *testing.T) {
	gate := &scriptedGate{close: func(ctx context.Context, _ int) error { return ctx.Err() }}
	h := start(t, options{gate: gate})
	ctx, leave := context.WithCancel(t.Context())
	resp := h.do(h.request(ctx, chatBody(true, `fake:{"text":"abcdef","chunk_runes":1,"hang_after":2}`, "")))
	_, _ = resp.Body.Read(make([]byte, 1))
	leave()
	eventually(t, "settlement", func() bool { return len(gate.settled()) == 1 })
	if result := gate.settled()[0].result; result == nil || result.Kind != admission.UncertainHold || result.Outcome != outcomeCancelled || gate.attempts != 1 {
		t.Errorf("result = %+v after %d attempts", result, gate.attempts)
	}
}

// The answer is complete before the reservation is closed.
func TestTheClientDoesNotWaitForSettlement(t *testing.T) {
	release := make(chan struct{})
	gate := &scriptedGate{close: func(context.Context, int) error { <-release; return nil }}
	h := start(t, options{gate: gate})
	defer close(release)
	for _, content := range []string{"hi", `fake:{"status":400}`} {
		h.client.Transport = &http.Transport{} // the next request on one connection does wait
		t.Cleanup(h.client.CloseIdleConnections)
		read := make(chan error, 1)
		resp := h.post(chatBody(false, content, ""))
		go func() { _, err := io.ReadAll(resp.Body); read <- err }()
		select {
		case err := <-read:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(waitLimit):
			t.Fatal("the client still waits")
		}
	}
}

func TestSettlementIsTriedAgain(t *testing.T) {
	gate := &scriptedGate{close: func(_ context.Context, attempt int) error {
		if attempt < 3 {
			return errors.New("down")
		}
		return nil
	}}
	h := start(t, options{gate: gate})
	h.post(chatBody(false, "hi", ""))
	eventually(t, "settlement", func() bool { return len(gate.settled()) == 1 })
	if result := gate.settled()[0].result; result == nil || result.Basis != admission.ProviderReported {
		t.Errorf("result = %+v, the real numbers were lost", result)
	}
}

func TestShutdownMakesOneLastAttemptAndSaysWhatIsLeft(t *testing.T) {
	gate := &scriptedGate{close: func(_ context.Context, attempt int) error {
		if attempt > 1 {
			time.Sleep(200 * time.Millisecond) // long enough to be cut off by an exit that does not wait
		}
		return errors.New("down")
	}}
	h := start(t, options{gate: gate})
	h.post(chatBody(false, "hi", ""))
	eventually(t, "a first attempt", func() bool { gate.mu.Lock(); defer gate.mu.Unlock(); return gate.attempts > 0 })
	started := time.Now()
	h.server.Shutdown()
	if waited := time.Since(started); waited > 3*time.Second {
		t.Errorf("shutdown took %s", waited)
	}
	if logs := h.logs.String(); !strings.Contains(logs, "reservation not closed") || !strings.Contains(logs, gate.admitted[0].Attempt.Name()) {
		t.Errorf("logs = %s", logs)
	}
}

// In an outage, most admissions fail without an answer. The requests that already
// run need the places more, because they surely hold a reservation.
func TestFailedAdmissionsDoNotCrowdOutSettlements(t *testing.T) {
	noAnswer := errors.New("no answer")
	gate := &scriptedGate{
		admit: func(context.Context) (admission.Decision, error) { return admission.Decision{}, noAnswer },
		close: func(context.Context, int) error { return noAnswer },
	}
	h := start(t, options{gate: gate})
	for range cap(h.server.doubtful) + 5 {
		resp := h.post(chatBody(false, "hi", ""))
		_, _ = io.ReadAll(resp.Body)
	}
	if len(h.server.doubtful) != cap(h.server.doubtful) || len(h.server.settling) != 0 {
		t.Errorf("%d doubtful, %d settling", len(h.server.doubtful), len(h.server.settling))
	}
}

func TestAnOutageDoesNotCollectSettlementsWithoutLimit(t *testing.T) {
	h := start(t, options{gate: &scriptedGate{}})
	for range mostUnsettled {
		h.server.settling <- struct{}{}
	}
	h.server.settle(h.server.settling, admission.Request{Attempt: admission.Attempt{RequestID: "one-too-many"}}, nil)
	h.server.unsettled.Wait()
	if !strings.Contains(h.logs.String(), "one-too-many") {
		t.Error("the lost settlement is not in the log")
	}
}

// Covers INV-04 through whole gateways: four servers, one Redis, real requests.
func TestGatewaysShareOneConcurrencyLimit(t *testing.T) {
	address := redistest.Address(t)
	tenant := redistest.ID("t")
	var gateways []*harness
	var running, most atomic.Int64
	provider := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		now := running.Add(1)
		defer running.Add(-1)
		for seen := most.Load(); now > seen; seen = most.Load() {
			most.CompareAndSwap(seen, now)
		}
		time.Sleep(20 * time.Millisecond)
		w.WriteHeader(http.StatusBadRequest)
	})
	for range 4 {
		gate, err := admission.Connect(address, admission.Options{Insecure: true, Lease: time.Minute})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = gate.Disconnect() })
		gateways = append(gateways, start(t, options{gate: gate, provider: provider, snapshot: func(s string) string {
			s = strings.ReplaceAll(s, "t_dev", tenant)
			return strings.Replace(s, `"limits": []`, `"limits": [{"scope":"tenant","id":"`+tenant+`","concurrency":3,"monthly_budget_micro_usd":1000}]`, 1)
		}}))
	}
	var clients sync.WaitGroup
	var limited, passed atomic.Int64
	for i := range 80 {
		h := gateways[i%len(gateways)]
		clients.Go(func() {
			resp, err := h.client.Do(h.request(t.Context(), chatBody(false, "hi", "")))
			if err != nil {
				t.Error(err)
				return
			}
			defer func() { _ = resp.Body.Close() }()
			switch resp.StatusCode {
			case http.StatusTooManyRequests:
				limited.Add(1)
			case http.StatusServiceUnavailable: // too many new connections for this machine
			default:
				passed.Add(1)
			}
		})
	}
	clients.Wait()
	if most.Load() > 3 || passed.Load() < 3 || limited.Load() == 0 {
		t.Errorf("%d ran at once, %d passed, %d were limited", most.Load(), passed.Load(), limited.Load())
	}
	h := gateways[0]
	for i := range 6 { // one after another on one connection must always find the lease returned
		resp := h.post(chatBody(false, "hi", ""))
		_, _ = io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusBadGateway && resp.StatusCode != http.StatusBadRequest {
			t.Errorf("request %d: status = %d", i, resp.StatusCode)
		}
	}
}
