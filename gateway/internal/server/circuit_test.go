package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ductai202/tollgate-ai/gateway/internal/admission"
)

// The tests of the state itself run on a fake clock: inside synctest.Test, a sleep
// takes no real time.
func quietCircuits() *circuits { return newCircuits(slog.New(slog.DiscardHandler)) }

// call makes one first call, and reports whether it was let through.
func call(c *circuits, works bool) bool {
	p, _ := c.enter("d", false)
	if p == nil {
		return false
	}
	p.sent()
	if works {
		p.good()
	} else {
		p.bad(false)
	}
	return true
}

func TestACircuitOpensOnlyWhenHalfOfEnoughCallsFailed(t *testing.T) {
	for name, test := range map[string]struct {
		good, bad int
		open      bool
	}{
		"few calls":      {0, 9, false},
		"ten failures":   {0, 10, true},
		"half":           {5, 5, true},
		"less than half": {11, 10, false},
	} {
		c := quietCircuits()
		for range test.good {
			call(c, true)
		}
		for range test.bad {
			call(c, false)
		}
		if open := c.wait("d") > 0; open != test.open {
			t.Errorf("%s: open = %v", name, open)
		}
	}
}

func TestOldFailuresAreForgotten(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := quietCircuits()
		for range 9 {
			call(c, false)
		}
		time.Sleep(31 * time.Second)
		call(c, false)
		if c.wait("d") > 0 {
			t.Error("failures of more than 30 seconds ago opened the circuit")
		}
	})
}

func TestAnUselessAccountOpensTheCircuitAtOnce(t *testing.T) {
	c := quietCircuits()
	p, _ := c.enter("d", false)
	p.bad(true)
	if c.wait("d") == 0 {
		t.Error("the circuit is closed")
	}
	if c.wait("other") != 0 {
		t.Error("another deployment is affected")
	}
}

func opened(c *circuits) {
	for range 10 {
		call(c, false)
	}
}

func TestAnOpenCircuitWaitsLongerEachTime(t *testing.T) {
	seen := map[time.Duration]bool{}
	for range 50 {
		synctest.Test(t, func(t *testing.T) {
			c := quietCircuits()
			opened(c)
			for _, base := range []time.Duration{15, 30, 60, 120, 120} {
				base *= time.Second
				wait := c.wait("d")
				if wait < base*8/10 || wait > base*12/10 {
					t.Fatalf("waits %v, want about %v", wait, base)
				}
				seen[wait] = true
				time.Sleep(wait - time.Millisecond)
				if call(c, true) {
					t.Fatal("called too early")
				}
				time.Sleep(time.Millisecond)
				if !call(c, false) { // the probe fails, so it opens again
					t.Fatal("no probe after the wait")
				}
			}
		})
	}
	if len(seen) < 100 {
		t.Errorf("only %d different waits, so gateways would return together", len(seen))
	}
}

func TestOneProbeAtATimeUntilThreeSucceed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := quietCircuits()
		opened(c)
		time.Sleep(c.wait("d"))
		for i := range 3 {
			probe, _ := c.enter("d", false)
			if probe == nil {
				t.Fatalf("no probe %d", i+1)
			}
			if second, wait := c.enter("d", false); second != nil || wait <= 0 {
				t.Fatalf("two calls at once during probe %d", i+1)
			}
			probe.good()
		}
		a, _ := c.enter("d", false)
		b, _ := c.enter("d", false)
		if a == nil || b == nil {
			t.Fatal("still not closed")
		}
		// It starts again from nothing: the old failures do not count, nor does the old wait.
		a.bad(false)
		if c.wait("d") != 0 {
			t.Error("one failure opened it again")
		}
		opened(c)
		if wait := c.wait("d"); wait > 18*time.Second {
			t.Errorf("waits %v after a full recovery", wait)
		}
	})
}

func TestAProbeThatSaysNothingMakesRoom(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := quietCircuits()
		opened(c)
		time.Sleep(c.wait("d"))
		left, _ := c.enter("d", false)
		left.leave() // the client went away
		hangs, _ := c.enter("d", false)
		if hangs == nil {
			t.Fatal("a probe that left still holds the place")
		}
		time.Sleep(probePatience)
		next, _ := c.enter("d", false)
		if next == nil {
			t.Fatal("a probe that hangs keeps everybody out")
		}
		hangs.leave()
		if third, _ := c.enter("d", false); third != nil {
			t.Error("the slow probe gave away the place of the next one")
		}
	})
}

