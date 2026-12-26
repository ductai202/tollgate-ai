package server

import (
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"
)

// The numbers of ADR-0015. They are first values, not measured ones.
const (
	fewestCalls     = 10 // before the share of failures means anything
	firstCooldown   = 15 * time.Second
	longestCooldown = 2 * time.Minute
	goodProbes      = 3 // that close a circuit
	fewestRetries   = 10
	retryShare      = 10 // one retry for this many requests

	// probePatience is how long a slow probe keeps others out. Without a limit, one
	// call that hangs would keep a healthy deployment closed for 10 minutes.
	probePatience = 30 * time.Second

	// memory is how long a circuit without a decision is remembered. Without a limit, a
	// fallback that nobody needed since an old outage would start with single calls.
	memory = 5 * time.Minute

	slotLength   = 5 * time.Second
	circuitSlots = 6  // 30 seconds
	budgetSlots  = 12 // one minute
)

// circuits remembers, for each deployment, how its last calls went for this
// gateway. An open circuit keeps requests away from a deployment that fails, and
// the retry budget keeps retries from multiplying the load. See ADR-0015.
type circuits struct {
	logger *slog.Logger
	start  time.Time // slots are counted from here

	mu  sync.Mutex
	all map[string]*circuit // by deployment ID
}

// circuit is closed while until is zero, open before until, and probing after it.
type circuit struct {
	slots  [budgetSlots]slot
	until  time.Time
	opened int // times in a row
	passed int // good probes since it was open

	probe      *permit // the one that keeps others out, or nil
	probeSince time.Time

	// generation grows when the circuit opens or closes. A call that began in an
	// earlier one says nothing about now.
	generation int
}

// slot counts what happened in 5 seconds. A call counts when it starts, an answer and
// a failure when they arrive. late are those whose call is no longer in the window.
type slot struct{ number, calls, answers, failures, late, requests, retries int }

func newCircuits(logger *slog.Logger) *circuits {
	return &circuits{logger: logger, start: time.Now(), all: map[string]*circuit{}}
}

// permit is the right to make one call. It counts as a call from the start, so that
// quick refusals are compared with the slow answers that are still on their way. The
// caller must end it with leave.
type permit struct {
	circuits   *circuits
	circuit    *circuit
	deployment string
	generation int
	slot       int // where the call is counted
	retry      bool
	made       bool // the call was really made
	worked     bool
	failed     bool
	left       bool
}

// wait is how long a deployment should be left alone, or 0.
func (c *circuits) wait(deployment string) time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.of(deployment).wait()
}

func (c *circuits) of(deployment string) *circuit {
	k := c.all[deployment]
	if k == nil {
		k = &circuit{}
		c.all[deployment] = k
	}
	// Nobody needed the deployment for a while, so what it did then says little now.
	if k.outdated() {
		k.close()
	}
	return k
}

func (k *circuit) outdated() bool { return !k.until.IsZero() && time.Since(k.until) > memory }

func (k *circuit) wait() time.Duration {
	switch left := time.Until(k.until); {
	case k.until.IsZero():
		return 0
	case left > 0:
		return left
	case k.probe != nil && time.Since(k.probeSince) < probePatience:
		return time.Second // the probe can end at any moment
	}
	return 0
}

// enter asks for one call. Without a permit, wait is the time until the circuit
// lets a call through, or 0 if only the retry budget is used up.
func (c *circuits) enter(deployment string, retry bool) (p *permit, wait time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	k := c.of(deployment)
	if wait := k.wait(); wait > 0 {
		return nil, wait
	}
	if lately := c.sum(k, budgetSlots); retry && lately.retries >= max(fewestRetries, lately.requests/retryShare) {
		return nil, 0
	}
	now := c.now(k)
	now.calls++
	now.count(retry, 1)
	p = &permit{circuits: c, circuit: k, deployment: deployment, generation: k.generation, slot: now.number, retry: retry}
	if !k.until.IsZero() {
		k.probe, k.probeSince = p, time.Now()
	}
	return p, 0
}

func (s *slot) count(retry bool, n int) {
	if retry {
		s.retries += n
	} else {
		s.requests += n
	}
}

