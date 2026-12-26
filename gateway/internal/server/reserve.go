package server

import (
	"context"
	"errors"
	"net/http"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/ductai202/tollgate-ai/gateway/internal/admission"
	"github.com/ductai202/tollgate-ai/gateway/internal/api"
)

// admit asks the counters whether the attempt may start. Nothing may be sent to
// a provider before it returns nil.
func (ex *exchange) admit(at *attempt) *api.Error {
	gate := ex.server.gate
	if gate == nil {
		return nil
	}
	key, price := ex.plan.key, at.deployment.Price
	input, output := admission.EstimateInput(at.call.Body), ex.maxOutput()
	request := admission.Request{
		Attempt: admission.Attempt{
			RequestID: ex.requestID, Number: at.number, TenantID: key.TenantID, ProjectID: key.ProjectID, KeyID: key.ID,
			Alias: ex.decision.Alias.Name, DeploymentID: at.deployment.ID, PriceVersion: price.Version, PolicyVersion: ex.snapshot.Version,
			InputTokens: input, OutputTokens: output, TraceParent: ex.traceParent(),
		},
		Scopes: ex.snapshot.LimitsFor(key),
		Cost:   price.Cost(input, output),
	}
	ctx, cancel := context.WithTimeout(ex.r.Context(), ex.server.config.AdmissionTimeout)
	defer cancel()
	ctx, span := ex.server.tracer.Start(ctx, "admission", trace.WithAttributes(attribute.Int("tollgate.attempt", at.number)))
	defer span.End()
	started := time.Now()
	decision, err := gate.Admit(ctx, request)
	left := ex.r.Context().Err() != nil // then an error says nothing about Redis
	if !left {
		ex.server.metrics.asked(ctx, "admit", started, err)
	}
	refuse := func(reason string) {
		span.SetAttributes(attribute.String("tollgate.refused", reason))
		ex.server.metrics.refused.Add(ctx, 1, metric.WithAttributes(attribute.String("reason", reason)))
	}
	if err != nil {
		if !left {
			refuse("unavailable")
		}
		ex.note(err.Error())
		if !errors.Is(err, admission.ErrNotAsked) {
			ex.server.settle(ex.server.doubtful, request, nil) // the answer may have been lost after the reservation was made
		}
		return errAdmissionUnavailable()
	}
	if decision.Refused != "" {
		refuse(string(decision.Refused))
		return errLimit(decision)
	}
	at.reserved = &request
	return nil
}

// maxOutput is the longest answer that is paid for, in tokens.
func (ex *exchange) maxOutput() int64 {
	return ex.plan.request.MaxOutput(ex.decision.Alias.DefaultMaxOutputTokens)
}

// settle closes the reservation of the last attempt, once. At the end of a request
// the client has its answer already. The next request on the same connection waits
// for it, so it finds the lease returned.
func (ex *exchange) settle() {
	at := ex.current()
	if at.reserved == nil || at.closed {
		return
	}
	at.closed = true
	result := at.result()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ex.r.Context()), ex.server.config.AdmissionTimeout)
	defer cancel()
	ctx, span := ex.server.tracer.Start(ctx, "settlement", trace.WithAttributes(attribute.Int("tollgate.attempt", at.number)))
	defer span.End()
	ex.countCharge(at, result)
	if err := ex.server.close(ctx, *at.reserved, result); err != nil {
		span.SetStatus(codes.Error, "will be tried again")
		ex.server.settle(ex.server.settling, *at.reserved, result)
	}
}

func (s *Server) close(ctx context.Context, request admission.Request, result *admission.Result) error {
	started := time.Now()
	err := s.gate.Close(ctx, request, result)
	s.metrics.asked(ctx, "close", started, err)
	return err
}

// result says what to charge, or nil if the provider did nothing. Without the
// provider's numbers it charges the estimate in full.
func (at *attempt) result() *admission.Result {
	if at.unexecuted {
		return nil
	}
	estimate := at.reserved.Attempt
	result := &admission.Result{
		Kind: admission.UncertainHold, Basis: admission.Estimated, Outcome: at.outcome,
		InputTokens: estimate.InputTokens, OutputTokens: estimate.OutputTokens, Cost: at.reserved.Cost,
	}
	if at.outcome == outcomeCompleted {
		result.Kind = admission.Settlement
	}
	if input, output, ok := at.usage.Counts(); ok {
		result.Kind, result.Basis = admission.Settlement, admission.ProviderReported
		result.InputTokens, result.OutputTokens = min(input, admission.MostTokens), min(output, admission.MostTokens)
		result.Cost = at.deployment.Price.Cost(result.InputTokens, result.OutputTokens)
	}
	return result
}

// settle tries again in the background, for a limited time. Closing twice is
// harmless. A reservation that is never closed keeps its place until its lease ends,
// and its cost until the month does.
func (s *Server) settle(places chan struct{}, request admission.Request, result *admission.Result) {
	select {
	case places <- struct{}{}:
	default: // an outage must not collect goroutines without limit
		s.logger.Error("reservation not closed", "reservation", request.Attempt.Name(), "detail", "too many are waiting")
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
			err := s.close(ctx, request, result)
			cancel()
			if err == nil {
				return
			}
			if last || time.Since(started) > s.config.SettleTimeout {
				s.logger.Error("reservation not closed", "reservation", request.Attempt.Name(), "detail", err.Error())
				return
			}
		}
	})
}

// refusedBeforeWork reports whether an error status means that the provider did
// not run the request. After any other 5xx, a timeout, or a strange 2xx it may have.
func refusedBeforeWork(status int) bool {
	const overloaded = 529 // Anthropic
	switch status {
	case http.StatusRequestTimeout:
		return false
	case http.StatusServiceUnavailable, overloaded:
		return true
	}
	return status >= http.StatusMultipleChoices && status < http.StatusInternalServerError
}