// A call from before the outage can end long after it.
func TestResultsOfOldCallsDoNotMoveTheCircuit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := quietCircuits()
		var old []*permit
		for range 5 {
			p, _ := c.enter("d", false)
			old = append(old, p)
		}
		opened(c)
		wait := c.wait("d")
		old[0].bad(true)
		if got := c.wait("d"); got != wait {
			t.Errorf("an old failure changed the wait from %v to %v", wait, got)
		}
		time.Sleep(wait)
		for _, p := range old[1:] {
			p.good()
		}
		probe, _ := c.enter("d", false)
		if second, _ := c.enter("d", false); probe == nil || second != nil {
			t.Error("old successes closed the circuit")
		}
	})
}

// A stream counts as a success at its first output, but it can still break.
func TestABrokenStreamCountsAsAFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := quietCircuits()
		for range 10 {
			p, _ := c.enter("d", false)
			p.good()
			p.bad(false)
		}
		if c.wait("d") == 0 {
			t.Fatal("ten broken streams did not open the circuit")
		}
		time.Sleep(c.wait("d"))
		probe, _ := c.enter("d", false)
		probe.good()
		probe.bad(false)
		if c.wait("d") < 20*time.Second {
			t.Error("a probe that broke did not open it again")
		}
	})
}

func TestTheRetryBudgetIsATenthOfTheRequests(t *testing.T) {
	for requests, want := range map[int]int{0: 10, 50: 10, 100: 10, 300: 30} {
		synctest.Test(t, func(t *testing.T) {
			c := quietCircuits()
			for range requests {
				call(c, true)
			}
			allowed := func() (n int) {
				for {
					p, wait := c.enter("d", true)
					if p == nil {
						if wait != 0 {
							t.Error("the budget looks like an open circuit")
						}
						return n
					}
					p.good()
					n++
				}
			}
			if got := allowed(); got != want {
				t.Errorf("%d requests allow %d retries, want %d", requests, got, want)
			}
			if !call(c, true) {
				t.Error("a first attempt needs no budget")
			}
			time.Sleep(61 * time.Second)
			if got := allowed(); got != 10 {
				t.Errorf("a minute later: %d", got)
			}
		})
	}
}

func TestCircuitsUnderManyRequestsAtOnce(t *testing.T) {
	c := quietCircuits()
	c.of("d").until = time.Now() // so that calls are probes from the start
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			for range 500 {
				p, _ := c.enter("d", rand.IntN(2) == 0)
				c.wait("d")
				if p == nil {
					continue
				}
				p.sent()
				if rand.IntN(3) > 0 {
					p.good()
				}
				if rand.IntN(3) == 0 {
					p.bad(false)
				}
				p.leave()
			}
		})
	}
	wg.Wait()
	if c.all["d"].probe != nil {
		t.Error("a probe never made room")
	}
}

// A burst gives quick refusals and slow answers at the same moment.
func TestCallsOnTheirWayCountToo(t *testing.T) {
	c := quietCircuits()
	var slow []*permit
	for range 90 {
		p, _ := c.enter("d", false)
		slow = append(slow, p)
	}
	opened(c)
	if c.wait("d") > 0 {
		t.Fatal("10 failures of 100 calls opened the circuit")
	}
	for _, p := range slow { // their clients leave, so only the failures count
		p.leave()
		p.leave()
	}
	call(c, false)
	if c.wait("d") == 0 {
		t.Error("11 failures of 11 calls did not open it")
	}
}

// A load balancer that restarts cuts old streams, while every new call works.
func TestOldStreamsThatBreakAreComparedWithTheirOwnCalls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := quietCircuits()
		var old []*permit
		for range 15 {
			p, _ := c.enter("d", false)
			p.good()
			old = append(old, p)
		}
		time.Sleep(time.Minute)
		for range 20 {
			call(c, true)
		}
		for _, p := range old {
			p.bad(false)
		}
		if c.wait("d") > 0 {
			t.Error("15 failures of 35 calls opened the circuit")
		}
	})
}

