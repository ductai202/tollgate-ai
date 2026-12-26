# Phase 7c Evidence

- Date: 2026-12-27
- Code: the commit that adds this file
- Environment: Windows 11 laptop with 8 CPUs. Go 1.27.5, .NET 10, PostgreSQL 18, and Redis 8 in Docker 24.0.6. k6 2.4.0

These are local runs with the scripted fake provider. The measured numbers are in the [benchmark report](../benchmarks/README.md).

## Results

| Check | Command | Result |
| --- | --- | --- |
| Eleven load tests, on a machine with no other work | `python tests/load/run.py` | Ran. Each result has its raw data |
| Gateway tests, Windows, with a real Redis | `go test ./...`, 158 of them in `internal/server` | Pass |
| Gateway tests, Linux container, with the race detector | `go test -race ./...` | Pass |
| Go lint | `golangci-lint run`, v2.16.0 | 0 issues |
| Control-plane tests, with real PostgreSQL and Redis | `dotnet run --project tests/ControlPlane.Tests` | 386 of 386 pass |
| Whole system, routing and limits | `python tests/e2e/policy.py` | Pass |
| Whole system with Prometheus, Jaeger, and Grafana | `python tests/e2e/telemetry.py` | Pass |
| Whole system with faults | `python tests/e2e/faults.py` | Pass |
| Deliberate breakage: profiles without an address | the entry `profiles-always` of `tests/mutation/run.py` | Caught |

CI also runs the full list of gateway breakages. It does not run the load tests.

## Acceptance criteria

| Criterion | Where |
| --- | --- |
| Results for each quality target are published with raw data, including those that miss | [Benchmark report](../benchmarks/README.md): all eight targets, five of them measured in this part |
| No claim about Go without a measurement | Two equal proxies, in the same report |

## Found along the way

- **The first test of slow clients measured nothing.** Docker Desktop read the answers for the clients on Windows, so the gateway never met a slow one. They now run in a container.
- **A client that reads 200 bytes/s is ended after 30 seconds,** although it does read. The report explains why.
- **In the first moment of an outage, a free healthy provider gets only 10 requests.** This follows the approved rule. A change is only proposed.
- Two mistakes in the scripts stopped the first run of two tests. They were measured again.

## Limits of this evidence

- One laptop, with short runs, and k6 on the same machine.
- It is not known if three gateways do more than two. The laptop is too small for that question.
- The memory of the gateway's container grew over three minutes of streams, while its live objects did not. No long run checked where that ends.
