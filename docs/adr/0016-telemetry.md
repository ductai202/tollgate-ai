# 0016: Send metrics and traces with OTLP, without a collector

- Status: Accepted on 2026-12-26
- Date: 2026-12-26

## Context

Logs say what happened to one request. They do not show how many requests are slow, or that a provider gets worse. The design asks for OpenTelemetry, Prometheus, and Grafana, for a Go and a .NET service.

## Decision

Both services use the OpenTelemetry SDK. They push metrics over OTLP to Prometheus, and traces to Jaeger. A fixed share of the traces is kept, chosen by trace ID. The usage event carries the trace to the ledger in an optional field.

## Alternatives considered

- **Prometheus collects from a page `/metrics`.**
- **An OpenTelemetry Collector between the services and the stores.**
- **Keep all traces with errors, and a share of the rest.**
- **The Prometheus client library in Go.**

## Advantages

- One way for both services, and only stable packages in .NET.
- No extra service to run and explain.
- Another store that understands OTLP can take over without a change of code.
- One trace shows a request from the client to its entry in the ledger.

## Trade-offs

| Alternative | What it does better | Why we did not choose it |
| --- | --- | --- |
| Page `/metrics` | Prometheus sees at once when a service is gone | The .NET package for it has only beta versions. We add an alert for missing telemetry instead |
| Collector | Buffers, changes, and spreads data | One more service, without a need today. It can be added later by changing an address |
| Keep all errors | An error always has its trace | Needs the collector. The log line of a request already has its route, attempts, and outcome |
| Prometheus client | Well known | Go and .NET would work in two different ways |

With push, data is lost while Prometheus is away. We accept that, because metrics are not the ledger.

## Implementation

- **Gateway:** [`metrics.go`](../../gateway/internal/server/metrics.go) has all instruments, and [`telemetry.go`](../../gateway/cmd/gateway/telemetry.go) decides where they are sent. A label comes from a constant or from the policy in force, never from text of a client. An unknown model is counted as `none`.
- **Control plane:** [`Telemetry.cs`](../../control-plane/src/ControlPlane/Telemetry.cs) switches on the meters of .NET and Npgsql, and adds those of the ledger.
- **One trace over both services:** the optional field `trace_parent` in the [usage event](../../contracts/usage/usage-event.schema.json). A broken value is ignored, because telemetry must never cost a charge.
- **Sampling:** one trace in ten, by trace ID, in both services. The flag that a client sends does not count, or anybody could have every request recorded. The entry in the ledger follows the gateway. `OTEL_TRACES_SAMPLER` changes it.
- **No text of a client:** the free text in `tracestate` and the user agent do not get into a trace. The path of a request to the control plane does, with IDs of tenants and keys, because a trace is only for operators.
- **Loss:** both services send in the background. Without a receiver, requests go on, and the gateway logs it at most once a minute.
- **Dashboard and alerts:** in [`deploy/observability`](../../deploy/observability), with tests for each alert.

The list of metrics and alerts is in [Observability, Faults, and Load](../architecture/observability-and-load.md#7a-telemetry).

## Consequences

- The control plane must be replaced before the gateways, because an old one refuses the new field. To go back, replace the gateways first, and wait until no usage event waits.
- Labels have only bounded values, so a metric cannot name the tenant.
