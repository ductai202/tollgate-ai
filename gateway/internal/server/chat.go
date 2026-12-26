package server

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"time"

	"go.opentelemetry.io/otel/metric"

	"github.com/ductai202/tollgate-ai/gateway/internal/admission"
	"github.com/ductai202/tollgate-ai/gateway/internal/api"
	"github.com/ductai202/tollgate-ai/gateway/internal/provider"
	"github.com/ductai202/tollgate-ai/gateway/internal/sse"
)

func (s *Server) chat(ex *exchange) {
	key, apiErr := ex.authenticate()
	if apiErr != nil {
		ex.fail(outcomeRejected, apiErr)
		return
	}
	arriving := time.Now()
	body, apiErr := ex.readBody()
	ex.waitedSince(arriving)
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
	running := metric.WithAttributes(labelStream.Bool(ex.stream))
	s.metrics.active.Add(ex.r.Context(), 1, running)
	defer s.metrics.active.Add(ex.r.Context(), -1, running)
	defer func() { ex.permit.leave() }() // whatever happens, a probe makes room for the next one
	first, apiErr := ex.choose(key, request, admission.EstimateInput(body))
	if apiErr != nil {
		ex.fail(outcomeRejected, apiErr)
		return
	}
	first.number = 1
	if apiErr := ex.admit(first); apiErr != nil {
		if ex.r.Context().Err() != nil {
			ex.outcome = outcomeCancelled // nobody is left to tell
			return
		}
		ex.fail(outcomeRejected, apiErr)
		return
	}
	ex.begin(first)
	defer ex.settle()
	ex.w.Header().Set("X-Tollgate-Max-Output-Tokens", strconv.FormatInt(ex.maxOutput(), 10))

	ctx, cancel := context.WithCancelCause(ex.r.Context())
	defer cancel(nil)
	ctx, release := context.WithTimeoutCause(ctx, s.config.RequestTimeout, errDeadline)
	defer release()
	defer context.AfterFunc(s.life, func() { cancel(errShutdown) })()
	if request.Stream {
		ex.silence, ex.includeUsage = time.NewTimer(s.config.KeepAliveInterval), request.IncludeUsage()
		defer ex.silence.Stop()
	}
	ex.run(ctx)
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

func transportError(err error) string {
	if transport, ok := errors.AsType[*net.OpError](err); ok {
		return transport.Error()
	}
	return ""
}

func unfinished(committed bool) *api.Error {
	if committed {
		return errInterrupted()
	}
	return errUnknownOutcome()
}

// refusal turns a provider's error response into the gateway's own error, and says
// what may follow.
func refusal(resp *http.Response, adapter provider.Adapter) *failure {
	const (
		enough  = 64 << 10
		patient = time.Second
	)
	var body []byte
	var err error
	if resp.StatusCode == http.StatusTooManyRequests { // the body tells a rate limit from a spending limit
		impatience := time.AfterFunc(patient, func() { _ = resp.Body.Close() })
		body, err = io.ReadAll(io.LimitReader(resp.Body, enough))
		impatience.Stop()
	}
	outOfFunds := adapter.OutOfFunds(resp.StatusCode, body)
	failed := afterStatus(resp.StatusCode, errFromResponse(resp.StatusCode, resp.Header, outOfFunds), outOfFunds)
	failed.hopeless = outOfFunds || resp.StatusCode == http.StatusUnauthorized
	if err != nil { // it can be a spending limit
		failed.again = elsewhere
	}
	return failed
}

func (ex *exchange) relay(ctx context.Context, at *attempt) *failure {
	started := time.Now()
	resp, sent, err := ex.server.send(ctx, at)
	if err != nil {
		ex.waitedSince(started)
		return ex.abort(ctx, at, err, sent, false)
	}
	defer func() { _ = resp.Body.Close() }()
	at.providerStatus = resp.StatusCode
	if resp.StatusCode != http.StatusOK {
		at.unexecuted = refusedBeforeWork(resp.StatusCode)
		failed := refusal(resp, at.adapter)
		ex.waitedSince(started)
		return failed
	}
	limit := ex.server.config.MaxResponseBytes
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	ex.waitedSince(started)
	if err != nil {
		return ex.abort(ctx, at, err, true, false)
	}
	completion, err := at.adapter.Decode(raw)
	if int64(len(raw)) > limit || err != nil {
		return broken(errProvider("The provider sent an incomplete or invalid response.", true))
	}
	at.measured = true
	ex.permit.good()
	ex.server.speeds.observe(at.deployment.ID, false, time.Since(started))
	completion.ID, completion.Model = "chatcmpl-"+ex.requestID, ex.decision.Alias.Name
	at.usage = completion.Usage
	body, err := json.Marshal(completion)
	if err != nil {
		return broken(errProvider("The provider sent an incomplete or invalid response.", true))
	}
	ex.ready()
	if err := ex.respond(body); err != nil {
		return &failure{outcome: ex.writeFailure(err)}
	}
	return nil
}

type received struct {
	event sse.Event
	err   error
	// refused is set when the provider answered with an error status.
	refused *failure
	status  int
}

// receive runs the provider side of a stream. It hands over one event at a time,
// so a slow client slows down reading from the provider. It sets unexecuted before
// it hands over anything, because the handover itself can be interrupted.
func (ex *exchange) receive(ctx context.Context, cancel context.CancelCauseFunc, at *attempt, unexecuted *bool, out chan<- received) {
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
	resp, sent, err := ex.server.send(ctx, at)
	dog.stop()
	if err != nil {
		*unexecuted = !sent
		give(received{err: err})
		return
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		*unexecuted = refusedBeforeWork(resp.StatusCode)
		give(received{status: resp.StatusCode, refused: refusal(resp, at.adapter)})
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

// mostHeldBack bounds what waits for the first real output of a stream.
const mostHeldBack = 64 << 10

// slowWrite is when a client begins to hold up the provider. If the provider then
// gives up, that is not its fault, and must not open the circuit for other tenants.
const slowWrite = time.Second

const keepAlive = ": keep-alive\n\n"

// relayStream passes a stream on. Until the first text, tool call, refusal, or
// finish reason, it holds everything back, so that another attempt can still
// replace this one. See ADR-0004.
func (ex *exchange) relayStream(ctx context.Context, cancel context.CancelCauseFunc, at *attempt) *failure {
	items, unexecuted := make(chan received), false
	go ex.receive(ctx, cancel, at, &unexecuted, items)
	defer func() {
		cancel(nil)
		for range items { //nolint:revive // wait for the receiver to exit
		}
	}()

	stream, called := at.adapter.NewStream(), time.Now()
	heldBack, output := "", false // output means that the client has a part of this answer
	var latest *api.Usage         // some providers count up during the answer, so it is final only at the end
	finished := false
	for {
		var item received
		var open bool
		waiting := time.Now()
		select {
		case item, open = <-items:
			ex.waitedSince(waiting)
		case <-ex.quiet():
			ex.waitedSince(waiting)
			if err := ex.sendEvent(keepAlive); err != nil {
				return &failure{outcome: ex.writeFailure(err)}
			}
			continue
		}
		if open && item.status != 0 {
			at.providerStatus = item.status
		}
		switch {
		case !open:
			return ex.abort(ctx, at, context.Cause(ctx), !unexecuted, output)
		case item.refused != nil:
			at.unexecuted = unexecuted
			return item.refused
		case item.err != nil:
			return ex.abort(ctx, at, item.err, !unexecuted, output)
		}

		chunks, done, err := stream.Translate(item.event)
		if err != nil {
			return ex.abort(ctx, at, nil, true, output)
		}
		for _, chunk := range chunks {
			if chunk.HasOutput() {
				if !at.measured {
					at.measured = true
					ex.permit.good()
					took := time.Since(called)
					ex.server.speeds.observe(at.deployment.ID, true, took)
					ex.server.metrics.firstOutput.Record(ctx, took.Seconds(), metric.WithAttributes(labelDeployment.String(at.deployment.ID)))
				}
				output = true
			}
			if chunk.Usage != nil {
				latest = chunk.Usage
			}
			for _, choice := range chunk.Choices {
				finished = finished || choice.FinishReason != nil
			}
			if finished {
				at.usage = latest
			}
			if !ex.includeUsage {
				chunk.Usage = nil
				if len(chunk.Choices) == 0 {
					continue
				}
			}
			chunk.ID, chunk.Model = "chatcmpl-"+ex.requestID, ex.decision.Alias.Name
			data, err := json.Marshal(chunk)
			if err != nil {
				return ex.abort(ctx, at, nil, true, output)
			}
			heldBack += "data: " + string(data) + "\n\n"
			if output = output || len(heldBack) > mostHeldBack; !output {
				continue
			}
			ex.plan.request, at.call = nil, nil // they can be large, and nothing is sent again
			ex.ready()
			if err := ex.sendEvent(heldBack); err != nil {
				return &failure{outcome: ex.writeFailure(err)}
			}
			heldBack = ""
		}
		if done {
			at.usage, ex.outcome = latest, outcomeCompleted
			ex.ready()
			if err := ex.sendEvent(heldBack + "data: [DONE]\n\n"); err != nil {
				return &failure{outcome: ex.writeFailure(err)}
			}
			return nil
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
	started := time.Now()
	err := ex.write([]byte(event))
	if at := ex.current(); at != nil && time.Since(started) > slowWrite {
		at.clientSlow = true
	}
	if ex.silence != nil {
		ex.silence.Reset(ex.server.config.KeepAliveInterval)
	}
	return err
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
