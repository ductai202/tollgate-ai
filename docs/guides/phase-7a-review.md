# Phase 7a Review Guide

Both services now send metrics and traces, and there is a dashboard with ten alerts. The [design](../architecture/observability-and-load.md#7a-telemetry) has the lists, and [ADR-0016](../adr/0016-telemetry.md) the reasons.

## Workflow

![The gateway and the control plane send metrics to Prometheus and traces to Jaeger](../architecture/images/phase-7a-telemetry.png)

## Reading order

Gateway:

1. [`metrics.go`](../../gateway/internal/server/metrics.go): every metric, and where its labels come from.
2. `ready` and `waitedSince` in the same file, then their callers in [`chat.go`](../../gateway/internal/server/chat.go): how the overhead leaves out the time of others.
3. [`telemetry.go`](../../gateway/cmd/gateway/telemetry.go): what is sent, how often, and which traces are kept.
4. [`metrics_test.go`](../../gateway/internal/server/metrics_test.go): `TestOverheadIsOnlyOurOwnTime` and `TestAClientCannotAddSeries` first.

Control plane:

5. [`Telemetry.cs`](../../control-plane/src/ControlPlane/Telemetry.cs): the meters, and the span for an entry in the ledger.
6. [`UsageRecorder.cs`](../../control-plane/src/ControlPlane/Usage/UsageRecorder.cs): when something is counted. Only after the commit.

Operation:

7. [`alerts.yml`](../../deploy/observability/alerts.yml) next to its tests in [`alerts_test.yml`](../../deploy/observability/alerts_test.yml).
8. [`telemetry.py`](../../tests/e2e/telemetry.py): the whole system, with one trace over both services and a search for secrets.

The [Go guide](go-for-csharp-developers.md#measuring-what-happens) compares this with `System.Diagnostics.Metrics` and `Activity`.

## Try it

From the root of the repository, with Docker running:

```sh
python tests/e2e/telemetry.py --keep
```

Then open Grafana at <http://127.0.0.1:13000>. Take a `trace_id` from `docker logs tollgate-full-gateway-1`, and paste it into the search field of Jaeger at <http://127.0.0.1:16686>.

## Questions to check

- The provider takes 3 seconds, and Redis 100 milliseconds. What is the overhead?
- A client asks for a new model name in each request. How many series does that create?
- Prometheus is down for an hour. What does a client notice? What is lost?
- An old control plane reads an event with `trace_parent`. What happens, and why must the control plane be replaced first?
- Redis loses everything, or only its last second of writes. Which metric and which alert shows each case?
- A client sends a `traceparent` with the flag "keep this trace". Is it kept?

What was tested is in the [Phase 7a evidence](../evidence/phase-7a.md).
