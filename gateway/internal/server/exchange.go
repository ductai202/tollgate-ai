package server

import (
	"crypto/rand"
	"encoding/json/v2"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/ductai202/tollgate-ai/gateway/internal/api"
	"github.com/ductai202/tollgate-ai/gateway/internal/policy"
)

// Outcomes are a closed set, so they are safe as a label of a metric.
const (
	outcomeCompleted     = "completed"
	outcomeRejected      = "rejected"         // refused by the gateway
	outcomeProviderError = "provider_error"   // failed with no output sent
	outcomePartial       = "partial"          // failed after output was sent
	outcomeDeadline      = "deadline"         //
	outcomeCancelled     = "client_cancelled" //
	outcomeStalled       = "client_stalled"   // the client stopped reading
	outcomeShutdown      = "shutdown"
)

// exchange is one request, its response, and the record kept about it. The
// record never holds content, secrets, or text supplied by the client.
type exchange struct {
	server    *Server
	w         http.ResponseWriter
	r         *http.Request
	span      trace.Span
	requestID string
	snapshot  *policy.Snapshot // the same from start to end, nil if none may be used
	committed bool             // response headers have been sent
	started   time.Time
	waited    time.Duration // time that others took, until the first output
	answered  bool          // the overhead is measured

	outcome, errorCode, detail string
	status                     int
	stream, includeUsage       bool
	silence                    *time.Timer // fires when a stream needs a keep-alive. Nil for other requests
	key                        *policy.Key
	decision                   policy.Decision // every deployment that was considered
	plan                       *plan
	permit                     *permit    // of the current attempt, or of the next one
	attempts                   []*attempt // in order. Only the last one can be open
}

func (s *Server) handle(name string, next func(*exchange)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		ctx := r.Context()
		if caller := trace.SpanContextFromContext(s.traces.Extract(ctx, propagation.HeaderCarrier(r.Header))); caller.IsValid() {
			// The trace state is free text, so it does not come along.
			ctx = trace.ContextWithRemoteSpanContext(ctx, caller.WithTraceState(trace.TraceState{}))
		}
		ctx, span := s.tracer.Start(ctx, name, trace.WithSpanKind(trace.SpanKindServer))
		ex := &exchange{
			server: s, w: w, r: r.WithContext(ctx), span: span,
			requestID: "req_" + strings.ToLower(rand.Text()), snapshot: s.policies.Current(), outcome: "panic", started: started,
		}
		w.Header().Set("X-Request-Id", ex.requestID)
		if ex.snapshot != nil {
			w.Header().Set("X-Tollgate-Policy-Version", strconv.FormatInt(ex.snapshot.Version, 10))
		}
		defer ex.record(name)
		next(ex)
	}
}

func (ex *exchange) record(operation string) {
	took := time.Since(ex.started)
	if operation == chatOperation {
		ex.count(took)
	}
	attributes := []slog.Attr{
		slog.String("request_id", ex.requestID),
		slog.String("trace_id", ex.span.SpanContext().TraceID().String()),
		slog.String("operation", operation),
		slog.String("outcome", ex.outcome),
		slog.Int("status", ex.status),
		slog.Bool("stream", ex.stream),
	}
	if ex.snapshot != nil {
		attributes = append(attributes, slog.Int64("policy_version", ex.snapshot.Version))
	}
	if ex.errorCode != "" {
		attributes = append(attributes, slog.String("error_code", ex.errorCode))
	}
	if ex.key != nil {
		attributes = append(attributes,
			slog.String("tenant_id", ex.key.TenantID), slog.String("project_id", ex.key.ProjectID), slog.String("key_id", ex.key.ID))
	}
	if alias := ex.decision.Alias; alias != nil {
		attributes = append(attributes,
			slog.String("alias", alias.Name), slog.String("strategy", alias.Strategy), slog.Any("route", steps(ex.decision)))
	}
	if last := ex.current(); last != nil {
		attributes = append(attributes, slog.String("deployment", last.deployment.ID), slog.Any("attempts", tries(ex.attempts)))
		if last.providerStatus != 0 {
			attributes = append(attributes, slog.Int("provider_status", last.providerStatus))
		}
		if last.reserved != nil {
			attributes = append(attributes, slog.Int64("estimated_input_tokens", last.reserved.Attempt.InputTokens),
				slog.Int64("estimated_cost_micro_usd", last.reserved.Cost))
		}
		if input, output, ok := last.usage.Counts(); ok {
			attributes = append(attributes, slog.Int64("prompt_tokens", input), slog.Int64("completion_tokens", output))
		}
	}
	for _, a := range attributes {
		if a.Key != "trace_id" {
			ex.span.SetAttributes(spanAttribute(a))
		}
	}
	if ex.outcome != outcomeCompleted {
		ex.span.SetStatus(codes.Error, ex.outcome)
	}
	ex.span.End()

	attributes = append(attributes, slog.Int64("duration_ms", took.Milliseconds()))
	if ex.detail != "" {
		attributes = append(attributes, slog.String("detail", ex.detail))
	}
	ex.server.logger.LogAttrs(ex.r.Context(), slog.LevelInfo, "request", attributes...)
}

