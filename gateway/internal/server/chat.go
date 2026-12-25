package server

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/ductai202/tollgate-ai/gateway/internal/admission"
	"github.com/ductai202/tollgate-ai/gateway/internal/api"
	"github.com/ductai202/tollgate-ai/gateway/internal/policy"
	"github.com/ductai202/tollgate-ai/gateway/internal/provider"
	"github.com/ductai202/tollgate-ai/gateway/internal/sse"
)

func (s *Server) chat(ex *exchange) {
	key, apiErr := ex.authenticate()
	if apiErr != nil {
		ex.fail(outcomeRejected, apiErr)
		return
	}
	body, apiErr := ex.readBody()
	if apiErr != nil {
		ex.fail(outcomeRejected, apiErr)
		return
	}
	request, apiErr := api.ParseRequest(body)
	if apiErr != nil {
		ex.fail(outcomeRejected, apiErr)
		return
	}
	ex.stream = request.Stream
	route, apiErr := ex.resolve(key, request)
	if apiErr != nil {
		ex.fail(outcomeRejected, apiErr)
		return
	}
	ex.route = route
	limit := route.Alias.DefaultMaxOutputTokens
	adapter := provider.For(route.Deployment.Provider)
	call, apiErr := adapter.Encode(request, route.Deployment.UpstreamModel, limit)
	if apiErr != nil {
		ex.fail(outcomeRejected, apiErr)
		return
	}
	if route.Deployment.Blocked != "" {
		ex.detail = route.Deployment.Blocked
		ex.fail(outcomeRejected, errSwitchedOff())
		return
	}
	if route.Deployment.NeedsCredential() {
		var err error
		if ex.credential, err = s.credentials(route.Deployment.CredentialRef); err != nil {
			ex.detail = err.Error()
			ex.fail(outcomeRejected, errSwitchedOff())
			return
		}
	}
	if call.Warning != "" {
		ex.w.Header().Set("X-Tollgate-Warning", call.Warning)
	}
	ex.w.Header().Set("X-Tollgate-Max-Output-Tokens", strconv.FormatInt(request.MaxOutput(limit), 10))

	if apiErr := ex.admit(key, admission.EstimateInput(call.Body), request.MaxOutput(limit)); apiErr != nil {
		ex.fail(outcomeRejected, apiErr)
		return
	}
	defer ex.settle()

	ctx, cancel := context.WithCancelCause(ex.r.Context())
	defer cancel(nil)
	ctx, release := context.WithTimeoutCause(ctx, s.config.RequestTimeout, errDeadline)
	defer release()
	defer context.AfterFunc(s.life, func() { cancel(errShutdown) })()

	ctx, span := s.tracer.Start(ctx, "provider.call", trace.WithSpanKind(trace.SpanKindClient), trace.WithAttributes(
		attribute.String("tollgate.deployment", route.Deployment.ID),
		attribute.String("tollgate.region", route.Deployment.Region),
	))
	defer func() {
		span.SetAttributes(attribute.Int("tollgate.provider_status", ex.providerStatus))
		if ex.outcome != outcomeCompleted {
			span.SetStatus(codes.Error, ex.outcome)
		}
		span.End()
	}()

	if request.Stream {
		ex.relayStream(ctx, cancel, adapter, call, request.IncludeUsage())
	} else {
		ex.relay(ctx, adapter, call)
	}
}

func (ex *exchange) readBody() ([]byte, *api.Error) {
	config := ex.server.config
	// net/http clears this deadline once the body has been read.
	_ = http.NewResponseController(ex.w).SetReadDeadline(time.Now().Add(config.BodyTimeout))
	body, err := io.ReadAll(http.MaxBytesReader(ex.w, ex.r.Body, config.MaxRequestBytes))
	if tooLarge, ok := errors.AsType[*http.MaxBytesError](err); ok {
		return nil, errTooLarge(tooLarge.Limit)
	}
	if err != nil {
		return nil, errSlowBody()
	}
	return body, nil
}

