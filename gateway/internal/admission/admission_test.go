package admission

import (
	"context"
	"errors"
	"maps"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ductai202/tollgate-ai/gateway/internal/policy"
	"github.com/ductai202/tollgate-ai/gateway/internal/redistest"
)

func connect(t *testing.T, lease time.Duration) *Redis {
	t.Helper()
	r, err := Connect(redistest.Address(t), true, nil, lease)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Disconnect() })
	return r
}

// scopes returns a tenant, a project, and a key that no other test uses.
func scopes() []policy.Limit {
	return []policy.Limit{
		{Scope: "tenant", ID: redistest.ID("t")}, {Scope: "project", ID: redistest.ID("p")}, {Scope: "key", ID: redistest.ID("k")},
	}
}

func request(scopes []policy.Limit, tokens int64) Request {
	return Request{ID: redistest.ID("req"), Scopes: scopes, Tokens: tokens}
}

func (r *Redis) must(t *testing.T, request Request) Decision {
	t.Helper()
	decision, err := r.Admit(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	return decision
}

func (r *Redis) finish(t *testing.T, request Request, used int64) {
	t.Helper()
	if err := r.Close(t.Context(), request, used); err != nil {
		t.Fatal(err)
	}
}

// content returns everything stored for the scopes.
func (r *Redis) content(t *testing.T, scopes []policy.Limit) map[string]string {
	t.Helper()
	all := map[string]string{}
	keys, _ := arguments(Request{Scopes: scopes}, 0, 0)
	for _, key := range keys[1:] {
		if dump, err := r.client.Dump(t.Context(), key).Result(); err == nil {
			all[key] = dump
		}
	}
	return all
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
							asked := request(limited, 100)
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
	} {
		t.Run(name, func(t *testing.T) {
			limited := scopes()
			for i := range limited {
				limited[i].RPM, limited[i].TPM, limited[i].Concurrency = new(int64(100)), new(int64(10000)), new(int64(10))
			}
			if decision := r.must(t, request(limited, 1)); decision.Refused != "" {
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
			if n := r.client.Exists(t.Context(), "reservation:"+refused.ID).Val(); n != 0 {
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
		"unknown":           {-1, Tokens},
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
			r.finish(t, first, test.used)
			once := r.content(t, limited)
			r.finish(t, first, 0) // again, with another number
			if !maps.Equal(once, r.content(t, limited)) {
				t.Error("closing twice changed the counters twice")
			}
			if decision := r.must(t, request(limited, 700)); decision.Refused != test.next {
				t.Errorf("next = %+v, want %q", decision, test.next)
			}
		})
	}
}

func TestClosingWithoutAReservationChangesNothing(t *testing.T) {
	r := connect(t, time.Minute)
	limited := scopes()
	limited[0].TPM = new(int64(1000))
	r.finish(t, request(limited, 500), 900)
	if content := r.content(t, limited); len(content) != 0 {
		t.Errorf("%d counters exist", len(content))
	}
}

// More use than estimated puts the bucket below zero, and it refills from there.
func TestTokensUsedBeyondTheEstimateArePaidBack(t *testing.T) {
	r := connect(t, time.Minute)
	limited := scopes()
	limited[0].TPM = new(int64(6000)) // 100 per second
	first := request(limited, 1)
	r.must(t, first)
	r.finish(t, first, 6500)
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
		r.finish(t, attempt, 0)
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
	r.finish(t, first, 1500)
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
	r.finish(t, late, 0)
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
		keys, _ := arguments(first, 0, 0)
		for _, key := range keys {
			if ttl := r.client.PTTL(t.Context(), key).Val(); ttl == -1 {
				t.Errorf("%s never ends", key)
			}
		}
	}
	check()
	r.finish(t, first, 20)
	check()
}

func TestWithoutRedis(t *testing.T) {
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := "redis://" + closed.Addr().String()
	_ = closed.Close()
	r, err := Connect(address, true, nil, time.Minute)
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
	r, err := Connect("redis://"+silent.Addr().String(), true, nil, time.Minute)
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
	r, err := Connect("redis://"+server.Addr().String(), true, nil, time.Minute)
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

func TestEstimate(t *testing.T) {
	for _, test := range []struct {
		bytes        int
		output, want int64
	}{{0, 5, 5}, {1, 0, 1}, {3, 0, 1}, {4, 0, 2}, {300, 50, 150}, {3, 1 << 62, 1 + mostTokens}} {
		if got := Estimate(test.bytes, test.output); got != test.want {
			t.Errorf("Estimate(%d, %d) = %d, want %d", test.bytes, test.output, got, test.want)
		}
	}
}

func TestConnectRefusesUnsafeAddresses(t *testing.T) {
	for address, insecure := range map[string]bool{
		"redis://redis:6379": false, "http://redis:6379": true, "redis:6379": true, "": true,
		"rediss://:canary-password@redis:6379": false, "rediss://redis:6379?db=x": false, "rediss://redis:6379/1": false,
	} {
		_, err := Connect(address, insecure, nil, time.Minute)
		if err == nil {
			t.Errorf("%q was accepted", address)
		} else if strings.Contains(err.Error(), "canary") {
			t.Errorf("the error quotes a password: %v", err)
		}
	}
	if _, err := Connect("rediss://redis:6379", false, nil, time.Minute); err != nil {
		t.Error(err)
	}
}