// Found by the provider incident of 2026-12-26. A silent provider is noticed only after
// 60 seconds. By then the last 30 seconds are full of calls that still wait, and half of
// them, without a stream, never say anything.
func TestASilentProviderOpensTheCircuit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := quietCircuits()
		started := time.Now()
		for c.wait("d") == 0 && time.Since(started) < 5*time.Minute {
			stream, _ := c.enter("d", false)
			_, _ = c.enter("d", false) // it waits for its answer until the client gives up
			time.AfterFunc(time.Minute, func() { stream.bad(false) })
			time.Sleep(200 * time.Millisecond)
		}
		if took := time.Since(started); took > 65*time.Second {
			t.Errorf("the circuit was still closed after %v", took)
		}
		time.Sleep(time.Minute) // the calls on their way end inside the test
	})
}

// A deployment that also answers is not silent: calls that wait are no failures.
func TestLateFailuresAreComparedWithEveryAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := quietCircuits()
		var old []*permit
		for range 24 {
			p, _ := c.enter("d", false)
			old = append(old, p)
		}
		time.Sleep(time.Minute)
		for _, p := range old[:12] { // slow answers, that arrive only now
			p.good()
		}
		for _, p := range old[12:23] {
			p.bad(false)
		}
		if c.wait("d") > 0 {
			t.Error("11 failures and 12 answers opened the circuit")
		}
		old[23].bad(false)
		if c.wait("d") == 0 {
			t.Error("12 failures and 12 answers did not open the circuit")
		}
	})
}

// A quick failure is compared with everything that is known, so with calls that ended
// after a long time too.
func TestAQuickFailureAfterLateOnesDoesNotStandAlone(t *testing.T) {
	for name, late := range map[string]struct{ answers, failures int }{"mostly answers": {60, 20}, "only broken streams": {0, 15}} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := quietCircuits()
				var old []*permit
				for range late.answers + late.failures {
					p, _ := c.enter("d", false)
					old = append(old, p)
				}
				time.Sleep(time.Minute)
				for range 20 {
					call(c, true)
				}
				for i, p := range old {
					if i < late.answers {
						p.good()
					} else {
						p.bad(false)
					}
				}
				call(c, false)
				if c.wait("d") > 0 {
					t.Error("one quick failure opened a circuit that works")
				}
			})
		})
	}
}

func TestLateAnswersOfAnOldTimeDoNotHideAnOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := quietCircuits()
		var old []*permit
		for range 100 {
			p, _ := c.enter("d", false)
			old = append(old, p)
		}
		time.Sleep(time.Minute)
		for _, p := range old {
			p.good()
		}
		p, _ := c.enter("d", false)
		p.bad(true)
		time.Sleep(c.wait("d"))
		for range goodProbes {
			call(c, true)
		}
		for range fewestCalls {
			call(c, false)
		}
		if c.wait("d") == 0 {
			t.Error("answers from before the circuit opened hid the new outage")
		}
	})
}

// Up to the length of the window, calls that still wait count as calls.
func TestAFailureInsideTheWindowIsComparedWithCallsOnTheirWay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := quietCircuits()
		var calls []*permit
		for range 40 {
			p, _ := c.enter("d", false)
			calls = append(calls, p)
		}
		time.Sleep(circuitSlots*slotLength - slotLength)
		for _, p := range calls[:fewestCalls] {
			p.bad(false)
		}
		if c.wait("d") > 0 {
			t.Error("10 failures opened the circuit, while 30 calls were on their way")
		}
	})
}

func TestACallThatWasNeverMadeCostsNoBudget(t *testing.T) {
	c := quietCircuits()
	for range 50 {
		p, _ := c.enter("d", true)
		if p == nil {
			t.Fatal("retries that no limit admitted used up the budget")
		}
		p.leave()
	}
	for range 10 {
		p, _ := c.enter("d", true)
		p.sent()
		p.leave()
	}
	if p, _ := c.enter("d", true); p != nil {
		t.Error("retries that were made do not count")
	}
}

func TestAnOldOutageIsForgotten(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := quietCircuits()
		opened(c)
		time.Sleep(c.wait("d") + memory + time.Second)
		a, _ := c.enter("d", false)
		b, _ := c.enter("d", false)
		if a == nil || b == nil {
			t.Fatal("still one call at a time")
		}
		a.bad(false)
		if c.wait("d") > 0 {
			t.Error("one failure opened it again")
		}
	})
}