func (ex *exchange) resolve(key *policy.Key, request *api.ChatRequest) (policy.Route, *api.Error) {
	route, err := ex.snapshot.Resolve(key, request.Model)
	switch {
	case errors.Is(err, policy.ErrRegionNotAllowed):
		return policy.Route{}, errRegion()
	case err != nil:
		return policy.Route{}, errModel()
	}
	for _, need := range request.Requirements() {
		if !route.Deployment.Supports(need.Capability) {
			return policy.Route{}, api.Incapable(need.Param)
		}
	}
	// The client chooses how much is reserved, and pays all of it if the outcome stays unknown.
	if most := route.Deployment.ContextTokens; request.MaxOutput(0) > most {
		param := "max_completion_tokens"
		if request.MaxTokens != nil {
			param = "max_tokens"
		}
		return policy.Route{}, api.Invalid(param, fmt.Sprintf("The value must be at most %d for this model.", most))
	}
	return route, nil
}

// abort ends the exchange after a failed provider call. sent reports whether the
// provider may have received the request, and output whether the client has
// already received part of the answer.
func (ex *exchange) abort(ctx context.Context, err error, sent, output bool) {
	ex.unexecuted = !sent
	switch cause := context.Cause(ctx); {
	case errors.Is(cause, errDeadline):
		ex.fail(outcomeDeadline, errDeadlineExceeded())
		return
	case errors.Is(cause, errShutdown):
		ex.fail(outcomeShutdown, unfinished(ex.committed))
		return
	case ex.r.Context().Err() != nil:
		ex.outcome = outcomeCancelled // nobody is left to tell
		return
	case errors.Is(cause, errProviderIdle):
		ex.detail = cause.Error()
	default:
		if transport, ok := errors.AsType[*net.OpError](err); ok {
			ex.detail = transport.Error()
		}
	}
	switch {
	case output:
		ex.fail(outcomePartial, errInterrupted())
	case !sent:
		ex.fail(outcomeProviderError, errProvider("The provider could not be reached.", false))
	default:
		ex.fail(outcomeProviderError, errUnknownOutcome())
	}
}

func unfinished(committed bool) *api.Error {
	if committed {
		return errInterrupted()
	}
	return errUnknownOutcome()
}

// refusal turns a provider's error response into the gateway's own error.
func refusal(resp *http.Response, adapter provider.Adapter) *api.Error {
	const (
		enough  = 64 << 10
		patient = time.Second
	)
	var body []byte
	if resp.StatusCode == http.StatusTooManyRequests { // the body tells a rate limit from a spending limit
		impatience := time.AfterFunc(patient, func() { _ = resp.Body.Close() })
		body, _ = io.ReadAll(io.LimitReader(resp.Body, enough)) // the status alone still gives a safe answer
		impatience.Stop()
	}
	return errFromResponse(resp.StatusCode, resp.Header, adapter.OutOfFunds(resp.StatusCode, body))
}

func (ex *exchange) relay(ctx context.Context, adapter provider.Adapter, call *provider.Call) {
	resp, sent, err := ex.server.send(ctx, ex.route.Deployment, adapter, call, ex.credential)
	if err != nil {
		ex.abort(ctx, err, sent, false)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	ex.providerStatus = resp.StatusCode
	if resp.StatusCode != http.StatusOK {
		ex.unexecuted = refusedBeforeWork(resp.StatusCode)
		ex.fail(outcomeProviderError, refusal(resp, adapter))
		return
	}
	limit := ex.server.config.MaxResponseBytes
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		ex.abort(ctx, err, true, false)
		return
	}
	completion, err := adapter.Decode(raw)
	if int64(len(raw)) > limit || err != nil {
		ex.fail(outcomeProviderError, errProvider("The provider sent an incomplete or invalid response.", true))
		return
	}
	completion.ID, completion.Model = "chatcmpl-"+ex.requestID, ex.route.Alias.Name
	ex.usage = completion.Usage
	body, err := json.Marshal(completion)
	if err != nil {
		ex.fail(outcomeProviderError, errProvider("The provider sent an incomplete or invalid response.", true))
		return
	}
	ex.respond(body)
}

type received struct {
	event sse.Event
	err   error
	// refused is set when the provider answered with an error status.
	refused *api.Error
	status  int
}

