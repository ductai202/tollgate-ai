package main

import (
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/runtime"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.37.0"
)

// telemetry sends traces and metrics in the background. If nobody receives them,
// they are lost, and requests go on. See ADR-0016.
type telemetry struct {
	traces  *sdktrace.TracerProvider
	metrics *sdkmetric.MeterProvider
}

// newTelemetry reads the standard variables of OpenTelemetry. Without an address
// nothing is sent, but traces still get IDs, so that each log line has one.
func newTelemetry(ctx context.Context, getenv func(string) string, logger *slog.Logger) (*telemetry, error) {
	var quietUntil atomic.Int64 // while nobody receives, there is a problem every few seconds
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) {
		now, until := time.Now(), quietUntil.Load()
		if now.UnixNano() >= until && quietUntil.CompareAndSwap(until, now.Add(time.Minute).UnixNano()) {
			const enough = 500 // the text can hold the whole answer of the receiver
			detail := err.Error()
			logger.Warn("telemetry may be lost", "detail", strings.ToValidUTF8(detail[:min(len(detail), enough)], ""))
		}
	}))
	everything := getenv("OTEL_EXPORTER_OTLP_ENDPOINT") != ""
	self := resource.NewSchemaless(semconv.ServiceName("tollgate-gateway"), semconv.ServiceInstanceID(strings.ToLower(rand.Text())))

	traces := []sdktrace.TracerProviderOption{sdktrace.WithResource(self)}
	switch {
	case !everything && getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT") == "":
		traces = append(traces, sdktrace.WithSampler(sdktrace.NeverSample()))
	default:
		exporter, err := otlptracehttp.New(ctx)
		if err != nil {
			return nil, err
		}
		traces = append(traces, sdktrace.WithBatcher(exporter))
		if getenv("OTEL_TRACES_SAMPLER") == "" { // otherwise the library reads it
			const kept = 0.1
			traces = append(traces, sdktrace.WithSampler(sdktrace.TraceIDRatioBased(kept)))
		}
	}

	metrics := []sdkmetric.Option{sdkmetric.WithResource(self)}
	if everything || getenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT") != "" {
		exporter, err := otlpmetrichttp.New(ctx)
		if err != nil {
			return nil, err
		}
		var often []sdkmetric.PeriodicReaderOption
		if getenv("OTEL_METRIC_EXPORT_INTERVAL") == "" { // the usual minute is too slow for alerts
			often = append(often, sdkmetric.WithInterval(15*time.Second))
		}
		metrics = append(metrics, sdkmetric.WithReader(sdkmetric.NewPeriodicReader(exporter, often...)))
	}
	t := &telemetry{traces: sdktrace.NewTracerProvider(traces...), metrics: sdkmetric.NewMeterProvider(metrics...)}
	return t, runtime.Start(runtime.WithMeterProvider(t.metrics))
}

// shutdown sends what is left, both at once: they share the time, and one can hang.
func (t *telemetry) shutdown(ctx context.Context) error {
	traces := make(chan error, 1)
	go func() { traces <- t.traces.Shutdown(ctx) }()
	return errors.Join(t.metrics.Shutdown(ctx), <-traces)
}
