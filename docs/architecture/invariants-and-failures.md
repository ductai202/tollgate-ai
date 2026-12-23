# Invariants and Failure Scenarios

- Status: Approved on 2026-12-24
- Date: 2026-12-23

Each invariant needs a test that **fails when the invariant is broken**. A test counts only after it has been seen failing against a deliberately broken version.

## Invariants

| ID | Invariant | Main test | Phase |
| --- | --- | --- | --- |
| INV-01 | A tenant can never read or change another tenant's resources | Every admin endpoint called with another tenant's IDs. Direct SQL under row-level security | 4 |
| INV-02 | A deployment outside the tenant's policy, region, or retention rules is never called | Property test over random policies and health states | 6 |
| INV-03 | An invalid, expired, or revoked key never authorizes a request, within the documented revocation bound | Key-state table test, plus revocation timing | 2, 4, 5 |
| INV-04 | Concurrent admission never pushes counted usage past a limit | Many clients on several replicas against one small limit | 5 |
| INV-05 | Processing a settlement more than once charges once | Redelivered and reordered usage events | 5 |
| INV-06 | A partial stream is never reported as complete | Provider disconnect injected at every event boundary | 2, 3 |
| INV-07 | Output from two attempts never appears in one response | Fake providers with distinct output, failures at each stage | 6 |
| INV-08 | An attempt with an unknown outcome is recorded as uncertain, never as free or successful | Timeout after send. Kill the gateway mid-request | 5 |
| INV-09 | Control-plane outage follows the freshness table | Stop the control plane and advance the clock past each limit | 4 |
| INV-10 | Credentials, keys, and prompt content never reach logs, traces, or metric labels | Send canary strings, then scan all telemetry | 2 onward |
| INV-11 | A request field is honored or rejected, never dropped | Test generated from the field list in the OpenAI specification | 2, 3 |
| INV-12 | No provider call starts without a reservation for that attempt | Compare the fake provider's call log with reservations | 5 |
| INV-13 | Every request records the policy version that governed it | Trace and ledger assertion, including during a snapshot swap | 2, 5 |
| INV-14 | The gateway never executes a tool, nor replays an attempt whose tool call reached the client | Disconnect during a streamed tool call | 3, 6 |

## Failure scenarios

### Provider and stream

| ID | Scenario | Expected behavior |
| --- | --- | --- |
| FS-01 | SSE event split across network reads, including inside a UTF-8 character | Reassembled correctly |
| FS-02 | Provider disconnects after the first token | Error object, no `[DONE]`, ledger marked partial |
| FS-03 | Connection open but silent | Idle timeout. Classified as uncertain |
| FS-04 | Long reasoning before the first visible token | Keep-alive comments. Provider events count as progress, so there is no false timeout |
| FS-05 | Repeated 429s | Backoff honors `Retry-After`, the retry budget caps attempts, and the circuit opens |
| FS-06 | Provider account out of quota | Circuit opens at once. No retry on that deployment |
| FS-07 | Provider recovers | Limited probes, then normal traffic, with no surge |
| FS-08 | Usage missing at the end of a stream | Settled as `estimated` |
| FS-09 | Malformed or oversized event | Upstream cancelled. Terminal error |

### Client

| ID | Scenario | Expected behavior |
| --- | --- | --- |
| FS-10 | Client disconnects mid-stream | Upstream cancelled promptly, lease released, usage estimated, no goroutine leak |
| FS-11 | Client reads slowly or stops reading | Memory stays bounded. Disconnected at the write timeout |
| FS-12 | Client deadline shorter than the provider's latency | Deadline is propagated. No attempt starts that cannot finish |

### Platform

| ID | Scenario | Expected behavior |
| --- | --- | --- |
| FS-13 | Gateway killed between reservation and settlement | Reservation expires, is swept to uncertain, and stays counted |
| FS-14 | Redis unreachable | New requests get 503. Active streams finish. Late settlement is retried within limits |
| FS-15 | Redis restarts empty | Missing `hydrated` marker blocks admission until counters are rebuilt |
| FS-16 | Redis fails over and loses recent writes | Loss stays within the documented bound and is found by reconciliation |
| FS-17 | Control plane down for 5, then 20 minutes | Serves as stale, then rejects as expired |
| FS-18 | Invalid or older snapshot published | Rejected. Current one stays active. Alert raised |
| FS-19 | Usage events backlog | Early alert. Admission stops at the hard cap |
| FS-20 | Settlement arrives after the sweep | Becomes an adjustment. The total is correct |
| FS-21 | Rolling deployment with active streams | Drained or explicitly terminated. No silent ending |
| FS-22 | PostgreSQL unavailable | Serving continues. Admin changes fail. Events wait in Redis |
