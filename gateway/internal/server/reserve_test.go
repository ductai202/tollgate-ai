package server

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ductai202/tollgate-ai/gateway/internal/admission"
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
	id   string
	used int64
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

func (g *scriptedGate) Close(ctx context.Context, request admission.Request, used int64) error {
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
	g.closed = append(g.closed, settled{request.ID, used})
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
			if len(closed) != test.closes || (test.closes == 1 && (closed[0].used != 0 || closed[0].id != gate.admitted[0].ID)) {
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

func TestSettlesWithWhatWasReallyUsed(t *testing.T) {
	const reported = -2 // the total in the provider's answer
	for name, test := range map[string]struct {
		script string
		stream bool
		want   int64
	}{
		"answer":                {`{"text":"ok"}`, false, reported},
		"stream":                {`{"text":"ok"}`, true, reported},
		"answer without usage":  {`{"text":"ok","omit_usage":true}`, false, keepEstimate},
		"stream without usage":  {`{"text":"ok","omit_usage":true}`, true, keepEstimate},
		"cut stream":            {`{"text":"ok","disconnect_after":1}`, true, keepEstimate},
		"cut answer":            {`{"text":"ok","disconnect_after":1}`, false, keepEstimate},
		"refused":               {`{"status":400}`, false, 0},
		"refused stream":        {`{"status":429}`, true, 0},
		"overloaded":            {`{"status":503}`, false, 0},
		"overloaded, Anthropic": {`{"status":529}`, true, 0},
		"failed":                {`{"status":500}`, false, keepEstimate},
		"failed stream":         {`{"status":502}`, true, keepEstimate},
		"proxy timed out":       {`{"status":504}`, false, keepEstimate},
	} {
		t.Run(name, func(t *testing.T) {
			gate := &scriptedGate{}
			h := start(t, options{gate: gate})
			extra := ""
			if test.stream {
				extra = `"stream_options":{"include_usage":true},`
			}
			resp := h.post(chatBody(test.stream, "fake:"+test.script, extra))
			body, _ := io.ReadAll(resp.Body)
			eventually(t, "settlement", func() bool { return len(gate.settled()) == 1 })
			want := test.want
			if want == reported {
				want = totalIn(t, string(body))
			}
			got, reserved := gate.settled()[0], gate.admitted[0]
			if got.used != want || got.id != reserved.ID {
				t.Errorf("closed with %+v, want %d for %s", got, want, reserved.ID)
			}
			if least := int64(1024); reserved.Tokens <= least { // the default output limit, and some input
				t.Errorf("estimate = %d", reserved.Tokens)
			}
		})
	}
}

func totalIn(t *testing.T, body string) int64 {
	t.Helper()
	at := strings.LastIndex(body, `"usage":`)
	if at < 0 {
		t.Fatalf("no usage in %s", body)
	}
	document := body[at+len(`"usage":`):]
	document = document[:strings.Index(document, "}")+1]
	var usage struct {
		Total int64 `json:"total_tokens"`
	}
	if err := json.Unmarshal([]byte(document), &usage); err != nil || usage.Total == 0 {
		t.Fatalf("usage %s: %v", document, err)
	}
	return usage.Total
}

func TestAnUnreachableProviderCostsNoTokens(t *testing.T) {
	gate := &scriptedGate{}
	h := start(t, options{gate: gate, snapshot: func(s string) string { return s }})
	h.policies.Current().Deployments[0].BaseURL = "http://127.0.0.1:1"
	h.post(chatBody(false, "hi", ""))
	eventually(t, "settlement", func() bool { return len(gate.settled()) == 1 })
	if used := gate.settled()[0].used; used != 0 {
		t.Errorf("used = %d", used)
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
	if used := gate.settled()[0].used; used != keepEstimate || gate.attempts != 1 {
		t.Errorf("used = %d after %d attempts", used, gate.attempts)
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
	if used := gate.settled()[0].used; used <= 0 {
		t.Errorf("used = %d, the real number was lost", used)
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
	if logs := h.logs.String(); !strings.Contains(logs, "reservation not closed") || !strings.Contains(logs, gate.admitted[0].ID) {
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
	h.server.settle(h.server.settling, admission.Request{ID: "one-too-many"}, 0)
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
		gate, err := admission.Connect(address, true, nil, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = gate.Disconnect() })
		gateways = append(gateways, start(t, options{gate: gate, provider: provider, snapshot: func(s string) string {
			s = strings.ReplaceAll(s, "t_dev", tenant)
			return strings.Replace(s, `"limits": []`, `"limits": [{"scope":"tenant","id":"`+tenant+`","concurrency":3}]`, 1)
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