func (c *circuits) now(k *circuit) *slot {
	number := int(time.Since(c.start)/slotLength) + 1 // 0 is an unused slot
	s := &k.slots[number%budgetSlots]
	if s.number != number {
		*s = slot{number: number}
	}
	return s
}

// sum adds the last slots, with the current one.
func (c *circuits) sum(k *circuit, slots int) slot {
	total, current := slot{}, c.now(k).number
	for _, s := range k.slots {
		if s.number > current-slots {
			total.calls += s.calls
			total.answers += s.answers
			total.failures += s.failures
			total.late += s.late
			total.requests += s.requests
			total.retries += s.retries
		}
	}
	return total
}

// sent says that the call is really made now.
func (p *permit) sent() {
	p.circuits.mu.Lock()
	defer p.circuits.mu.Unlock()
	p.made = true
}

// late says that the call began before the window.
func (p *permit) late(now *slot) bool { return p.slot <= now.number-circuitSlots }

// good says that the deployment works: it gave its first output, or a whole answer.
// The next probe need not wait for the end of a long stream.
func (p *permit) good() {
	c, k := p.circuits, p.circuit
	c.mu.Lock()
	closed := false
	if !p.worked && p.generation == k.generation {
		p.worked = true
		now := c.now(k)
		now.answers++
		if p.late(now) {
			now.late++
		}
		if !k.until.IsZero() {
			p.makeRoom()
			k.passed++
			closed = k.passed == goodProbes
		}
		if closed {
			k.close()
		}
	}
	c.mu.Unlock()
	if closed { // a slow log must not hold the lock
		c.logger.Info("circuit closed", "deployment", p.deployment)
	}
}

// bad says that the call failed. A stream can break after it was good. hopeless
// means that no other call can work either.
func (p *permit) bad(hopeless bool) {
	c, k := p.circuits, p.circuit
	c.mu.Lock()
	if p.failed || p.generation != k.generation {
		c.mu.Unlock()
		return
	}
	p.failed = true
	now := c.now(k)
	now.failures++
	late := p.late(now)
	if late {
		now.late++
	}
	lately := c.sum(k, circuitSlots)
	calls := lately.calls + lately.late
	if late {
		// It took longer than the window, so the window is full of calls that nobody knows
		// anything about yet. They would hide a provider that has gone silent.
		calls = lately.answers + lately.failures
	}
	if !hopeless && k.until.IsZero() && (calls < fewestCalls || 2*lately.failures < calls) {
		c.mu.Unlock()
		return
	}
	cooldown := min(firstCooldown<<min(k.opened, 10), longestCooldown)
	cooldown += time.Duration((rand.Float64() - 0.5) * 0.4 * float64(cooldown)) //nolint:gosec // it only spreads load
	k.until = time.Now().Add(cooldown)
	k.opened++
	k.restart()
	c.mu.Unlock()
	c.logger.Warn("circuit opened", "deployment", p.deployment, "for_ms", cooldown.Milliseconds(),
		"calls", calls, "failures", lately.failures, "account_refused", hopeless)
}

func (k *circuit) close() {
	k.until, k.opened = time.Time{}, 0
	k.restart()
}

// restart begins a new generation, and forgets the old results.
func (k *circuit) restart() {
	k.generation++
	k.passed, k.probe = 0, nil
	for i := range k.slots {
		s := &k.slots[i]
		s.calls, s.answers, s.failures, s.late = 0, 0, 0, 0
	}
}

func (p *permit) makeRoom() {
	if p.circuit.probe == p {
		p.circuit.probe = nil
	}
}

// leave ends the permit, whatever happened, once or more. A call that says nothing
// about the deployment, for example because the client left, no longer counts. One
// that was never made, because a limit refused it, also gives back its place in the
// retry budget.
func (p *permit) leave() {
	if p == nil {
		return
	}
	c, k := p.circuits, p.circuit
	c.mu.Lock()
	defer c.mu.Unlock()
	if p.left {
		return
	}
	p.left = true
	p.makeRoom()
	s := &k.slots[p.slot%budgetSlots]
	if s.number == p.slot {
		if !p.worked && !p.failed && p.generation == k.generation {
			s.calls--
		}
		if !p.made {
			s.count(p.retry, -1)
		}
	}
}
