package server

import (
	"context"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/ductai202/tollgate-ai/gateway/internal/admission"
	"github.com/ductai202/tollgate-ai/gateway/internal/policy"
)

// metrics counts and measures what the gateway does. Every label has few possible
// values: they come from constants, or from the policy in force. A tenant, a key, a
// request, or text of a client is never a label. See ADR-0016.
type metrics struct {
	requests, calls, tokens, cost, refused   metric.Int64Counter
	active                                   metric.Int64UpDownCounter
	duration, overhead, firstOutput, answers metric.Float64Histogram
	redis, ratio                             metric.Float64Histogram
}

// Labels.
const (
	labelAlias      = attribute.Key("alias")
	labelDeployment = attribute.Key("deployment")
	labelStream     = attribute.Key("stream")
	labelOutcome    = attribute.Key("outcome")
	labelBasis      = attribute.Key("basis")
)

// How an attempt came to be.
const (
	kindFirst    = "first"
	kindRetry    = "retry"    // at a deployment that was tried before
	kindFallback = "fallback" // at another one
)

// refusedUnavailable is the reason when Redis gave no answer.
const refusedUnavailable = "unavailable"

func (m *metrics) refusal(ctx context.Context, reason string, count int64) {
	m.refused.Add(ctx, count, metric.WithAttributes(attribute.String("reason", reason)))
}

// newMetrics creates the instruments, and lets the gauges read the server's state
// each time that metrics are sent.
func newMetrics(meters metric.MeterProvider, s *Server) *metrics {
	meter := meters.Meter("github.com/ductai202/tollgate-ai/gateway")
	seconds := func(name, description string, buckets ...float64) metric.Float64Histogram {
		return must(meter.Float64Histogram(name, metric.WithUnit("s"), metric.WithDescription(description), metric.WithExplicitBucketBoundaries(buckets...)))
	}
	counter := func(name, unit, description string) metric.Int64Counter {
		return must(meter.Int64Counter(name, metric.WithUnit(unit), metric.WithDescription(description)))
	}
	whole := []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30, 60, 120, 300, 600}
	m := &metrics{
		requests:    counter("tollgate.requests", "{request}", "Finished chat requests"),
		calls:       counter("tollgate.provider.calls", "{call}", "Finished calls of a provider"),
		tokens:      counter("tollgate.tokens", "{token}", "Tokens that were charged"),
		cost:        counter("tollgate.cost.micro_usd", "{micro_usd}", "Money that was charged, in millionths of a dollar"),
		refused:     counter("tollgate.admissions.refused", "{admission}", "Attempts that a limit stopped"),
		active:      must(meter.Int64UpDownCounter("tollgate.requests.active", metric.WithUnit("{request}"), metric.WithDescription("Chat requests that are running"))),
		duration:    seconds("tollgate.request.duration", "Whole chat request", whole...),
		answers:     seconds("tollgate.provider.duration", "Whole call of a provider", whole...),
		firstOutput: seconds("tollgate.first_output", "From the call of the provider to the first output of a stream", whole...),
		overhead:    seconds("tollgate.overhead", "Time that the gateway adds", .0005, .001, .002, .003, .005, .0075, .01, .015, .025, .05, .1, .25, 1),
		redis:       seconds("tollgate.redis.duration", "Questions to the counters", .0002, .0005, .001, .002, .005, .01, .025, .05, .1, .25, 1),
		ratio: must(meter.Float64Histogram("tollgate.cost.ratio", metric.WithDescription("Real cost divided by the estimate"),
			metric.WithExplicitBucketBoundaries(.01, .05, .1, .25, .5, .75, 1, 1.25, 2, 5))),
	}
	// Prometheus sees no increase in a counter that begins with its first events.
	for _, reason := range append([]admission.Reason{refusedUnavailable}, admission.Reasons...) {
		m.refusal(context.Background(), string(reason), 0)
	}
	must(meter.Int64ObservableGauge("tollgate.circuit.state", metric.WithDescription("0 closed, 1 probing, 2 open"),
		metric.WithInt64Callback(func(_ context.Context, o metric.Int64Observer) error {
			for deployment, state := range s.circuits.states() {
				o.Observe(state, metric.WithAttributes(labelDeployment.String(deployment)))
			}
			return nil
		})))
	must(meter.Int64ObservableGauge("tollgate.settlements.waiting", metric.WithUnit("{reservation}"), metric.WithDescription("Reservations that could not be closed yet"),
		metric.WithInt64Callback(func(_ context.Context, o metric.Int64Observer) error {
			o.Observe(int64(len(s.settling) + len(s.doubtful)))
			return nil
		})))
	must(meter.Float64ObservableGauge("tollgate.policy.age", metric.WithUnit("s"), metric.WithDescription("Since the control plane confirmed the policy"),
		metric.WithFloat64Callback(func(_ context.Context, o metric.Float64Observer) error {
			if _, freshness, age := s.policies.Status(); freshness != policy.Missing {
				o.Observe(age.Seconds())
			}
			return nil
		})))
	return m
}