// receive runs the provider side of a stream. It hands over one event at a time,
// so a slow client slows down reading from the provider. It sets unexecuted before
// it hands over anything, because the handover itself can be interrupted.
func (ex *exchange) receive(ctx context.Context, cancel context.CancelCauseFunc, adapter provider.Adapter, call *provider.Call, unexecuted *bool, out chan<- received) {
	defer close(out)
	give := func(item received) bool {
		select {
		case out <- item:
			return true
		case <-ctx.Done():
			return false
		}
	}
	config := ex.server.config
	dog := newWatchdog(config.ProviderIdleTimeout, func() { cancel(errProviderIdle) })
	defer dog.stop()

	dog.start()
	resp, sent, err := ex.server.send(ctx, ex.route.Deployment, adapter, call, ex.credential)
	dog.stop()
	if err != nil {
		*unexecuted = !sent
		give(received{err: err})
		return
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		*unexecuted = refusedBeforeWork(resp.StatusCode)
		give(received{status: resp.StatusCode, refused: refusal(resp, adapter)})
		return
	}
	events := sse.NewReader(dog.reader(resp.Body), config.MaxEventBytes)
	for {
		event, err := events.Next()
		if !give(received{event: event, err: err, status: resp.StatusCode}) || err != nil {
			return
		}
	}
}

func (ex *exchange) relayStream(ctx context.Context, cancel context.CancelCauseFunc, adapter provider.Adapter, call *provider.Call, includeUsage bool) {
	items, unexecuted := make(chan received), false
	go ex.receive(ctx, cancel, adapter, call, &unexecuted, items)
	defer func() {
		cancel(nil)
		for range items { //nolint:revive // wait for the receiver to exit
		}
	}()

	interval := ex.server.config.KeepAliveInterval
	silence := time.NewTimer(interval)
	defer silence.Stop()
	stream, started := adapter.NewStream(), false
	var latest *api.Usage // some providers count up during the answer, so it is final only at the end
	finished := false
	for {
		var item received
		var open bool
		select {
		case item, open = <-items:
		case <-silence.C:
			if err := ex.sendEvent(": keep-alive\n\n"); err != nil {
				ex.outcome = ex.writeFailure(err)
				return
			}
			silence.Reset(interval)
			continue
		}
		if open && item.status != 0 {
			ex.providerStatus = item.status
		}
		switch {
		case !open:
			ex.abort(ctx, context.Cause(ctx), !unexecuted, started)
			return
		case item.refused != nil:
			ex.unexecuted = unexecuted
			ex.fail(outcomeProviderError, item.refused)
			return
		case item.err != nil:
			ex.abort(ctx, item.err, !unexecuted, started)
			return
		}

		chunks, done, err := stream.Translate(item.event)
		if err != nil {
			ex.abort(ctx, nil, true, started)
			return
		}
		for _, chunk := range chunks {
			if chunk.Usage != nil {
				latest = chunk.Usage
			}
			for _, choice := range chunk.Choices {
				finished = finished || choice.FinishReason != nil
			}
			if finished {
				ex.usage = latest
			}
			if !includeUsage {
				chunk.Usage = nil
				if len(chunk.Choices) == 0 {
					continue
				}
			}
			chunk.ID, chunk.Model = "chatcmpl-"+ex.requestID, ex.route.Alias.Name
			data, err := json.Marshal(chunk)
			if err != nil {
				ex.abort(ctx, nil, true, started)
				return
			}
			if err := ex.sendEvent("data: " + string(data) + "\n\n"); err != nil {
				ex.outcome = ex.writeFailure(err)
				return
			}
			started = true
			silence.Reset(interval)
		}
		if done {
			ex.outcome, ex.usage = outcomeCompleted, latest
			if err := ex.sendEvent("data: [DONE]\n\n"); err != nil {
				ex.outcome = ex.writeFailure(err)
			}
			return
		}
	}
}

func (ex *exchange) sendEvent(event string) error {
	if !ex.committed {
		header := ex.w.Header()
		header.Set("Content-Type", "text/event-stream")
		header.Set("Cache-Control", "no-cache")
		header.Set("X-Accel-Buffering", "no") // stops nginx from holding events back
		ex.committed, ex.status = true, http.StatusOK
	}
	return ex.write([]byte(event))
}

// write sends and flushes data, giving the client a bounded time to take it.
func (ex *exchange) write(data []byte) error {
	control := http.NewResponseController(ex.w)
	if err := control.SetWriteDeadline(time.Now().Add(ex.server.config.WriteTimeout)); err != nil {
		return err
	}
	if _, err := ex.w.Write(data); err != nil {
		return err
	}
	return control.Flush()
}

func (ex *exchange) writeFailure(err error) string {
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return outcomeStalled
	}
	return outcomeCancelled
}
