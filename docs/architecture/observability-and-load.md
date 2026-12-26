# Observability, Faults, and Load (Phase 7 Design)

- Status: Approved on 2026-12-26. The developer chose the points marked **(developer)** on 2026-12-26. The other details are the author's defaults, approved with the design
- Date: 2026-12-26

This page details the approved [observability design](README.md#observability). The reasons are in [ADR-0016](../adr/0016-telemetry.md) and [ADR-0017](../adr/0017-load-tests.md).

## Parts

Each part is one pull request, merged when every CI check is green. Then the developer reviews the phase **(developer)**.

| Part | Delivers | Done when |
| --- | --- | --- |
| **7a. Telemetry** | Metrics, one trace from the client to the ledger, a dashboard, alerts | Each alert is tested to fire, and to stay quiet. No canary string is in any metric, trace, or log (INV-10) |
| **7b. Faults** | Missing failure scenarios, runbooks, three incident simulations | Every failure scenario has an automated test, or a recorded manual run |
| **7c. Load** | k6 scripts, a benchmark report with raw data, a comparison with ASP.NET Core | Each quality target has a published result, **also if it misses** |

## Rules

1. **Telemetry never stops a request.** If Prometheus or Jaeger is away, data is lost and requests go on.
2. **Labels are bounded.** No tenant, project, key, or request ID, and no text from a client. An alias counts only if the snapshot has it.
3. **No content and no secrets,** as in the logs.
4. **An alert names something to do.** Each one has a runbook.
5. **Numbers come from runs.** Each result has its commit, machine, command, and raw data.

## 7a: telemetry

![The gateway and the control plane send metrics to Prometheus and traces to Jaeger](images/phase-7a-telemetry.png)

Both services use OpenTelemetry and send their data over OTLP. Prometheus receives metrics directly, and Jaeger receives traces. Without an endpoint in the settings, nothing is sent.

### Metrics of the gateway

| Metric | Labels | Answers |
| --- | --- | --- |
| Requests | alias, stream, outcome, error code | How many requests, and how do they end? |
| Request duration | alias, stream | p50, p95, p99 |
| Active requests | stream | How busy is it? |
| **Gateway overhead** | stream | How much time does the gateway add? |
| Time to first output | deployment | How fast does a provider start? |
| Provider calls | deployment, outcome, kind (first, retry, fallback) | Error rate, retries, fallbacks |
| Provider duration | deployment, stream | Is the provider slow? |
| Circuit state | deployment | Closed, probing, or open? |
| Tokens and cost | alias, deployment, basis | What is used? |
| Real cost divided by estimate | deployment | How good is the estimate? |
| Refused admissions | reason | Which limit stops clients? |
| Redis duration | operation, result | Is Redis slow? |
| Reservations that wait to be closed | none | Does accounting fall behind? |
| Age of the policy | none | How long until it expires? |
| Memory, garbage collection, goroutines | from the OpenTelemetry library | Is something leaking? |

**Request duration** goes until the reservation is closed. That is after the client has its answer, so with a slow Redis it is longer than what the client sees.

**Overhead** is the time from the start of a request until its answer is written, without the time spent in provider calls and in waits between attempts. It includes authentication, routing, and Redis. For a stream it ends at the first output, because later the gateway mostly waits for the provider.

### Metrics of the control plane

| Metric | Answers |
| --- | --- |
| Usage events that wait, and the age of the oldest | Does the ledger fall behind? |
| Events recorded, and events refused | Is a charge missing? |
| Budget counters that were repaired, and times that all were lost | Did Redis lose a part of its data, or everything? |
| Revocations that wait, and the age of the oldest | Does a revoked key still work? |
| HTTP, database, and .NET runtime | Built into .NET and Npgsql, only switched on |

### Traces

The gateway already traces a request and each provider call. New are spans for routing, admission, and settlement, and one for the entry in the ledger.

The ledger is written later, by another service. So the attempt gets an optional field `trace_parent`, which travels through Redis inside the usage event. It holds only the standard trace ID, span ID, and sampling flag.

By default a deployment keeps 10% of the traces, chosen by trace ID, set with the standard variables of OpenTelemetry. Every request keeps its log line with route, attempts, and outcome, so an error without a trace can still be explained.

### Alerts

| Alert | Fires when | Matters because |
| --- | --- | --- |
| Gateway errors | More than 2% of requests fail through our fault, for 5 minutes | Clients see it |
| Provider errors | More than 10% of requests fail because of a provider, for 5 minutes | Clients see it, and no fallback helps. Added after the first incident of 7b |
| Overhead | p99 above 50 ms for 10 minutes | Something is overloaded |
| Circuit open | Longer than 5 minutes, probes included, while calls still fail | Traffic runs on the fallback |
| No admission | Redis cannot be asked for 1 minute | Nobody is served |
| Policy is old | Older than 5 minutes | Everything stops at 15 minutes |
| Usage waits | More than 10,000 events, or 5 minutes old | Admission stops at 100,000 |
| Revocation waits | Older than 30 seconds | A revoked key may still work |
| Counters repaired | At any time without a correction by hand | Redis probably lost data |
| Redis lost everything | At any time | Nobody was served until the counters were back |
| Telemetry missing | Fewer gateways report than expected | We are blind |

The alerts look at the last minute of a state, so a restart that solved the problem also ends the alert. The runbooks come with 7b. The limits are first values. 7c gives them a basis.

## 7b: faults

![Each incident: normal traffic, a fault, detection, runbook, recovery, and a written report](images/phase-7b-incident.png)

First, a table links each of the 22 failure scenarios to its test. Most have one already. These are open:

| Scenario | Today | Added |
| --- | --- | --- |
| FS-16: Redis fails over and loses recent writes | The repair of wrong counters is tested, a real failover is not | A primary with a replica. The replica stops copying, the primary dies, the replica takes over |
| FS-17: control plane away for 20 minutes | Tested with a fake clock | One recorded run in real time |
| FS-21: a gateway stops under streaming load | Tested in one process | Two gateways, one is replaced under load. Kubernetes follows in Phase 9 |
| Slow Redis | Only a stopped Redis | Redis stands still for short moments, during traffic |

Faults use the scripts of the fake provider, and Docker and Redis commands. No new tool is needed.

**Three incidents,** each run for real on the whole system, with dashboard screenshots and a timeline:

1. A provider fails, traffic moves to the fallback, and returns.
2. Redis fails over and loses recent writes. How much money was not counted for a moment, and when was it repaired?
3. The control plane and PostgreSQL are away for 20 minutes. Policy gets old, then expires, and usage waits.

Each report says what happened, what the alert showed, what the runbook missed, and what changed because of it.

## 7c: load

![k6, the gateways, Redis, and the fake providers each have their own CPUs](images/phase-7c-bench.png)

Everything runs on the developer's laptop **(developer)**: 8 CPUs and 7.6 GB for Docker. Each part gets fixed CPUs, so that k6 does not take time from the gateway. The developer's other containers are stopped while it is measured.

| Test | Load | Answers |
| --- | --- | --- |
| Overhead | 500 requests/s, provider answers at once | **NFR-01:** p99 of at most 10 ms added |
| Limit | Rising until it breaks | Where is the limit, and what breaks first? |
| Streams | 1,000 at the same time, on one gateway | **NFR-02:** no error caused by the gateway |
| Slow clients | Many streams that read slowly | **NFR-03:** memory per stream stays bounded |
| Provider sends 429, or does not answer | With and without a fallback | Do attempts stay in the budget? What does the client see? |
| Outage in the middle of 100 requests | One healthy fallback | Is the minimum of 10 retries a minute right? |
| Slow Redis | Redis stands still for short moments | What happens to latency and errors? |
| Several gateways | 1, 2, and 3 | Does it scale? Does one limit hold over all (NFR-06)? |
| Revoked keys | 200 keys, one after the other | **NFR-04:** how long does a revoked key still work? |
| Sizes | 1 KB, 100 KB, and 1 MB | What does size cost? |

- **Steady arrival.** k6 starts requests at a fixed rate, also when the gateway is slow. Otherwise a slow gateway would get less load and look better than it is.
- **Two measurements of the overhead:** the gateway's own metric, and k6 with and without the gateway.
- **Three runs each,** after a warm-up. The report shows all of them, not the best.
- **Fake providers only.** Real ones are never part of a load test.

**Circuit and retry budget.** Their numbers are first values. If the results show that they are wrong, the report proposes new ones, and the developer decides.

**ASP.NET Core (developer).** Two equally small proxies, one in Go and one in ASP.NET Core, do the same work: read the request, replace the model, and forward the answer or the stream. The result compares these two, and not the languages in general.

**If a target misses,** the report says so, with a profile that shows why. A small and clear repair is made in 7c, with the numbers before and after. Anything bigger becomes a proposal.

**Results:** the [benchmark report](../benchmarks/README.md). All targets are met, with one proposal about the retry budget.

## Changes to the approved design

1. **Sampling.** The plan was to keep all errors and slow requests, and to sample the rest. That needs another service, the OpenTelemetry Collector, which holds all traces until they end. The log line of each request already explains its errors, so v1 only samples by trace ID.
2. **The usage event gets one optional field,** `trace_parent`.

## What can go wrong

| Failure | Defence | Test |
| --- | --- | --- |
| Too many label values fill Prometheus | Labels only from fixed lists and from the snapshot | A client sends 1,000 unknown models, and the number of series does not grow |
| A prompt or key reaches telemetry | Fixed fields | Search all metrics, traces, and logs for canary strings |
| Prometheus or Jaeger is away | Sending happens in the background, with a full queue dropping data | Stop both during traffic |
| Telemetry makes requests slow | Measured | Overhead with telemetry on and off |
| An alert never fires | Tests of the rules | `promtool test rules`, with a case that fires and one that does not |
| The load generator is the limit | Own CPUs, and its CPU use is recorded | k6 against the fake provider alone |

## Upgrade

**Replace the control plane first.** An old one refuses a usage event with an unknown field. It would put the event into `usage_rejects`, and the cost would be missing from the ledger. To go back, replace the gateways first, and wait until `tollgate.usage.waiting` is 0.

## Known limits

- Everything shares one laptop. The results show the order of magnitude, and are no promise for a server.
- A stop of Redis is not the same as a slow network.
- Prometheus does not collect the CPU use of containers. The load tests record it with Docker. In a cluster, Phase 9 adds it.
- Metrics do not say which tenant is affected. The logs and the ledger do.
- Alerts are shown in Prometheus and Grafana. Nobody is called, because no on-call service is connected.

## Not in this phase

OpenTelemetry Collector, central logs, an on-call service, real providers under load, and tests that run for hours.
