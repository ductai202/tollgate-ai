# Phase 7b Evidence

- Date: 2026-12-26
- Code: the commit that adds this file
- Environment: Windows 11 laptop with 8 CPUs. Go 1.27.5, .NET 10, PostgreSQL 18, and Redis 8 in Docker 24.0.6. Prometheus 3.17.0, Grafana 13.4.1

These are local runs with the scripted fake provider.

## Results

| Check | Command | Result |
| --- | --- | --- |
| Gateway tests, Windows, with a real Redis | `go test ./...`, 156 of them in `internal/server` | Pass |
| Gateway tests, Linux container, with the race detector | `go test -race ./...` | Pass |
| Go lint | `golangci-lint run`, v2.16.0 | 0 issues |
| Control-plane tests, with real PostgreSQL and Redis | `dotnet run --project tests/ControlPlane.Tests` | 386 of 386 pass |
| Alert rules | `promtool test rules alerts_test.yml` | Pass |
| Whole system, routing and limits | `python tests/e2e/policy.py` | Pass |
| Whole system with Prometheus, Jaeger, and Grafana | `python tests/e2e/telemetry.py` | Pass |
| Whole system with faults | `python tests/e2e/faults.py` | Pass |
| Deliberate breakage of the new and changed code | the entries of `tests/mutation/run.py` for it, against the related tests only | All caught |

CI also runs the full list of 248 gateway breakages, and `faults.py`.

What `faults.py` saw in the last run:

| Fault | Result |
| --- | --- |
| Both gateways are replaced, one after the other | 152 streams complete, 60 requests refused by a stopping gateway, none cut. The two streams that were too long ended with `stream_interrupted` |
| Redis stands still 5 times for 0.4 s | 519 requests, no error, the slowest took 0.5 s |
| Redis stands still for 4 s | 12 requests refused, the slowest after 1.0 s. A stream that was running ended well, and was charged later |
| A copy that is 6 s behind takes over | Requests failed for 1.8 s. The counter was right again 9 s later. 32 of 1,529 charges were lost, with 41 requests in the last second. An earlier run lost 8 of 1,611 |

## Acceptance criteria

| Criterion | Where |
| --- | --- |
| Every failure scenario is automated, or has a recorded run | [Failure tests](../architecture/failure-tests.md): 22 scenarios, each with its tests |
| Gateways can be replaced under streaming load without a silent cut (FS-21) | `faults.py rolling` |
| A failover of Redis loses only what was not yet in the ledger (FS-16) | `faults.py failover`, [incident](../incidents/2026-12-26-redis-failover.md) |
| Every alert has a runbook | [11 alerts](../runbooks/README.md) |
| Three incidents are written up from real runs | [Incidents](../incidents/README.md), with raw data and pictures |

## Found along the way

- **A silent provider never opened the circuit.** Every request failed for 7 minutes, with a healthy fallback next to it. Fixed, with tests that failed first.
- **No alert covered it.** ProviderErrors does now.
- **Docker killed gateways after 10 seconds.** They need up to 40 to end their streams. Streams were cut without a word, until the Compose files allowed that time.
- **Short outages were not on the dashboard.** The counters of refusals now exist from the start.
- **A change in the Admin API waits up to 60 seconds** for its 503 when PostgreSQL stands still. The answer is right, so the code stays as it is. The runbook says so.
- **`docker compose start` refuses the control plane** for some seconds after PostgreSQL was paused. The runbook says what to use.

An independent review found no critical defect, but a serious one in the first version of the circuit fix: after late failures, one quick failure could open a healthy circuit. It is fixed, with a test that failed first. The review also corrected the scope of ProviderErrors, one number in a report, and four weak places in `faults.py`.

## Limits of this evidence

- **If an alias gets no streams, its provider goes silent, and all clients leave before 10 minutes, nothing fires.** The circuit does not open either. This needs a decision, see the [review guide](../guides/phase-7b-review.md#for-you-to-decide).
- A provider that goes silent after the first token can keep the circuit closed.
- One client whose requests the provider refuses can trigger ProviderErrors, if it sends more than 10% of the traffic.
- A charge that a failover loses cannot be added to the ledger afterwards.
- UsageWaiting and RevocationWaiting are reported by the control plane. While it is away, only TelemetryMissing fires.
- The second run of the provider incident was made before the correction from the review. The correction does not concern late failures, and unit tests cover both.
- The load of the incidents is 10 requests a second. Load tests follow in 7c.