// must is for instruments. Creating one fails only if its name is wrong.
func must[T any](instrument T, err error) T {
	if err != nil {
		panic(err)
	}
	return instrument
}

// alias is a label. A client can ask for any model, so an unknown one has no name here.
func (ex *exchange) alias() attribute.KeyValue {
	if ex.decision.Alias == nil {
		return labelAlias.String("none")
	}
	return labelAlias.String(ex.decision.Alias.Name)
}

// count records a finished chat request.
func (ex *exchange) count(took time.Duration) {
	m, ctx := ex.server.metrics, ex.r.Context()
	alias, stream := ex.alias(), labelStream.Bool(ex.stream)
	labels := []attribute.KeyValue{alias, stream, labelOutcome.String(ex.outcome)}
	if ex.errorCode != "" {
		labels = append(labels, attribute.String("error_code", ex.errorCode))
	}
	m.requests.Add(ctx, 1, metric.WithAttributes(labels...))
	m.duration.Record(ctx, took.Seconds(), metric.WithAttributes(alias, stream))
}

// ready records what the gateway itself needed until it could give an answer, or the
// first part of one. The time of others is not included: the client that sends its
// body, the provider, and the pause before a retry.
func (ex *exchange) ready() {
	if ex.answered {
		return
	}
	ex.answered = true
	added := time.Since(ex.started) - ex.waited
	ex.server.metrics.overhead.Record(ex.r.Context(), added.Seconds(), metric.WithAttributes(labelStream.Bool(ex.stream)))
}

// waitedSince adds time that somebody else took.
func (ex *exchange) waitedSince(start time.Time) { ex.waited += time.Since(start) }

// countCall records a finished attempt.
func (ex *exchange) countCall(at *attempt, took time.Duration) {
	m, ctx, deployment := ex.server.metrics, ex.r.Context(), labelDeployment.String(at.deployment.ID)
	m.calls.Add(ctx, 1, metric.WithAttributes(deployment, labelOutcome.String(at.outcome), attribute.String("kind", ex.kind(at))))
	m.answers.Record(ctx, took.Seconds(), metric.WithAttributes(deployment, labelStream.Bool(ex.stream)))
}

func (ex *exchange) kind(at *attempt) string {
	if at.number == 1 {
		return kindFirst
	}
	for _, before := range ex.attempts[:at.number-1] {
		if before.deployment == at.deployment {
			return kindRetry
		}
	}
	return kindFallback
}

// countCharge records what an attempt cost. Nothing is charged if result is nil.
func (ex *exchange) countCharge(at *attempt, result *admission.Result) {
	if result == nil {
		return
	}
	m, ctx := ex.server.metrics, ex.r.Context()
	alias, deployment, basis := ex.alias(), labelDeployment.String(at.deployment.ID), labelBasis.String(result.Basis)
	m.tokens.Add(ctx, result.InputTokens, metric.WithAttributes(alias, deployment, basis, attribute.String("direction", "input")))
	m.tokens.Add(ctx, result.OutputTokens, metric.WithAttributes(alias, deployment, basis, attribute.String("direction", "output")))
	m.cost.Add(ctx, result.Cost, metric.WithAttributes(alias, deployment, basis))
	if result.Basis == admission.ProviderReported && at.reserved.Cost > 0 {
		m.ratio.Record(ctx, float64(result.Cost)/float64(at.reserved.Cost), metric.WithAttributes(deployment))
	}
}

// asked records one question to the counters.
func (m *metrics) asked(ctx context.Context, operation string, started time.Time, err error) {
	result := "ok"
	if err != nil {
		result = "error"
	}
	m.redis.Record(ctx, time.Since(started).Seconds(), metric.WithAttributes(attribute.String("operation", operation), attribute.String("result", result)))
}

// States of a circuit in the metrics.
const (
	circuitClosed int64 = iota
	circuitProbing
	circuitOpen
)

// states tells how each deployment that was called stands. It changes nothing, because
// requests must go the same way whether somebody looks at the metrics or not.
func (c *circuits) states() map[string]int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	states := make(map[string]int64, len(c.all))
	for deployment, k := range c.all {
		switch {
		case k.until.IsZero() || k.outdated():
			states[deployment] = circuitClosed
		case time.Until(k.until) > 0:
			states[deployment] = circuitOpen
		default:
			states[deployment] = circuitProbing
		}
	}
	return states
}
