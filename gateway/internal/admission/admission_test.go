package admission

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/ductai202/tollgate-ai/gateway/internal/policy"
	"github.com/ductai202/tollgate-ai/gateway/internal/redistest"
)

func connect(t *testing.T, lease time.Duration) *Redis {
	t.Helper()
	r, err := Connect(redistest.Address(t), Options{Insecure: true, Lease: lease})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Disconnect() })
	return r
}

// scopes returns a tenant, a project, and a key that no other test uses.
func scopes() []policy.Limit {
	return []policy.Limit{
		{Scope: "tenant", ID: redistest.ID("t"), MonthlyBudgetMicroUSD: new(int64(1e9))}, {Scope: "project", ID: redistest.ID("p")}, {Scope: "key", ID: redistest.ID("k")},
	}
}

func request(scopes []policy.Limit, tokens int64) Request {
	return priced(scopes, tokens, 0)
}

func priced(scopes []policy.Limit, tokens, cost int64) Request {
	return Request{
		Attempt: Attempt{RequestID: redistest.ID("req"), Number: 1, TenantID: scopes[0].ID, ProjectID: scopes[1].ID, KeyID: scopes[2].ID, InputTokens: tokens},
		Scopes:  scopes, Cost: cost,
	}
}

func (r *Redis) must(t *testing.T, request Request) Decision {
	t.Helper()
	decision, err := r.Admit(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	return decision
}

func (r *Redis) finish(t *testing.T, request Request, used, cost int64) {
	t.Helper()
	r.end(t, request, &Result{Kind: Settlement, Basis: ProviderReported, Outcome: "completed", OutputTokens: used, Cost: cost})
}

func (r *Redis) end(t *testing.T, request Request, result *Result) {
	t.Helper()
	if err := r.Close(t.Context(), request, result); err != nil {
		t.Fatal(err)
	}
}

// content returns everything stored for the scopes.
func (r *Redis) content(t *testing.T, scopes []policy.Limit) map[string]string {
	t.Helper()
	all := map[string]string{}
	for _, key := range r.keys(t, scopes) {
		if dump, err := r.client.Dump(t.Context(), key).Result(); err == nil {
			all[key] = dump
		}
	}
	return all
}

func (r *Redis) keys(t *testing.T, scopes []policy.Limit) []string {
	t.Helper()
	var keys []string
	for _, s := range scopes {
		for _, kind := range []string{"revoked:", "inflight:", "rate:", "tokens:"} {
			keys = append(keys, kind+s.Scope+":"+s.ID)
		}
		keys = append(keys, r.spending(t, s))
	}
	return keys
}

// spending returns the key of this month's budget.
func (r *Redis) spending(t *testing.T, s policy.Limit) string {
	t.Helper()
	now, err := r.client.Time(t.Context()).Result()
	if err != nil {
		t.Fatal(err)
	}
	return "budget:" + s.Scope + ":" + s.ID + ":" + now.UTC().Format("200601")
}

// spent checks what every scope has spent and reserved.
func (r *Redis) spent(t *testing.T, scopes []policy.Limit, spent, reserved string) {
	t.Helper()
	for _, s := range scopes {
		got := r.client.HMGet(t.Context(), r.spending(t, s), "spent", "reserved").Val()
		if len(got) != 2 || fmt.Sprint(got[0]) != spent || fmt.Sprint(got[1]) != reserved {
			t.Errorf("%s: spent and reserved = %v, want %s and %s", s.Scope, got, spent, reserved)
		}
	}
}

// events returns the usage events of one tenant.
func (r *Redis) events(t *testing.T, tenant string) []map[string]any {
	t.Helper()
	all, err := r.client.XRange(t.Context(), "usage-events", "-", "+").Result()
	if err != nil {
		t.Fatal(err)
	}
	var found []map[string]any
	for _, entry := range all {
		if attempt, ok := entry.Values["attempt"].(string); ok && strings.Contains(attempt, `"`+tenant+`"`) {
			found = append(found, entry.Values)
		}
	}
	return found
}

// Covers INV-04. Four gateways share the limits, and all requests come at once.
func TestGatewaysTogetherNeverPassALimit(t *testing.T) {
	gateways := []*Redis{connect(t, time.Minute), connect(t, time.Minute), connect(t, time.Minute), connect(t, time.Minute)}
	const each = 100
	for name, test := range map[string]struct {
		set    func(*policy.Limit)
		most   int64
		refill float64 // more requests per second that become possible while the test runs
	}{
		"concurrency": {func(l *policy.Limit) { l.Concurrency = new(int64(7)) }, 7, 0},
		"requests":    {func(l *policy.Limit) { l.RPM, l.Burst = new(int64(1)), new(int64(40)) }, 40, 1.0 / 60},
		"tokens":      {func(l *policy.Limit) { l.TPM = new(int64(1500)) }, 15, 1500.0 / 60 / 100},
		"budget":      {func(l *policy.Limit) { l.MonthlyBudgetMicroUSD = new(int64(110)) }, 11, 0},
	} {
		for scope := range 3 {
			t.Run(name+" of the "+scopes()[scope].Scope, func(t *testing.T) {
				limited := scopes()
				test.set(&limited[scope])
				var admitted atomic.Int64
				var clients sync.WaitGroup
				started := time.Now()
				for _, gateway := range gateways {
					for range each {
						clients.Go(func() {
							asked := priced(limited, 100, 10)
							decision, err := gateway.Admit(t.Context(), asked)
							for errors.Is(err, ErrNotAsked) { // hundreds of new connections at once can be too many
								time.Sleep(10 * time.Millisecond)
								decision, err = gateway.Admit(t.Context(), asked)
							}
							if err != nil {
								t.Error(err)
							} else if decision.Refused == "" {
								admitted.Add(1)
							}
						})
					}
				}
				clients.Wait()
				most := test.most + int64(time.Since(started).Seconds()*test.refill)
				if got := admitted.Load(); got < test.most || got > most {
					t.Errorf("admitted %d, want %d to %d", got, test.most, most)
				}
			})
		}
	}
}

func TestARefusedRequestConsumesNothing(t *testing.T) {
	r := connect(t, time.Minute)
	for name, block := range map[string]func(*policy.Limit){
		"concurrency": func(l *policy.Limit) { l.Concurrency = new(int64(0)) },
		"requests":    func(l *policy.Limit) { l.RPM = new(int64(0)) },
		"tokens":      func(l *policy.Limit) { l.TPM = new(int64(9)) },
		"budget":      func(l *policy.Limit) { l.MonthlyBudgetMicroUSD = new(int64(0)) },
	} {
		t.Run(name, func(t *testing.T) {
			limited := scopes()
			for i := range limited {
				// Low enough that no bucket is full again, and gone, while the test runs.
				limited[i].RPM, limited[i].TPM, limited[i].Concurrency = new(int64(2)), new(int64(10000)), new(int64(10))
			}
			if decision := r.must(t, request(limited, 5000)); decision.Refused != "" {
				t.Fatal(decision)
			}
			before := r.content(t, limited)
			block(&limited[2]) // the last scope that is checked
			refused := request(limited, 10)
			if decision := r.must(t, refused); decision.Refused == "" || decision.RetryAfter != 0 {
				t.Errorf("decision = %+v, want a refusal for good", decision)
			}
			if after := r.content(t, limited); len(before) == 0 || !maps.Equal(before, after) {
				t.Errorf("counters changed from %d to %d entries, or their content did", len(before), len(after))
			}
			if n := r.client.Exists(t.Context(), "reservation:"+refused.Attempt.Name()).Val(); n != 0 {
				t.Error("a refused request has a reservation")
			}
		})
	}
}

func TestClosingReturnsTheLeaseAndTheUnusedTokens(t *testing.T) {
	r := connect(t, time.Minute)
	for name, test := range map[string]struct {
		used int64
		next Reason // for a request of 700 tokens, when the limit is 1000 and 600 were estimated
	}{
		"used less":         {100, ""},
		"used nothing":      {0, ""},
		"used the estimate": {600, Tokens},
		"used more":         {900, Tokens},
	} {
		t.Run(name, func(t *testing.T) {
			limited := scopes()
			limited[0].TPM, limited[1].Concurrency = new(int64(1000)), new(int64(1))
			first := request(limited, 600)
			if decision := r.must(t, first); decision.Refused != "" {
				t.Fatal(decision)
			}
			if decision := r.must(t, request(limited, 1)); decision.Refused != Concurrency || decision.RetryAfter == 0 {
				t.Errorf("second at once = %+v", decision)
			}
			r.finish(t, first, test.used, 0)
			once := r.content(t, limited)
			r.end(t, first, nil) // again, with another result
			if !maps.Equal(once, r.content(t, limited)) {
				t.Error("closing twice changed the counters twice")
			}
			if decision := r.must(t, request(limited, 700)); decision.Refused != test.next {
				t.Errorf("next = %+v, want %q", decision, test.next)
			}
		})
	}
}

// Covers INV-08: what an attempt costs, by how it ended.
func TestClosingChargesOnceAndWritesOneEvent(t *testing.T) {
	r := connect(t, time.Minute)
	for name, test := range map[string]struct {
		result *Result
		spent  string
		events int
	}{
		"real cost":             {&Result{Kind: Settlement, Basis: ProviderReported, Outcome: "completed", InputTokens: 5, OutputTokens: 7, Cost: 30}, "30", 1},
		"more than reserved":    {&Result{Kind: Settlement, Basis: ProviderReported, Outcome: "completed", OutputTokens: 9999, Cost: 500}, "500", 1},
		"free of charge":        {&Result{Kind: Settlement, Basis: ProviderReported, Outcome: "completed"}, "0", 1},
		"unknown":               {&Result{Kind: UncertainHold, Basis: Estimated, Outcome: "deadline", InputTokens: 100, Cost: 70}, "70", 1},
		"provider did nothing ": {nil, "<nil>", 0},
	} {
		t.Run(name, func(t *testing.T) {
			limited := scopes()
			attempt := priced(limited, 100, 70)
			r.must(t, attempt)
			r.spent(t, limited, "<nil>", "70")
			for range 2 {
				r.end(t, attempt, test.result)
				r.spent(t, limited, test.spent, "0")
			}
			r.finish(t, attempt, 1, 1) // a late call with another result
			r.spent(t, limited, test.spent, "0")
			events := r.events(t, limited[0].ID)
			if len(events) != test.events {
				t.Fatalf("%d events", len(events))
			}
			if n := r.client.ZScore(t.Context(), "reservations:expiry", attempt.Attempt.Name()).Err(); n == nil {
				t.Error("it still waits for its end")
			}
			if test.events == 0 {
				return
			}
			event := events[0]
			if event["cost_micro_usd"] != test.spent || event["month"] != strings.TrimPrefix(r.spending(t, limited[0]), "budget:tenant:"+limited[0].ID+":") {
				t.Errorf("event = %v", event)
			}
			var result Result
			if text, _ := event["result"].(string); json.Unmarshal([]byte(text), &result) != nil {
				t.Fatalf("result = %v", event["result"])
			}
			result.Cost = test.result.Cost
			if result != *test.result {
				t.Errorf("result = %+v", result)
			}
		})
	}
}

// Redis can lose its data while the provider works. The call was still made.
// A request that runs over the end of a month belongs to the month that reserved it.
func TestAMonthPaysForWhatItReserved(t *testing.T) {
	r := connect(t, time.Minute)
	limited := scopes()
	attempt := priced(limited, 100, 70)
	r.must(t, attempt)
	for _, s := range limited { // as if the reservation was made in an earlier month
		if err := r.client.Rename(t.Context(), r.spending(t, s), "budget:"+s.Scope+":"+s.ID+":202001").Err(); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.client.HSet(t.Context(), "reservation:"+attempt.Attempt.Name(), "month", "202001").Err(); err != nil {
		t.Fatal(err)
	}
	r.finish(t, attempt, 1, 30)
	r.spent(t, limited, "<nil>", "<nil>")
	for _, s := range limited {
		if got := r.client.HMGet(t.Context(), "budget:"+s.Scope+":"+s.ID+":202001", "spent", "reserved").Val(); fmt.Sprint(got) != "[30 0]" {
			t.Errorf("%s: earlier month = %v", s.Scope, got)
		}
	}
	if events := r.events(t, limited[0].ID); len(events) != 1 || events[0]["month"] != "202001" {
		t.Errorf("events = %v", events)
	}
}

func TestACallIsChargedEvenIfItsReservationIsLost(t *testing.T) {
	r := connect(t, time.Minute)
	limited := scopes()
	limited[0].TPM = new(int64(1000))
	attempt := priced(limited, 500, 70)
	for range 2 {
		r.finish(t, attempt, 900, 30)
		r.spent(t, limited, "30", "<nil>")
	}
	if n := len(r.events(t, limited[0].ID)); n != 1 {
		t.Errorf("%d events", n)
	}
	released := priced(limited, 500, 70)
	r.end(t, released, nil)
	r.spent(t, limited, "30", "<nil>")
}

// Covers INV-08, FS-13, and FS-20. The gateway is gone after the admission.
func TestSweepChargesWhatNobodyClosed(t *testing.T) {
	dying, r := connect(t, 50*time.Millisecond), connect(t, time.Minute)
	limited := scopes()
	limited[0].Concurrency = new(int64(1))
	lost := priced(limited, 100, 70)
	lost.Attempt.Alias, lost.Attempt.DeploymentID, lost.Attempt.PriceVersion, lost.Attempt.PolicyVersion = "chat", "d_1", 1, 1
	dying.must(t, lost)
	open := priced(scopes(), 100, 70)
	r.must(t, open)
	time.Sleep(60 * time.Millisecond)
	sweep(t, r)
	r.spent(t, limited, "70", "0")
	r.spent(t, open.Scopes, "<nil>", "70") // not past its end
	if decision := r.must(t, priced(limited, 1, 0)); decision.Refused != "" {
		t.Errorf("the lease is still held: %+v", decision)
	}
	event := r.events(t, limited[0].ID)[0]
	if text, _ := event["result"].(string); !strings.Contains(text, `"uncertain_hold"`) || !strings.Contains(text, `"gateway_lost"`) || event["adjusts"] != nil {
		t.Errorf("event = %v", event)
	}
	sweep(t, r)
	if n := len(r.events(t, limited[0].ID)); n != 1 {
		t.Errorf("%d events after a second sweep", n)
	}
	followsTheContract(t, event)
}

func sweep(t *testing.T, r *Redis) {
	t.Helper()
	for {
		n, err := r.Sweep(t.Context())
		if err != nil && !strings.Contains(err.Error(), "cannot be read") { // see TestAnUnreadableReservationStopsNoOther
			t.Fatal(err)
		}
		if n < mostSwept {
			return
		}
	}
}

func TestUnreadableReservationsStopNoOther(t *testing.T) {
	dying, r := connect(t, 50*time.Millisecond), connect(t, time.Minute)
	prefix := redistest.ID("broken")
	var names []string
	pipe := r.client.TxPipeline()
	plant := func(score float64, store func(key string)) {
		name := prefix + ":" + strconv.Itoa(len(names))
		names = append(names, name)
		store("reservation:" + name)
		pipe.ZAdd(t.Context(), ends, redis.Z{Score: score, Member: name}) // before all others
	}
	plant(1, func(key string) { pipe.HSet(t.Context(), key, "attempt", "{}", "cost", "canary") })
	plant(1, func(key string) { pipe.Set(t.Context(), key, "canary", 0) })
	for range mostSwept { // more than one page
		plant(2, func(key string) { pipe.HSet(t.Context(), key, "attempt", "canary", "cost", 1) })
	}
	if _, err := pipe.Exec(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer func() {
		for _, name := range names {
			r.client.Del(context.Background(), "reservation:"+name)
			r.client.ZRem(context.Background(), ends, name)
			r.client.ZRem(context.Background(), unreadable, name)
		}
	}()
	lost := priced(scopes(), 100, 70)
	dying.must(t, lost)
	time.Sleep(60 * time.Millisecond)
	for range 2 {
		if _, err := r.Sweep(t.Context()); err == nil || !strings.Contains(err.Error(), prefix) || strings.Contains(err.Error(), "canary") {
			t.Errorf("error = %v", err)
		}
	}
	sweep(t, r)
	r.spent(t, lost.Scopes, "70", "0")
	for _, name := range names {
		if err := r.client.ZScore(t.Context(), unreadable, name).Err(); err != nil {
			t.Fatalf("%s is lost: %v", name, err)
		}
	}
}

// Without a control plane nobody reads events, so they must neither fill Redis nor stop admission.
func TestWithoutALedgerThereAreNoEvents(t *testing.T) {
	r, err := Connect(redistest.Address(t), Options{Insecure: true, Lease: 20 * time.Millisecond, NoLedger: true, MostEvents: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Disconnect() }()
	limited := scopes()
	for range 3 {
		attempt := priced(limited, 1, 10)
		if decision := r.must(t, attempt); decision.Refused != "" {
			t.Fatal(decision)
		}
		r.end(t, attempt, &Result{Kind: Settlement, Basis: ProviderReported, Outcome: "completed", OutputTokens: 1, Cost: 10})
	}
	late := priced(limited, 1, 10)
	r.must(t, late)
	time.Sleep(30 * time.Millisecond)
	sweep(t, r)
	r.end(t, late, &Result{Kind: Settlement, Basis: ProviderReported, Outcome: "completed", OutputTokens: 1, Cost: 5})
	r.spent(t, limited, "35", "0")
	if events := r.events(t, limited[0].ID); len(events) != 0 {
		t.Errorf("events = %v", events)
	}
}

// Covers FS-20: the gateway was only slow, and knows the real cost after the sweep.
func TestALateCloseCorrectsTheSweep(t *testing.T) {
	dying, r := connect(t, 20*time.Millisecond), connect(t, time.Minute)
	for name, test := range map[string]struct {
		result     *Result
		spent, sum string
	}{
		"cheaper":              {&Result{Kind: Settlement, Basis: ProviderReported, Outcome: "completed", OutputTokens: 7, Cost: 30}, "30", "-40"},
		"dearer":               {&Result{Kind: Settlement, Basis: ProviderReported, Outcome: "completed", OutputTokens: 700, Cost: 90}, "90", "20"},
		"provider did nothing": {nil, "0", "-70"},
	} {
		t.Run(name, func(t *testing.T) {
			limited := scopes()
			attempt := priced(limited, 100, 70)
			attempt.Attempt.Alias, attempt.Attempt.DeploymentID, attempt.Attempt.PriceVersion, attempt.Attempt.PolicyVersion = "chat", "d_1", 1, 1
			dying.must(t, attempt)
			time.Sleep(30 * time.Millisecond)
			sweep(t, r)
			mark := "closed:" + attempt.Attempt.Name()
			if left := r.client.TTL(t.Context(), mark).Val(); left < 23*time.Hour || left > 24*time.Hour {
				t.Errorf("a late gateway has %v to come back, want a day", left)
			}
			for range 2 {
				r.end(t, attempt, test.result)
				if left := r.client.TTL(t.Context(), mark).Val(); left < 50*time.Minute || left > time.Hour {
					t.Errorf("a closed attempt stays for %v, want an hour", left)
				}
				r.spent(t, limited, test.spent, "0")
			}
			events := r.events(t, limited[0].ID)
			if len(events) != 2 || events[1]["cost_micro_usd"] != test.sum || events[1]["adjusts"] != "1" {
				t.Fatalf("events = %v", events)
			}
			followsTheContract(t, events[1])
		})
	}
}

// Covers FS-15. The mark is shared, so this uses keys of its own.
func TestNobodyIsAdmittedUntilCountersAreRebuilt(t *testing.T) {
	r := connect(t, time.Minute)
	r.options.Rebuilt = true
	ctx := t.Context()
	r.client.Del(ctx, "hydrated")
	limited := scopes()
	before := r.content(t, limited)
	if decision := r.must(t, request(limited, 1)); decision.Refused != NotRebuilt {
		t.Errorf("without the mark: %+v", decision)
	}
	if !maps.Equal(before, r.content(t, limited)) {
		t.Error("the refused request changed something")
	}
	r.client.Set(ctx, "hydrated", 1, 0)
	defer r.client.Del(ctx, "hydrated")
	if decision := r.must(t, request(limited, 1)); decision.Refused != "" {
		t.Errorf("with the mark: %+v", decision)
	}
}

// Covers FS-19.
func TestTooManyWaitingEventsStopAdmission(t *testing.T) {
	r := connect(t, time.Minute)
	limited := scopes()
	r.finish(t, request(limited, 1), 1, 1)
	waiting := r.client.XLen(t.Context(), events).Val()
	r.options.MostEvents = waiting
	if decision := r.must(t, request(limited, 1)); decision.Refused != Backlog {
		t.Errorf("%d of %d events: %+v", waiting, waiting, decision)
	}
	r.options.MostEvents = 1 << 40
	if decision := r.must(t, request(limited, 1)); decision.Refused != "" {
		t.Errorf("below the cap: %+v", decision)
	}
}

func TestOnlyATenantNeedsABudget(t *testing.T) {
	r := connect(t, time.Minute)
	limited := scopes()
	limited[0].MonthlyBudgetMicroUSD = nil
	if decision := r.must(t, priced(limited, 1, 0)); decision.Refused != Budget || decision.RetryAfter != 0 {
		t.Errorf("a tenant without a budget: %+v", decision)
	}
}

// The month before counts when a budget is set in the middle of a month, and
// what is reserved counts as spent.
func TestABudgetCountsWhatCameBeforeIt(t *testing.T) {
	r := connect(t, time.Minute)
	limited := scopes()
	first := priced(limited, 1, 60)
	r.must(t, first)
	r.finish(t, first, 1, 60)
	r.must(t, priced(limited, 1, 30))
	limited[2].MonthlyBudgetMicroUSD = new(int64(100))
	if decision := r.must(t, priced(limited, 1, 11)); decision.Refused != Budget {
		t.Errorf("60 spent, 30 reserved, 11 asked of 100: %+v", decision)
	}
	if decision := r.must(t, priced(limited, 1, 10)); decision.Refused != "" {
		t.Errorf("60 spent, 30 reserved, 10 asked of 100: %+v", decision)
	}
}

func TestMonthOfATime(t *testing.T) {
	r := connect(t, time.Minute)
	script := redis.NewScript(monthSource + "return month_of(tonumber(ARGV[1]))")
	for _, text := range []string{
		"1970-01-01T00:00:00Z", "2024-02-29T23:59:59.999Z", "2024-03-01T00:00:00Z", "2026-02-28T23:59:59.999Z", "2026-03-01T00:00:00Z",
		"2026-12-31T23:59:59.999Z", "2027-01-01T00:00:00Z", "2100-02-28T12:00:00Z", "2100-03-01T00:00:00Z",
	} {
		at, err := time.Parse(time.RFC3339Nano, text)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := script.Run(t.Context(), r.client, nil, at.UnixMilli()).Text(); err != nil || got != at.Format("200601") {
			t.Errorf("%s: %s, %v", text, got, err)
		}
	}
}

// Covers the contract with the control plane, which reads the same example.
func TestEventsFollowTheContract(t *testing.T) {
	raw, err := os.ReadFile(contract + "examples/settled.json")
	if err != nil {
		t.Fatal(err)
	}
	var example map[string]any
	if err := json.Unmarshal(raw, &example); err != nil {
		t.Fatal(err)
	}
	followsTheContract(t, example)

	r := connect(t, time.Minute)
	limited := scopes()
	attempt := priced(limited, 1, 60)
	attempt.Attempt.Alias, attempt.Attempt.DeploymentID, attempt.Attempt.PriceVersion, attempt.Attempt.PolicyVersion = "chat", "d_1", 1, 1
	attempt.Attempt.TraceParent = "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"
	r.finish(t, attempt, 1, 60)
	followsTheContract(t, r.events(t, limited[0].ID)[0])
}

const contract = "../../../contracts/usage/"

func followsTheContract(t *testing.T, event map[string]any) {
	t.Helper()
	compiler := jsonschema.NewCompiler()
	check := func(part string, value any) {
		t.Helper()
		schema, err := compiler.Compile(contract + "usage-event.schema.json" + part)
		if err != nil {
			t.Fatal(err)
		}
		if err := schema.Validate(value); err != nil {
			t.Error(err)
		}
	}
	check("", event)
	for _, part := range []string{"attempt", "result"} {
		text, _ := event[part].(string)
		value, err := jsonschema.UnmarshalJSON(strings.NewReader(text))
		if err != nil {
			t.Fatal(err)
		}
		check("#/$defs/"+part, value)
	}
}

// More use than estimated puts the bucket below zero, and it refills from there.
func TestTokensUsedBeyondTheEstimateArePaidBack(t *testing.T) {
	r := connect(t, time.Minute)
	limited := scopes()
	limited[0].TPM = new(int64(6000)) // 100 per second
	first := request(limited, 1)
	r.must(t, first)
	r.finish(t, first, 6500, 0)
	decision := r.must(t, request(limited, 1))
	if decision.Refused != Tokens || decision.RetryAfter < 4*time.Second || decision.RetryAfter > 5100*time.Millisecond {
		t.Errorf("decision = %+v, want about 5 s", decision)
	}
}

// A tenant is throttled while its requests run. What they give back belongs to
// the old limit, and must not fill the new, smaller bucket again and again.
func TestOldRequestsDoNotRefillANewLimit(t *testing.T) {
	r := connect(t, time.Minute)
	old := scopes()
	old[0].TPM = new(int64(1_000_000))
	var running []Request
	for range 5 {
		running = append(running, request(old, 10_000))
		r.must(t, running[len(running)-1])
	}
	lowered := slices.Clone(old)
	lowered[0].TPM = new(int64(1000))
	admitted := 0
	for _, attempt := range running {
		if r.must(t, request(lowered, 1000)).Refused == "" {
			admitted++
		}
		r.finish(t, attempt, 0, 0)
	}
	if admitted != 1 {
		t.Errorf("%d requests passed a limit for one", admitted)
	}
}

func TestOldRequestsDoNotShrinkANewLimit(t *testing.T) {
	r := connect(t, time.Minute)
	old := scopes()
	old[0].TPM = new(int64(1000))
	first := request(old, 1000)
	r.must(t, first)
	raised := slices.Clone(old)
	raised[0].TPM = new(int64(60_000_000)) // a thousand per millisecond
	time.Sleep(50 * time.Millisecond)
	r.must(t, request(raised, 1))
	r.finish(t, first, 1500, 0)
	if decision := r.must(t, request(raised, 20_000)); decision.Refused != "" {
		t.Errorf("the bucket was cut to the old size: %+v", decision)
	}
}

// The network can deliver the question after the gateway gave up and closed it.
func TestAnAdmissionAfterItsCloseIsRefused(t *testing.T) {
	r := connect(t, time.Minute)
	limited := scopes()
	limited[0].Concurrency = new(int64(1))
	late := request(limited, 1)
	r.end(t, late, nil)
	if decision := r.must(t, late); decision.Refused == "" {
		t.Error("an attempt that was given up was admitted")
	}
	if decision := r.must(t, request(limited, 1)); decision.Refused != "" {
		t.Errorf("the next request = %+v", decision)
	}
}

func TestABucketRefillsWithTime(t *testing.T) {
	r := connect(t, time.Minute)
	limited := scopes()
	limited[2].RPM, limited[2].Burst = new(int64(300)), new(int64(1)) // one each 200 ms
	if decision := r.must(t, request(limited, 1)); decision.Refused != "" {
		t.Fatal(decision)
	}
	refused := r.must(t, request(limited, 1))
	if refused.Refused != Rate || refused.RetryAfter <= 0 || refused.RetryAfter > 200*time.Millisecond {
		t.Fatalf("second = %+v", refused)
	}
	time.Sleep(refused.RetryAfter + 5*time.Millisecond)
	if decision := r.must(t, request(limited, 1)); decision.Refused != "" {
		t.Errorf("after the wait = %+v", decision)
	}
	time.Sleep(500 * time.Millisecond) // time for more than two, but the bucket holds one
	r.must(t, request(limited, 1))
	if decision := r.must(t, request(limited, 1)); decision.Refused != Rate {
		t.Errorf("the bucket holds more than its size: %+v", decision)
	}
}

// Covers FS-13 for concurrency: a gateway that died cannot return its lease.
func TestALeaseEndsByItself(t *testing.T) {
	r := connect(t, 300*time.Millisecond)
	limited := scopes()
	limited[0].Concurrency = new(int64(1))
	r.must(t, request(limited, 1))
	if decision := r.must(t, request(limited, 1)); decision.Refused != Concurrency {
		t.Fatal(decision)
	}
	time.Sleep(350 * time.Millisecond)
	if decision := r.must(t, request(limited, 1)); decision.Refused != "" {
		t.Errorf("decision = %+v", decision)
	}
}

// Covers INV-03.
func TestAMarkerRevokesAtEveryScope(t *testing.T) {
	r := connect(t, time.Minute)
	for i := range 3 {
		limited := scopes()
		marker := "revoked:" + limited[i].Scope + ":" + limited[i].ID
		if err := r.client.Set(t.Context(), marker, 1, time.Minute).Err(); err != nil {
			t.Fatal(err)
		}
		if decision := r.must(t, request(limited, 1)); decision.Refused != Revoked {
			t.Errorf("%s: decision = %+v", limited[i].Scope, decision)
		}
		r.client.Del(t.Context(), marker)
		if decision := r.must(t, request(limited, 1)); decision.Refused != "" {
			t.Errorf("%s restored: decision = %+v", limited[i].Scope, decision)
		}
	}
}

// Numbers beyond 14 digits lose precision when Lua writes them by itself.
func TestLargeLimitsStayExact(t *testing.T) {
	r := connect(t, time.Minute)
	limited := scopes()
	limited[0].TPM = new(int64(1e9))
	first := request(limited, 1)
	r.must(t, first)
	if level := r.client.HGet(t.Context(), "tokens:tenant:"+limited[0].ID, "level").Val(); level != "59999999940000" {
		t.Errorf("level = %s", level)
	}
	huge := request(limited, 1<<62)
	if decision := r.must(t, huge); decision.Refused != Tokens || decision.RetryAfter != 0 {
		t.Errorf("decision = %+v", decision)
	}
}

func TestNothingStaysForever(t *testing.T) {
	r := connect(t, time.Minute)
	limited := scopes()
	for i := range limited {
		limited[i].RPM, limited[i].TPM, limited[i].Concurrency = new(int64(100)), new(int64(1000)), new(int64(10))
	}
	first := request(limited, 10)
	r.must(t, first)
	check := func() {
		for _, key := range append(r.keys(t, limited), "closed:"+first.Attempt.Name()) {
			if ttl := r.client.PTTL(t.Context(), key).Val(); ttl == -1 {
				t.Errorf("%s never ends", key)
			}
		}
	}
	check()
	r.finish(t, first, 20, 0)
	check()
	if n := r.client.Exists(t.Context(), "reservation:"+first.Attempt.Name()).Val(); n != 0 {
		t.Error("the reservation is still there")
	}
}

func TestWithoutRedis(t *testing.T) {
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := "redis://" + closed.Addr().String()
	_ = closed.Close()
	r, err := Connect(address, Options{Insecure: true, Lease: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Admit(t.Context(), request(scopes(), 1)); !errors.Is(err, ErrNotAsked) {
		t.Errorf("error = %v, want ErrNotAsked", err)
	}
}

// A server that takes the question but does not answer may have done the work.
func TestASilentRedisLeavesTheOutcomeOpen(t *testing.T) {
	silent, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = silent.Close() }()
	r, err := Connect("redis://"+silent.Addr().String(), Options{Insecure: true, Lease: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	started := time.Now()
	if _, err := r.Admit(ctx, request(scopes(), 1)); err == nil || errors.Is(err, ErrNotAsked) {
		t.Errorf("error = %v", err)
	}
	if waited := time.Since(started); waited > time.Second {
		t.Errorf("waited %s", waited)
	}
}

// The client library repeats commands by default. An admission would count twice.
func TestALostAnswerIsNotAskedAgain(t *testing.T) {
	server, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = server.Close() }()
	var asked atomic.Int64
	go func() {
		for {
			conn, err := server.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = conn.Close() }()
				buffer := make([]byte, 4096)
				for {
					n, err := conn.Read(buffer)
					if err != nil {
						return
					}
					if strings.Contains(strings.ToLower(string(buffer[:n])), "evalsha") {
						asked.Add(1)
						return // the connection breaks before the answer
					}
					_, _ = conn.Write([]byte("-ERR unknown command\r\n"))
				}
			}()
		}
	}()
	r, err := Connect("redis://"+server.Addr().String(), Options{Insecure: true, Lease: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Admit(t.Context(), request(scopes(), 1)); err == nil || errors.Is(err, ErrNotAsked) {
		t.Errorf("error = %v", err)
	}
	if n := asked.Load(); n != 1 {
		t.Errorf("asked %d times", n)
	}
}

func TestEstimateInput(t *testing.T) {
	for request, want := range map[string]int64{
		"": 0, "a": 1, "abc": 1, "abcd": 2, "AZaz zz": 3, "1234": 4, `{"a":1}`: 7, "@[`{~": 5, "a b\n": 2, "được": 3, "\x7f": 1,
	} {
		if got := EstimateInput([]byte(request)); got != want {
			t.Errorf("EstimateInput(%q) = %d, want %d", request, got, want)
		}
	}
}

func TestConnectRefusesUnsafeAddresses(t *testing.T) {
	for address, insecure := range map[string]bool{
		"redis://redis:6379": false, "http://redis:6379": true, "redis:6379": true, "": true,
		"rediss://:canary-password@redis:6379": false, "rediss://redis:6379?db=x": false, "rediss://redis:6379/1": false,
	} {
		_, err := Connect(address, Options{Insecure: insecure, Lease: time.Minute})
		if err == nil {
			t.Errorf("%q was accepted", address)
		} else if strings.Contains(err.Error(), "canary") {
			t.Errorf("the error quotes a password: %v", err)
		}
	}
	if _, err := Connect("rediss://redis:6379", Options{Lease: time.Minute}); err != nil {
		t.Error(err)
	}
}