// A client that does not read makes the provider wait, until the provider gives up.
func TestASlowClientIsNotTheFaultOfTheProvider(t *testing.T) {
	gaveUp := make(chan struct{})
	h := start(t, options{provider: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		defer close(gaveUp)
		w.Header().Set("Content-Type", "text/event-stream")
		event := []byte(`data: {"id":"x","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"content":"` +
			strings.Repeat("x", 100_000) + `"},"finish_reason":null}]}` + "\n\n")
		for {
			_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(2 * time.Second))
			if _, err := w.Write(event); err != nil {
				panic(http.ErrAbortHandler)
			}
		}
	})})
	resp := h.post(chatBody(true, "hi", ""))
	<-gaveUp
	for i := range 9 { // with this stream, 4 of 10 calls failed. One more would be half
		p, _ := h.server.circuits.enter("d_fake", false)
		if i < 5 {
			p.good()
		} else {
			p.bad(false)
		}
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	eventually(t, "the end", func() bool { return strings.Contains(h.logs.String(), `"outcome":"partial"`) })
	if h.server.circuits.wait("d_fake") > 0 {
		t.Error("it counted as a failure")
	}
}

func TestAnAccountWithoutFundsOpensForEveryProvider(t *testing.T) {
	h := start(t, options{speaks: "anthropic", provider: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusPaymentRequired)
	})})
	_ = h.post(chatBody(false, "hi", ""))
	if h.server.circuits.wait("d_fake") == 0 {
		t.Error("402 did not open the circuit")
	}
}

// The first output of a long stream is enough for the next probe.
func TestALongStreamDoesNotKeepThePlace(t *testing.T) {
	h, _ := perform(t, stage{deployments: []string{"a"}, scripts: map[string][]string{"a": {noFunds, `{"text":"abc","chunk_runes":1,"hang_after":2}`}},
		config: func(c *Config) { c.ProviderIdleTimeout = time.Minute }})
	_ = h.post(chatBody(false, "hi", ""))
	h.server.circuits.mu.Lock()
	h.server.circuits.all["d_a"].until = time.Now() // the wait is over
	h.server.circuits.mu.Unlock()
	ctx, leave := context.WithCancel(t.Context())
	defer leave()
	h.do(h.request(ctx, chatBody(true, "hi", ""))) // returns with the first output, and hangs
	answer(t, h.post(chatBody(false, "hi", "")), false)
}

func TestTheClientHearsTheShortestWait(t *testing.T) {
	h := start(t, options{speaks: "openai", snapshot: models("priority",
		object{"id": "d_a", "credential_ref": "missing"}, object{"id": "d_b"}, object{"id": "d_c"})})
	h.server.credentials = func(ref string) (string, error) {
		if ref == "missing" {
			return "", errors.New("the file is missing")
		}
		return providerKey, nil
	}
	for _, id := range []string{"d_b", "d_c"} {
		p, _ := h.server.circuits.enter(id, false)
		p.bad(true)
	}
	h.server.circuits.mu.Lock()
	h.server.circuits.all["d_b"].until = time.Now().Add(time.Minute)
	h.server.circuits.all["d_c"].until = time.Now().Add(4500 * time.Millisecond)
	h.server.circuits.mu.Unlock()
	resp := h.post(chatBody(false, "hi", ""))
	if got := resp.Header.Get("Retry-After"); got != "5" || resp.Header.Get("X-Should-Retry") != "" {
		t.Errorf("Retry-After %q, X-Should-Retry %q", got, resp.Header.Get("X-Should-Retry"))
	}
}

// The circuit can open, or its probe can start, between the decision and the call.
func TestALateRefusalIsAnAnswerToo(t *testing.T) {
	h := start(t, options{speaks: "openai"})
	var asked atomic.Int32
	h.server.credentials = func(string) (string, error) { // it is read after the decision too
		if p, _ := h.server.circuits.enter("d_fake", false); p != nil && asked.Add(1) == 2 {
			p.bad(true)
		}
		return providerKey, nil
	}
	resp := h.post(chatBody(false, "hi", ""))
	if e := readError(t, resp.Body); resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") == "" {
		t.Errorf("status %d, %+v", resp.StatusCode, e)
	}
}

