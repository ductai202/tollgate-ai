package server

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/ductai202/tollgate-ai/gateway/internal/admission"
	"github.com/ductai202/tollgate-ai/gateway/internal/api"
	"github.com/ductai202/tollgate-ai/gateway/internal/policy"
	"github.com/ductai202/tollgate-ai/gateway/internal/provider"
)

// longestWait is the longest wait before another attempt. The client can wait longer by itself.
const longestWait = 10 * time.Second

// attempt is one call of a provider for a request.
type attempt struct {
	number     int
	deployment *policy.Deployment
	adapter    provider.Adapter
	call       *provider.Call
	credential string // of the provider. It is never recorded

	outcome        string
	providerStatus int
	unexecuted     bool               // the provider surely did not run the request
	measured       bool               // the answer was timed
	clientSlow     bool               // it did not take a part of the answer at once, so the provider had to wait
	usage          *api.Usage         // what the provider reported at the end
	reserved       *admission.Request // nil without limits
	closed         bool               // the reservation has its result
}

// scope says where a failed request may be sent again.
type scope int

const (
	nowhere scope = iota
	elsewhere
	anywhere
)

// failure is an attempt that did not give the client a complete answer.
type failure struct {
	outcome   string
	err       *api.Error // for the client, or nil if nobody is left to tell
	again     scope
	hopeless  bool // the account cannot make any call
	uncertain bool // the provider may have done the work. Only the alias can allow a repeat
}

// run calls providers until one answers, or nothing more may be tried. An attempt
// has ended, and its reservation is closed, before the next one is admitted.
func (ex *exchange) run(ctx context.Context) {
	uncertain := false
	for {
		failed := ex.try(ctx, ex.current())
		if failed == nil {
			return
		}
		uncertain = uncertain || failed.uncertain
		if ended := ex.prepareNext(ctx, failed); ended != nil {
			ex.outcome = ended.outcome
			if ended.err != nil {
				// If the client repeated the request, an earlier attempt could be paid twice.
				ended.err.NoRetry = ended.err.NoRetry || uncertain
				ex.fail(ended.outcome, ended.err)
			}
			return
		}
	}
}

// try makes one attempt, in its own span.
func (ex *exchange) try(ctx context.Context, at *attempt) *failure {
	ctx, span := ex.server.tracer.Start(ctx, "provider.call", trace.WithSpanKind(trace.SpanKindClient), trace.WithAttributes(
		attribute.Int("tollgate.attempt", at.number),
		attribute.String("tollgate.deployment", at.deployment.ID),
		attribute.String("tollgate.region", at.deployment.Region),
	))
	ex.permit.sent()
	var failed *failure
	started := time.Now()
	defer func() {
		span.SetAttributes(attribute.Int("tollgate.provider_status", at.providerStatus))
		if at.outcome != outcomeCompleted {
			span.SetStatus(codes.Error, at.outcome)
		}
		span.End()
		took := time.Since(started)
		ex.countCall(at, took)
		if !at.measured {
			ex.learnFailure(at, took)
		}
		switch {
		case at.outcome == outcomeCompleted:
			ex.permit.good()
		case failed != nil && failed.hopeless:
			ex.permit.bad(true)
		case at.isFailure():
			ex.permit.bad(false)
		}
		ex.permit.leave()
	}()
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	if ex.stream {
		failed = ex.relayStream(ctx, cancel, at)
	} else {
		failed = ex.relay(ctx, at)
	}
	at.outcome = outcomeCompleted
	if failed != nil {
		at.outcome = failed.outcome
	}
	return failed
}

// isFailure reports whether the circuit should know. A bad request, a client that
// leaves, the deadline, and a shutdown are not the fault of the deployment.
func (at *attempt) isFailure() bool {
	if at.outcome != outcomeProviderError {
		return at.outcome == outcomePartial && !at.clientSlow
	}
	switch status := at.providerStatus; status {
	case 0, http.StatusOK, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusTooManyRequests:
		return true // 0 is no answer at all, and 200 one that broke
	default:
		return status >= http.StatusInternalServerError
	}
}

