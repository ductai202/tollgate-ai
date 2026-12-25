package server

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/ductai202/tollgate-ai/gateway/internal/admission"
	"github.com/ductai202/tollgate-ai/gateway/internal/api"
	"github.com/ductai202/tollgate-ai/gateway/internal/policy"
)

// keepEstimate closes a reservation whose real use is unknown. It is counted in full.
const keepEstimate = -1

// admit asks the counters whether the request may start. Nothing may be sent to
// a provider before it returns nil.
func (ex *exchange) admit(key *policy.Key, tokens int64) *api.Error {
	gate := ex.server.gate
	if gate == nil {
		return nil
	}
	const firstAttempt = ":1"
	request := admission.Request{ID: ex.requestID + firstAttempt, Scopes: ex.snapshot.LimitsFor(key), Tokens: tokens}
	ctx, cancel := context.WithTimeout(ex.r.Context(), ex.server.config.AdmissionTimeout)
	defer cancel()
	decision, err := gate.Admit(ctx, request)
	if err != nil {
		ex.detail = err.Error()
		if !errors.Is(err, admission.ErrNotAsked) {
			ex.server.settle(ex.server.doubtful, request, 0) // the answer may have been lost after the reservation was made
		}
		return errAdmissionUnavailable()
	}
	if decision.Refused != "" {
		return errLimit(decision)
	}
	ex.reserved = &request
	return nil
}

// settle closes the reservation after the client has its answer. The next
// request on the same connection waits for it, so it finds the lease returned.
func (ex *exchange) settle() {
	if ex.reserved == nil {
		return
	}
	used := int64(keepEstimate)
	switch {
	case ex.unexecuted:
		used = 0
	case ex.usage != nil:
		used = ex.usage.PromptTokens + ex.usage.CompletionTokens
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ex.r.Context()), ex.server.config.AdmissionTimeout)
	defer cancel()
	if err := ex.server.gate.Close(ctx, *ex.reserved, used); err != nil {
		ex.server.settle(ex.server.settling, *ex.reserved, used)
	}
}

// settle tries again in the background, for a limited time. Closing twice is
// harmless. A reservation that is never closed stays counted until its lease ends.
func (s *Server) settle(places chan struct{}, request admission.Request, used int64) {
	select {
	case places <- struct{}{}:
	default: // an outage must not collect goroutines without limit
		s.logger.Error("reservation not closed", "reservation", request.ID, "detail", "too many are waiting")
		return
	}
	s.unsettled.Go(func() {
		defer func() { <-places }()
		started := time.Now()
		for wait := 100 * time.Millisecond; ; wait = min(2*wait, 5*time.Second) {
			last := false
			select {
			case <-s.life.Done():
				last = true
			case <-time.After(wait):
			}
			ctx, cancel := context.WithTimeout(context.Background(), s.config.AdmissionTimeout)
			err := s.gate.Close(ctx, request, used)
			cancel()
			if err == nil {
				return
			}
			if last || time.Since(started) > s.config.SettleTimeout {
				s.logger.Error("reservation not closed", "reservation", request.ID, "detail", err.Error())
				return
			}
		}
	})
}

// refusedBeforeWork reports whether an error status means that the provider did
// not run the request. After any other 5xx it may have.
func refusedBeforeWork(status int) bool {
	const overloaded = 529 // Anthropic
	return status < http.StatusInternalServerError || status == http.StatusServiceUnavailable || status == overloaded
}
