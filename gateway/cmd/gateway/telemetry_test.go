package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/trace"
)

// collector remembers which paths got something, and what.
type collector struct {
	mu   sync.Mutex
	got  []string
	data bytes.Buffer
}

func (c *collector) ServeHTTP(_ http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.got = append(c.got, r.URL.Path)
	_, _ = io.Copy(&c.data, r.Body)
}

func TestTelemetryGoesOnlyWhereItIsAskedTo(t *testing.T) {
	const everything, traces, metrics = "OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT"
	for name, test := range map[string]struct {
		set  map[string]string
		want []string
	}{
		"nowhere":      {nil, nil},
		"everything":   {map[string]string{everything: ""}, []string{"/v1/metrics", "/v1/traces"}},
		"only traces":  {map[string]string{traces: "/some/traces"}, []string{"/some/traces"}},
		"only metrics": {map[string]string{metrics: "/some/metrics"}, []string{"/some/metrics"}},
	} {
		t.Run(name, func(t *testing.T) {
			c := &collector{}
			receiver := httptest.NewServer(c)
			defer receiver.Close()
			for _, variable := range []string{everything, traces, metrics} { // nothing of this machine
				t.Setenv(variable, "")
			}
			t.Setenv("OTEL_TRACES_SAMPLER", "always_on")
			t.Setenv("OTEL_EXPORTER_OTLP_COMPRESSION", "none")
			for variable, path := range test.set {
				t.Setenv(variable, receiver.URL+path)
			}
			sending, err := newTelemetry(t.Context(), os.Getenv, slog.New(slog.DiscardHandler))
			if err != nil {
				t.Fatal(err)
			}
			_, span := sending.traces.Tracer("test").Start(t.Context(), "span")
			if !span.SpanContext().TraceID().IsValid() {
				t.Error("no trace ID for the log")
			}
			span.End()
			if err := sending.shutdown(t.Context()); err != nil {
				t.Error(err)
			}
			slices.Sort(c.got)
			if !slices.Equal(c.got, test.want) {
				t.Errorf("sent to %v, want %v", c.got, test.want)
			}
			if slices.Contains(c.got, "/v1/metrics") && !strings.Contains(c.data.String(), "go.goroutine.count") {
				t.Error("no metrics of the runtime")
			}
		})
	}
}

// Only one trace in ten is kept, and the wish of a client does not count.
func TestFewTracesAreKept(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "http://127.0.0.1:1")
	t.Setenv("OTEL_TRACES_SAMPLER", "")
	sending, err := newTelemetry(t.Context(), os.Getenv, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	kept := 0
	for range 2000 {
		_, span := sending.traces.Tracer("test").Start(t.Context(), "span") // never ended, so never sent
		if span.SpanContext().IsSampled() {
			kept++
		}
	}
	if kept < 120 || kept > 290 {
		t.Errorf("kept %d of 2000", kept)
	}
	theirs := trace.NewSpanContext(trace.SpanContextConfig{TraceID: trace.TraceID(bytes.Repeat([]byte{0xff}, 16)), SpanID: trace.SpanID{1}, TraceFlags: trace.FlagsSampled, Remote: true})
	if _, span := sending.traces.Tracer("test").Start(trace.ContextWithRemoteSpanContext(t.Context(), theirs), "span"); span.SpanContext().IsSampled() {
		t.Error("a client decided")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_ = sending.shutdown(ctx)
}

// At the end there is little time, and one receiver that hangs must not use up that of the other.
func TestTheLastMetricsDoNotWaitForTraces(t *testing.T) {
	c, hang := &collector{}, make(chan struct{})
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/traces" {
			<-hang
			return
		}
		c.ServeHTTP(w, r)
	}))
	defer receiver.Close()
	defer close(hang)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", receiver.URL)
	t.Setenv("OTEL_TRACES_SAMPLER", "always_on")
	sending, err := newTelemetry(t.Context(), os.Getenv, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	_, span := sending.traces.Tracer("test").Start(t.Context(), "span")
	span.End()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := sending.shutdown(ctx); err == nil {
		t.Error("the lost traces are not reported")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !slices.Contains(c.got, "/v1/metrics") {
		t.Error("the last metrics are lost")
	}
}

func TestALostCollectorDoesNotFillTheLog(t *testing.T) {
	var log bytes.Buffer
	sending, err := newTelemetry(t.Context(), func(string) string { return "" }, slog.New(slog.NewTextHandler(&log, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sending.shutdown(context.Background()) }()
	for range 5 {
		otel.Handle(errors.New("nobody receives" + strings.Repeat("é", 1<<20))) // the receiver chose the text
	}
	if n := strings.Count(log.String(), "nobody receives"); n != 1 {
		t.Errorf("%d lines", n)
	}
	if n := log.Len(); n > 1000 {
		t.Errorf("%d bytes", n)
	}
}