// enter asks the circuit and the retry budget for one call of the deployment. It
// returns why the call may not be made, or nothing.
func (ex *exchange) enter(d *policy.Deployment) (refused string, wait time.Duration) {
	ex.permit, wait = ex.server.circuits.enter(d.ID, ex.current() != nil)
	switch {
	case ex.permit != nil:
		return "", 0
	case wait > 0:
		return string(policy.RuleCircuit), wait
	default:
		return noRetryBudget, 0
	}
}

// prepareNext gets the next attempt ready, or returns how the request ends.
func (ex *exchange) prepareNext(ctx context.Context, failed *failure) *failure {
	last := ex.current()
	if failed.uncertain && !ex.decision.Alias.RetryUncertain || failed.again == nowhere || last.number >= ex.server.config.MaxAttempts {
		return failed
	}
	next, wait := ex.plan.next(ex), time.Duration(0)
	if next == nil {
		if failed.again != anywhere || ex.server.circuits.wait(last.deployment.ID) > 0 {
			return failed
		}
		next = &attempt{deployment: last.deployment, adapter: last.adapter, call: last.call, credential: last.credential}
		ex.plan.repeats++
		wait = backoff(ex.plan.repeats, failed.err.RetryAfter)
	}
	if end, ok := ctx.Deadline(); wait > longestWait || ok && time.Until(end) < wait {
		return failed
	}
	ex.settle()
	if ended := ex.pause(ctx, wait, failed); ended != nil {
		return ended
	}
	if next.deployment == last.deployment { // plan.next has asked for any other
		if refused, _ := ex.enter(next.deployment); refused != "" {
			ex.note("not repeated: " + refused)
			return failed
		}
	}
	next.number = last.number + 1
	if refused := ex.admit(next); refused != nil {
		if ex.r.Context().Err() != nil {
			return &failure{outcome: outcomeCancelled}
		}
		ex.note(fmt.Sprintf("attempt %d was not admitted: %s", next.number, refused.Code))
		return failed
	}
	ex.begin(next)
	return nil
}

// backoff is the wait before the same deployment is called again: random, so that
// many clients do not return together, and never less than the provider asked for.
func backoff(repeat int, atLeast time.Duration) time.Duration {
	most := 200 * time.Millisecond << (repeat - 1)
	return max(rand.N(most), atLeast) //nolint:gosec // it only spreads load
}

// pause waits, while the client of a stream still gets its keep-alive comments. It
// returns how the request ends if it must not go on.
func (ex *exchange) pause(ctx context.Context, wait time.Duration, failed *failure) *failure {
	defer ex.waitedSince(time.Now())
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		select {
		case <-timer.C:
			if ctx.Err() == nil {
				return nil
			}
		case <-ex.quiet():
			if err := ex.sendEvent(keepAlive); err != nil {
				return &failure{outcome: ex.writeFailure(err)}
			}
		case <-ctx.Done():
			if ex.r.Context().Err() != nil {
				return &failure{outcome: outcomeCancelled}
			}
			return failed
		}
	}
}

// afterStatus says what an error status of a provider allows.
func afterStatus(status int, apiErr *api.Error, outOfFunds bool) *failure {
	failed := &failure{outcome: outcomeProviderError, err: apiErr}
	switch {
	case outOfFunds || status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusNotFound:
		failed.again = elsewhere // the gateway chose the account and the model, so another one can work
	case status == http.StatusTooManyRequests || status >= http.StatusInternalServerError:
		failed.again = anywhere
		if apiErr.NoRetry { // the provider says that a repeat cannot help
			failed.again = elsewhere
		}
	}
	return failed
}

// broken is an attempt whose result nobody knows.
func broken(apiErr *api.Error) *failure {
	return &failure{outcome: outcomeProviderError, err: apiErr, again: anywhere, uncertain: true}
}