func spanAttribute(a slog.Attr) attribute.KeyValue {
	key := attribute.Key("tollgate." + a.Key)
	switch a.Value.Kind() {
	case slog.KindInt64:
		return key.Int64(a.Value.Int64())
	case slog.KindBool:
		return key.Bool(a.Value.Bool())
	case slog.KindAny: // a list, which a span cannot hold
		text, err := json.Marshal(a.Value.Any())
		if err != nil {
			panic(err) // only our own plain structs get here
		}
		return key.String(string(text))
	default:
		return key.String(a.Value.String())
	}
}

// traceParent lets the ledger continue the trace. It is empty if the trace is not kept.
func (ex *exchange) traceParent() string {
	span := ex.span.SpanContext()
	if !span.IsSampled() {
		return ""
	}
	// Written here, because the library would add other flags of the client. The
	// contract of the usage event does not allow them.
	return "00-" + span.TraceID().String() + "-" + span.SpanID().String() + "-01"
}

func (ex *exchange) authenticate() (*policy.Key, *api.Error) {
	if ex.snapshot == nil {
		return nil, errPolicyExpired()
	}
	scheme, token, _ := strings.Cut(ex.r.Header.Get("Authorization"), " ")
	if !strings.EqualFold(scheme, "Bearer") {
		token = ""
	}
	key, ok := ex.snapshot.Authenticate(token, time.Now())
	if !ok {
		return nil, errInvalidKey()
	}
	ex.key = key
	return key, nil
}

// respond sends a successful JSON response.
func (ex *exchange) respond(body []byte) error {
	ex.outcome, ex.status = outcomeCompleted, http.StatusOK
	ex.w.Header().Set("Content-Type", "application/json")
	ex.w.Header().Set("Content-Length", strconv.Itoa(len(body))) // so the client does not wait for settle
	return ex.write(body)
}

// fail reports an error to the client. Once headers are sent, the only channel
// left is the stream itself, and the stream then ends without [DONE].
func (ex *exchange) fail(outcome string, apiErr *api.Error) {
	ex.outcome, ex.errorCode = outcome, apiErr.Code
	body := apiErr.Body(ex.requestID)
	if ex.committed {
		if err := ex.write([]byte("data: " + string(body) + "\n\n")); err != nil {
			ex.outcome = ex.writeFailure(err)
		}
		return
	}
	ex.status = apiErr.Status
	header := ex.w.Header()
	header.Set("Content-Type", "application/json")
	header.Set("Content-Length", strconv.Itoa(len(body)))
	if apiErr.RetryAfter > 0 {
		header.Set("Retry-After", strconv.Itoa(int(apiErr.RetryAfter.Seconds())))
	}
	if apiErr.NoRetry {
		header.Set("X-Should-Retry", "false")
	}
	ex.w.WriteHeader(apiErr.Status)
	if err := ex.write(body); err != nil {
		ex.outcome = ex.writeFailure(err)
	}
}