func times(n int, script string) []string {
	return strings.Split(strings.Repeat(script+"\n", n-1)+script, "\n")
}

// In a full outage, the first deployment is soon left alone, and nobody notices.
func TestAnOutageIsLeftAlone(t *testing.T) {
	for _, stream := range []bool{false, true} {
		h, p := perform(t, stage{scripts: map[string][]string{"a": times(100, status(503))}})
		for i := range 40 {
			if got := answer(t, h.post(chatBody(stream, "hi", "")), stream); got != "from d_b" {
				t.Fatalf("request %d: %q", i, got)
			}
		}
		if n := strings.Count(p.calls(), "a"); n != 10 {
			t.Errorf("the broken deployment was called %d times, want 10", n)
		}
		eventually(t, "the reason in the route", func() bool { return strings.Contains(h.logs.String(), `{"deployment":"d_a","refused":"circuit"}`) })
		if n := strings.Count(h.logs.String(), `"msg":"circuit opened","deployment":"d_a"`); n != 1 {
			t.Errorf("%d log lines about the circuit", n)
		}
	}
}

func TestWhatCountsAsAFailure(t *testing.T) {
	for script, want := range map[string]string{
		noFunds: "at once", status(401): "at once",
		status(403): "after ten", status(404): "after ten", status(429): "after ten", status(500): "after ten", status(503): "after ten",
		`{"disconnect_after":0}`: "after ten", `{"disconnect_after":4,"text":"abcdef","chunk_runes":1}`: "after ten", `{"hang_after":0}`: "after ten",
		status(400): "never", status(408): "never", status(422): "never",
	} {
		t.Run(script, func(t *testing.T) {
			t.Parallel()
			h, p := perform(t, stage{deployments: []string{"a"}, scripts: map[string][]string{"a": times(30, script)}, config: oneAttempt})
			h.server.config.ProviderIdleTimeout = 100 * time.Millisecond
			for range 12 {
				resp := h.post(chatBody(true, "hi", ""))
				if resp.StatusCode == http.StatusOK {
					readStream(t, resp)
				}
			}
			n := map[string]int{"at once": 1, "after ten": 10, "never": 12}[want]
			if got := len(strings.Fields(p.calls())); got != n {
				t.Errorf("%d calls, want %d", got, n)
			}
		})
	}
}

func TestAClientThatLeavesSaysNothingAboutTheProvider(t *testing.T) {
	h, p := perform(t, stage{deployments: []string{"a"}, scripts: map[string][]string{"a": times(12, `{"first_delay_ms":5000}`)}, config: func(c *Config) { c.ProviderIdleTimeout = time.Minute }})
	for i := range 12 {
		ctx, leave := context.WithCancel(t.Context())
		go func() {
			for len(strings.Fields(p.calls())) <= i && ctx.Err() == nil { // not before the provider has the request
				time.Sleep(time.Millisecond)
			}
			leave()
		}()
		if resp, err := h.client.Do(h.request(ctx, chatBody(false, "hi", ""))); err == nil {
			_ = resp.Body.Close()
		}
		leave()
	}
	eventually(t, "the log", func() bool { return strings.Count(h.logs.String(), `"msg":"request"`) == 12 })
	if h.server.circuits.wait("d_a") != 0 {
		t.Error("impatient clients opened the circuit")
	}
}

// Nobody can answer, but the request is fine: 503 with the time to come back.
func TestWhenEveryCircuitIsOpenTheClientHearsWhenToComeBack(t *testing.T) {
	h, p := perform(t, stage{scripts: map[string][]string{"a": {noFunds}, "b": {noFunds}}})
	_ = h.post(chatBody(false, "hi", ""))
	resp := h.post(chatBody(false, "hi", ""))
	after, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
	if e := readError(t, resp.Body); resp.StatusCode != http.StatusServiceUnavailable || e.Code != "no_healthy_deployment" || resp.Header.Get("X-Should-Retry") != "" {
		t.Errorf("status %d, %+v, X-Should-Retry %q", resp.StatusCode, e, resp.Header.Get("X-Should-Retry"))
	}
	if after < 12 || after > 18 {
		t.Errorf("Retry-After = %d", after)
	}
	if p.calls() != "a b" {
		t.Errorf("calls %s", p.calls())
	}
}

