# Routing and Resilience (Phase 6 Design)

- Status: Approved on 2026-12-26. The developer chose the points marked **(developer)** on 2026-12-26. The other details are the author's defaults, approved with the design
- Date: 2026-12-26

This page details the approved [routing](README.md#routing) and [retry](README.md#retries-failover-and-streaming) design. The reasons are in [ADR-0004](../adr/0004-failover-commit-points.md), [ADR-0014](../adr/0014-routing-rules.md), and [ADR-0015](../adr/0015-circuits-and-retry-budget.md).

## Parts

Each part is one pull request, merged when CI is green. Then the developer reviews the phase **(developer)**.

| Part | Delivers | Done when |
| --- | --- | --- |
| **6a. Routing** | Several deployments behind an alias, four strategies, a trace of each decision | Random policies and health never lead to a forbidden deployment (INV-02). The same snapshot, health, and request always give the same decision |
| **6b. Attempts** | Retry, fallback, backoff, content commit | Output of two attempts never mixes (INV-07). A tool call that reached the client is never repeated (INV-14). Every attempt has its own reservation (INV-12) |
| **6c. Circuits** | Circuit breakers, retry budget | In an outage, attempts stay within the retry budget (FS-05). An account without funds is left at once (FS-06). Recovery starts with a few probes (FS-07) |

## Rules

1. **Hard rules come first.** Region, retention, and capabilities filter. Cost, latency, and failures only choose among what is left.
2. **A decision is a pure function** of the snapshot, one view of the health, and the request.
3. **One answer comes from one attempt.**
4. **An unknown outcome is charged in full,** and repeated only if the alias allows it.
5. **An attempt starts only after its own admission.**
6. **Retries must not make an outage worse.**

## 6a: choosing a deployment

![Hard rules filter, health removes, the strategy ranks](images/phase-6a-routing.png)

| Step | Removes | If nothing is left |
| --- | --- | --- |
| 1. Region and retention | What the tenant does not allow | 403 `region_not_allowed` |
| 2. Capabilities | What cannot honor a field of the request | 400 `no_capable_deployment`, naming the field |
| 3. Context window | What is smaller than the requested output | 400, as today |
| 4. This gateway | Host not allowed, or no credential | 503 `no_healthy_deployment`, do not retry |
| 5. Health (6c) | Open circuit | 503 `no_healthy_deployment`, with `retry-after` |

A provider adapter can also refuse a request that its API cannot express. That deployment is then skipped like one without the capability. If another deployment could serve the request, but this gateway cannot use it now, the client gets the 503, because the request is not wrong.

| Strategy | Order |
| --- | --- |
| `static` | Exactly one deployment, as today |
| `priority` | Lowest number first |
| `cost` | Lowest estimated cost of this request first |
| `latency` | Fastest band first |

Ties go to the lower priority number, then to the deployment ID. An alias can have up to 10 deployments.

**Cost** uses the estimated input and the output limit, because the real output is not known.

**Latency** is measured by each gateway on its own requests: time to the first output for streams, and total time for other requests. The two are kept apart. The moving average falls into a band: below 250 ms, 500 ms, 1 s, 2 s, and so on. A small change therefore does not move the traffic. A deployment without a measurement in the last 5 minutes ranks first, so that it gets one.

A call that ends without output gives no measurement. If the deployment has none yet, it is then ranked last for 5 minutes. Otherwise one that never answers would stay first forever. If it has an average, a longer wait raises it, but only an answer renews it. A bad request, and a client that leaves within 250 ms, say nothing about the deployment.

**Trace.** The log line and the span list each deployment of the alias, with the reason why it was left out, or its rank, estimated cost, and band. They contain no credential and no text of the request.

## 6b: more than one attempt

![Attempts of one request, each with its own reservation](images/phase-6b-attempts.png)

| Failure before any output | Same deployment again | Another deployment | Charged |
| --- | --- | --- | --- |
| Request was never sent, because the provider cannot be reached | Yes | Yes | No |
| 429, 503, 529 | Yes, after `retry-after` | Yes | No |
| Account out of funds, 401, 403, 404 | No | Yes | No |
| Other 5xx | Yes | Yes | Estimate, in full **(developer)** |
| Timeout, lost connection, broken answer | Only with `retry_uncertain` | Only with `retry_uncertain` | Estimate, in full |
| 408 | No | No | Estimate, in full, because the provider may have started |
| Other 4xx | No | No | No |
| Client left, deadline, shutdown | No | No | As today |

After the first output, nothing is repeated.

- **At most 3 attempts,** all within the 10-minute deadline of the request.
- **Order.** The next deployment of the decision comes first, without a wait. If there is none, the same one is tried again.
- **The provider's word counts.** If it sends `x-should-retry: false`, the same deployment is not called again. The same holds for a 429 whose body does not arrive within a second, because the account may be out of funds.
- **Wait** before the same deployment: a random time up to 200 ms, then up to 400 ms, but at least `retry-after`. If that is more than 10 seconds, the request fails instead.
- **Content commit.** The gateway holds back a chunk that has only a role. The first chunk with text, a tool call, a refusal, or a finish reason releases it, and ends the chance to repeat. It holds back at most 64 KiB.
- **Keep-alive** comments go on during a wait, so a client sees one quiet stream.
- **One at a time.** The first attempt is cancelled, and its reservation closed, before the next is admitted.
- **Limits.** Requests per minute count a client's request once **(developer)**. Tokens, money, and concurrency count for each attempt.
- **If the next attempt is not admitted,** for example because the budget is used up, the client gets the error of the provider, not one about limits. The log has both.
- **The last error is returned.** If any attempt timed out or lost its connection, the answer also has `x-should-retry: false`.

## 6c: staying away from what is broken

![A circuit opens on failures, and closes after successful probes](images/phase-6c-circuit.png)

Each gateway keeps one circuit for each deployment.

| Setting | Value |
| --- | --- |
| Opens when | At least 10 calls in 30 seconds, and half of them failed |
| Opens at once | Account out of funds, or credential refused (401) |
| Stays open | 15 seconds, then twice as long each time, up to 2 minutes, plus or minus 20% |
| Then | One probe at a time. 3 successes close it, and a failure opens it again. A probe that takes longer than 30 seconds makes room for the next |
| Forgotten | 5 minutes after its wait ended, if no probes decided it |

A failure is a lost connection, 429, 403, 404, 5xx, or a timeout or break of a stream. Other 4xx, clients that leave, the deadline, and shutdown count as neither. A stream counts as a success at its first output, so a long answer does not keep a probe waiting. If it breaks later, it counts as a failure too, unless its client was so slow that the provider had to wait. Calls that are still running count as calls, so a few quick refusals in a burst do not look like an outage. A failure that took longer than the 30 seconds is different: by then, everything in the window is still waiting too. It is compared only with the calls that ended in these 30 seconds.

**Retry budget.** For each deployment, second and third attempts may be at most 10% of its requests in the last minute. A minimum of 10 a minute is always allowed, so that small installations can retry. The budget belongs to the deployment that gets the attempt, also if the first attempt was somewhere else. In the `route`, such a deployment has `"refused":"retry_budget"`.

The two work together. In a full outage with quick errors the circuit opens after about 10 calls. When a provider goes silent, it opens after 60 seconds, when the first 10 streams on a gateway give up within 30 seconds. Then the next deployment becomes the first choice, which needs no retry. In a partial outage with less than half failing, the circuit stays closed, and only the budget helps. Then some clients see the error of the provider.

## Changes to the approved design

1. **401, 403, and 404 may go to another deployment.** The approved table has only a refused credential. A withdrawn model answers 404, and that is a common reason to need a fallback. The client cannot cause it, because the gateway chooses the model name.
2. **No wait before another deployment.** The approved rule waits before every attempt. The wait protects a provider that is in trouble, and the next one is not.
3. **The retry budget has a minimum.** 10% of 5 requests would never allow a retry.

## What can go wrong

| Failure | Defence | Test |
| --- | --- | --- |
| A fallback leaves the allowed region | One decision filters first. Attempts only take from its list | Random policies, health, and failures, compared with a second, simple check |
| Two answers mix | Hold back until content, and stop the old attempt first | Two providers with different text, failing at each event |
| A client pays twice without knowing | Unknown outcomes repeat only if the alias allows it | Each failure of the table, against the calls that the provider saw |
| A retry has no reservation | Admission is inside the loop | Calls of the provider compared with reservations |
| The first attempt holds the only lease | Close it before the next admission | Concurrency limit of 1, with a fallback |
| Retries multiply an outage | Budget and circuit | Provider that always fails, with many clients |
| A repaired provider is flooded | One probe at a time | Recovery under load |

## Upgrade

The order is the opposite of Phase 5: **replace all gateways first.** An old gateway refuses a snapshot with a new strategy, keeps its last one, and stops serving after 15 minutes. Then replace the control plane, and only then publish an alias with several deployments.

## Known limits

- **Some clients see an error when an outage begins.** A deployment that only serves as a fallback has few requests of its own, so it gets 10 retries a minute from each gateway. If 100 requests are running when the first deployment fails, about 90 end with an error. From then on the circuit is open, and new requests go directly to the fallback.
- A request that will be refused by a limit can hold the place of the probe while Redis answers, at most for a second.
- Health is not shared, so each gateway learns about an outage by itself. With few requests per gateway, a circuit may never reach 10 calls.
- There is no load balancing. Equal deployments do not share the traffic, the first one gets it all.
- During an outage with 5xx answers, a tenant's budget holds the estimates of failed attempts until a platform administrator corrects them. One request can hold up to three.
- A request that makes the provider fail with 5xx counts against the circuit, whoever sent it. One tenant can therefore cause a switch to the next deployment for all.
- Only a stream notices a silent provider, after 60 seconds. A request without streaming waits until its deadline, and then nothing may follow. So `retry_uncertain` does not help it against silence. If an alias has only requests without streaming, its circuit never opens for a silent provider. The alert ProviderErrors tells about it after some of them reach the deadline of 10 minutes. If the clients leave before that, nothing tells about it.
- A provider that sends the first token of each stream and then goes silent looks half good: each stream counts as one answer and, 60 seconds later, as one failure. If a few other calls work, the circuit stays closed.
- Between two attempts, another request can take the freed concurrency lease. The request then ends with the error of the first attempt.
- After a fallback inside a stream, the headers cannot change any more. `x-tollgate-warning` can then be missing.
- A deployment that was slow is tried again after 5 minutes, by all requests that arrive before the first result.
- All tenants share the latency of a deployment. One tenant with very short or very long answers, or one that often leaves early, can change the order for all.
- The input estimate is too rough for a hard rule, so a long input can still reach a model with a small window, which refuses it.
- An SDK repeats some errors by itself, on top of the attempts of the gateway.

## Not in this phase

Hedged requests, weighted traffic, shared health, routing by a model, and quality scores. Metrics, dashboards, and alerts come in Phase 7.
