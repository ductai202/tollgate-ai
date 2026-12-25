package policy

import (
	"sync/atomic"
	"time"
)

// How long policy may be used after the control plane last confirmed it. The
// limits are described in docs/architecture.
const (
	FreshFor = 30 * time.Second
	ServeFor = 15 * time.Minute
)

// Freshness tells how far the policy in force can be trusted.
type Freshness string

// Every state except Missing and Expired serves traffic.
const (
	Missing Freshness = "missing" // nothing was ever loaded
	Fresh   Freshness = "fresh"
	Stale   Freshness = "stale"
	Expired Freshness = "expired"
)

// Store holds the snapshot in force. Any number of requests may read it while
// one writer replaces it. The zero value holds nothing.
type Store struct {
	current atomic.Pointer[confirmed]
}

type confirmed struct {
	snapshot *Snapshot
	at       time.Time // zero means that it never ages
}

// Fixed returns a store whose snapshot never ages, for policy read from a file.
func Fixed(snapshot *Snapshot) *Store {
	s := &Store{}
	s.current.Store(&confirmed{snapshot: snapshot})
	return s
}

// Confirm puts a snapshot in force, or renews the one that is. at is the moment
// when the control plane was asked, not when it answered.
func (s *Store) Confirm(snapshot *Snapshot, at time.Time) {
	s.current.Store(&confirmed{snapshot: snapshot, at: at})
}

// Current returns the snapshot to use for a new request, or nil if none may be
// used. A request must call this once and keep the result until it ends.
func (s *Store) Current() *Snapshot {
	snapshot, freshness, _ := s.Status()
	if freshness == Expired {
		return nil
	}
	return snapshot
}

// Status returns the last accepted snapshot even if it has expired, how far it
// can be trusted, and the time since it was confirmed.
func (s *Store) Status() (*Snapshot, Freshness, time.Duration) {
	held := s.current.Load()
	if held == nil {
		return nil, Missing, 0
	}
	if held.at.IsZero() {
		return held.snapshot, Fresh, 0
	}
	// The first clock stops while the machine sleeps, and the second can be set back.
	age := max(time.Since(held.at), time.Now().Round(0).Sub(held.at.Round(0)))
	switch {
	case age > ServeFor:
		return held.snapshot, Expired, age
	case age > FreshFor:
		return held.snapshot, Stale, age
	default:
		return held.snapshot, Fresh, age
	}
}
