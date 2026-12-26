# Phase 7a Evidence

- Date: 2026-12-26
- Code: the commit that adds this file
- Environment: Windows 11 laptop. Go 1.27.5, .NET 10, PostgreSQL 18, and Redis 8 in Docker 24.0.6. Prometheus 3.17.0, Jaeger 2.23.0, Grafana 13.4.1

These are local runs with the scripted fake provider.

## Results

| Check | Command | Result |
| --- | --- | --- |
| Gateway tests, Windows, with a real Redis | the tests of `internal/server`, 150 of them | Pass |
| Gateway tests, Linux container, with the race detector | `go test -race ./...` | Pass |
| Go lint | `golangci-lint run`, v2.16.0 | 0 issues |
| Control-plane tests, with real PostgreSQL and Redis | `dotnet run --project tests/ControlPlane.Tests` | 386 of 386 pass |
| Alert rules | `promtool test rules alerts_test.yml` | Pass |
| Whole system with Prometheus, Jaeger, and Grafana | `python tests/e2e/telemetry.py` | Pass |
| Whole system, routing and limits | `python tests/e2e/policy.py` | Pass |
| Deliberate breakage of the new code | the entries of `tests/mutation/run.py` for it, against the related tests only | 27 of 27 caught |

In the whole-system run there were 293 series of the project. While Prometheus and Jaeger were stopped, every request was answered, and the slowest took 30 ms.

CI also runs the full list of 239 gateway breakages, and the whole-system test with Prometheus, Jaeger, and Grafana.

## Acceptance criteria

| Criterion | Tests |
| --- | --- |
| One trace shows a request up to its entry in the ledger | `telemetry.py`: the trace is read back from Jaeger. `TestATraceShowsEachStep`, `TestTheReservationCarriesTheTrace`, `An_entry_follows_the_decision_of_the_gateway` |
| No secret, no prompt, and no text of a client in telemetry (INV-10) | `telemetry.py` searches all logs, all traces, and all labels that were stored. `With_an_endpoint_metrics_and_traces_arrive_without_secrets` |
| A client cannot create series | `telemetry.py`: 100 invented model names added none. `TestAClientCannotAddSeries` |
| The overhead is only our own time | `TestOverheadIsOnlyOurOwnTime`, `TestAFailedOrSilentProviderIsNotOverhead`, `TestAProviderThatHangsUpIsNotOverhead`, `TestAPauseBeforeARetryIsNotOverhead` |
| A charge is counted once, and only when it is saved | `TestAChargeIsCountedOnce`, and the tests of a failed commit in `TelemetryTests` |
| Telemetry that is away stops nothing | `telemetry.py` stops Prometheus and Jaeger during traffic. `A_collector_that_is_away_stops_nothing` |
| Every alert fires, and stays quiet close to its limit | `alerts_test.yml` |

## Found along the way

The tests of the metrics found an old defect. When a client left during the first admission, the log blamed Redis. It says `client_cancelled` now.

An independent review found no critical defect, but five important ones. All are fixed, with tests that failed first:

- **An alert for a circuit that nobody uses.** One short burst of failures was enough, because a circuit without traffic stays in the state "probing". Calls must still fail now.
- **Alerts went on for 5 minutes after a restart that solved the problem.** Prometheus shows pushed values that long.
- **The loss of all data in Redis raised no alert.** Only a partial loss did. There is a metric and an alert for it now.
- **A client with a newer trace header lost the last span,** and the gateway wrote a usage event that broke our own contract. The charge was right.
- **Weak tests of the overhead and the charges.** Seven broken versions of the code passed. Six are caught now, see below for the seventh.

Smaller ones: text of a client in `tracestate` and the user agent reached the traces, anybody could have every request to the control plane traced, reading the metrics could close a circuit, a hanging Jaeger cost the last metrics at shutdown, one log line could be 1 MB, and the metrics of Npgsql showed the address and user of the database.

## Limits of this evidence

- If the gateway counted the time of writing the first bytes to the client as overhead, no test would notice. Today it does not.
- The first version of the gateway metrics was written before its tests. The deliberate breakages make up for that.
- The limits of the alerts are first values. The load tests of 7c give them a basis.
- The alerts name runbooks that come with 7b.
- After Prometheus itself loses its data, an old repair looks new once, and raises an alert.
- The path of a request to the control plane is in its trace, with IDs of tenants and keys.