func TestAnOpenCircuitIsNotBlamedOnTheRequest(t *testing.T) {
	const endsWithAssistant = `{"model":"chat-default","messages":[{"role":"user","content":"a"},{"role":"assistant","content":"b"}]}`
	h := start(t, options{speaks: "openai", snapshot: models("priority",
		object{"id": "d_a", "provider": "anthropic", "capabilities": []string{}}, object{"id": "d_b"})})
	p, _ := h.server.circuits.enter("d_b", false)
	p.bad(true)
	resp := h.post(endsWithAssistant) // only d_b can express it
	if e := readError(t, resp.Body); resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") == "" {
		t.Errorf("status %d, %+v", resp.StatusCode, e)
	}
}

func TestRetriesStopWhenTheirBudgetIsUsedUp(t *testing.T) {
	const failing = 4 // of 10 requests. Not enough for the circuit
	var script []string
	for i := range 200 {
		if i%10 >= 10-failing { // the good ones first, so it is never half
			script = append(script, status(503))
		} else {
			script = append(script, fmt.Sprintf(good, "d_a"))
		}
	}
	h, p := perform(t, stage{scripts: map[string][]string{"a": script}})
	refused := 0
	for range 100 {
		if resp := h.post(chatBody(false, "hi", "")); resp.StatusCode != http.StatusOK {
			refused++
		}
	}
	if n := strings.Count(p.calls(), "b"); n != 10 {
		t.Errorf("%d fallbacks, want the minimum of 10", n)
	}
	if refused == 0 || !strings.Contains(h.logs.String(), `"refused":"retry_budget"`) {
		t.Errorf("%d requests ended with the error of the provider", refused)
	}
}

// Whatever ends a request, its probe must make room, or nobody ever tries again.
func TestAProbeAlwaysEnds(t *testing.T) {
	refuse := false
	gate := &scriptedGate{admit: func(context.Context) (admission.Decision, error) {
		if refuse {
			return admission.Decision{Refused: admission.Budget}, nil
		}
		return admission.Decision{}, nil
	}}
	h, p := perform(t, stage{gate: gate, deployments: []string{"a"}, scripts: map[string][]string{"a": {noFunds, status(400)}}})
	_ = h.post(chatBody(false, "hi", ""))
	h.server.circuits.mu.Lock()
	h.server.circuits.all["d_a"].until = time.Now() // the wait is over
	h.server.circuits.mu.Unlock()

	refuse = true
	resp := h.post(chatBody(false, "hi", ""))
	if e := readError(t, resp.Body); e.Code != budgetGone {
		t.Fatalf("%+v", e)
	}
	refuse = false
	resp = h.post(chatBody(false, "hi", ""))
	if e := readError(t, resp.Body); resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("after a refused probe: %+v", e)
	}
	answer(t, h.post(chatBody(false, "hi", "")), false)
	if p.calls() != "a a a" {
		t.Errorf("calls %s", p.calls())
	}
}

// The failure that opens a circuit is not followed by one more call.
func TestAnOpenCircuitEndsTheRetriesOfItsRequest(t *testing.T) {
	h, p := perform(t, stage{deployments: []string{"a"}, scripts: map[string][]string{"a": times(40, status(503))}})
	for range 6 {
		_ = h.post(chatBody(false, "hi", ""))
	}
	if n := len(strings.Fields(p.calls())); n != 10 {
		t.Errorf("%d calls, want 10", n)
	}
}

func TestNobodyWaitsForACallThatWillNotBeMade(t *testing.T) {
	h, p := perform(t, stage{deployments: []string{"a"}, scripts: map[string][]string{"a": {`{"status":429,"retry_after":"3"}`}}})
	for range 9 {
		p, _ := h.server.circuits.enter("d_a", false)
		p.bad(false)
	}
	started := time.Now()
	resp := h.post(chatBody(false, "hi", "")) // the tenth failure
	if took := time.Since(started); resp.StatusCode != http.StatusServiceUnavailable || took > 2*time.Second || p.calls() != "a" {
		t.Errorf("status %d after %v, calls %s", resp.StatusCode, took, p.calls())
	}
}