// plan is what a request needs to start another attempt.
type plan struct {
	key     *policy.Key
	request *api.ChatRequest
	view    policy.View
	index   int // of the next candidate of the decision
	repeats int // attempts at a deployment that was tried before

	refused *api.Error // why the first skipped deployment could not take the request
}

// next returns an attempt at the best deployment that was not tried yet, or nil.
func (p *plan) next(ex *exchange) *attempt {
	for ; p.index < len(ex.decision.Candidates); p.index++ {
		candidate := &ex.decision.Candidates[p.index]
		if candidate.Refused != "" {
			continue
		}
		at := p.encode(ex, candidate)
		if at == nil {
			continue
		}
		if at.deployment.NeedsCredential() {
			var err error
			if at.credential, err = ex.server.credentials(at.deployment.CredentialRef); err != nil { // removed since the decision
				candidate.Refused = string(policy.RuleGateway)
				p.view[at.deployment.ID] = policy.Health{Off: err.Error()}
				continue
			}
		}
		if refused, wait := ex.enter(at.deployment); refused != "" { // the health has changed, or this is a retry
			candidate.Refused = refused
			p.view[at.deployment.ID] = policy.Health{Wait: wait}
			continue
		}
		p.index++
		return at
	}
	return nil
}

// encode translates the request, or marks the candidate. A provider's API can have
// no form for a request, although no capability says so.
func (p *plan) encode(ex *exchange, candidate *policy.Candidate) *attempt {
	d := candidate.Deployment
	at := &attempt{deployment: d, adapter: provider.For(d.Provider)}
	call, apiErr := at.adapter.Encode(p.request, d.UpstreamModel, ex.decision.Alias.DefaultMaxOutputTokens)
	if apiErr != nil {
		candidate.Refused = notExpressible
		if p.refused == nil {
			p.refused = apiErr
		}
		return nil
	}
	at.call = call
	return at
}

// current is the last attempt, or nil before the first.
func (ex *exchange) current() *attempt {
	if len(ex.attempts) == 0 {
		return nil
	}
	return ex.attempts[len(ex.attempts)-1]
}

func (ex *exchange) begin(at *attempt) {
	if last := ex.current(); last != nil {
		last.call = nil // it can be large
	}
	at.outcome = "panic" // replaced on every normal path
	ex.attempts = append(ex.attempts, at)
	if ex.committed {
		return // the headers are gone
	}
	if at.call.Warning != "" {
		ex.w.Header().Set("X-Tollgate-Warning", at.call.Warning)
	} else {
		ex.w.Header().Del("X-Tollgate-Warning")
	}
}

// note adds a reason to the log line. It is for operators only.
func (ex *exchange) note(reason string) {
	if ex.detail != "" {
		ex.detail += "; "
	}
	ex.detail += reason
}

// quiet fires when the client of a stream has heard nothing for a while.
func (ex *exchange) quiet() <-chan time.Time {
	if ex.silence == nil {
		return nil
	}
	return ex.silence.C
}

// abort explains a call that broke. sent reports whether the provider may have
// received the request, and output whether the client has a part of the answer.
func (ex *exchange) abort(ctx context.Context, at *attempt, err error, sent, output bool) *failure {
	at.unexecuted = !sent
	switch cause := context.Cause(ctx); {
	case errors.Is(cause, errDeadline):
		return &failure{outcome: outcomeDeadline, err: errDeadlineExceeded(), uncertain: sent}
	case errors.Is(cause, errShutdown):
		return &failure{outcome: outcomeShutdown, err: unfinished(ex.committed), uncertain: sent}
	case ex.r.Context().Err() != nil:
		return &failure{outcome: outcomeCancelled}
	case errors.Is(cause, errProviderIdle):
		ex.note(cause.Error())
	default:
		if transport := transportError(err); transport != "" {
			ex.note(transport)
		}
	}
	switch {
	case output:
		return &failure{outcome: outcomePartial, err: errInterrupted()}
	case !sent:
		return &failure{outcome: outcomeProviderError, err: errProvider("The provider could not be reached.", false), again: anywhere}
	default:
		return broken(errUnknownOutcome())
	}
}
