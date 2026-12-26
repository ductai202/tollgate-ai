# 0003: Admission in Redis, ledger in PostgreSQL, joined by a Redis stream

- Status: Accepted on 2026-12-24
- Date: 2026-12-23

## Context

Limits must hold across replicas with low latency. Usage must be durable and auditable. The final cost is unknown until a call ends, and sometimes even then.

## Decision

- One Lua script checks and reserves every limit atomically.
- Each provider **attempt** has its own reservation, because each may be billed.
- One script settles the counters and appends the usage event together.
- The control plane moves events into an append-only ledger. A unique constraint makes redelivery harmless.
- Unknown outcomes stay counted at the full reserved amount until reconciled.
- When Redis is unavailable, or its data is missing, admission fails closed.

## Alternatives considered

- **PostgreSQL for admission.** Strongest consistency, but popular budgets become contended rows on the request path.
- **Local limits with periodic sync.** Survives a Redis outage but cannot promise a bound across replicas.
- **RabbitMQ or Kafka for usage events.** Durable and familiar, but the counter update and the publish would no longer be atomic, and it adds a system to operate. Reconsider if several independent consumers or long replay are needed.
- **Failing open when Redis is down.** Better availability, but it removes spending control during an incident. It could later be a per-tenant option with a small local allowance.

## Advantages

- A limit is checked and reserved in one step, so replicas cannot both spend the same remaining budget.
- A rejected request consumes nothing, because the script checks every limit before it changes any.
- The counter and the usage event change together. There is no second write that can fail on its own.
- A redelivered event cannot charge twice, and there is no message broker to operate.

## Trade-offs

| Alternative | What it does better | Why we did not choose it |
| --- | --- | --- |
| PostgreSQL for admission | Strongest consistency and one system less | Popular budgets become contended rows on every request |
| Local limits with periodic sync | Keeps serving when Redis is down | No bound across replicas |
| RabbitMQ or Kafka | Replay and several independent consumers | v1 has one consumer, and atomic settlement would be lost |
| Fail open | Better availability | Spending would be unlimited during an incident |

## Implementation

Built in Phase 5: rates and concurrency (5a), budgets and the ledger (5b), and recovery (5c).

- [admit.lua](../../gateway/internal/admission/admit.lua) checks revocation, concurrency, request rate, token rate, and monthly budgets at three scopes, then reserves for the attempt. [close.lua](../../gateway/internal/admission/close.lua) replaces the estimate by the real tokens and cost, and adds one event to the stream `usage-events`. It does this once for each attempt.
- `admit` and `settle` in [reserve.go](../../gateway/internal/server/reserve.go) call them around the provider call. Without an answer from Redis within a second, the client gets 503.
- [UsageRecorder.cs](../../control-plane/src/ControlPlane/Usage/UsageRecorder.cs) moves the events to `usage_entries`. The database allows one charge per attempt.

- `Sweep` in [admission.go](../../gateway/internal/admission/admission.go) closes the attempts of a lost gateway, at their full estimate. A late close corrects them.
- After it has emptied the stream, the recorder compares the counters with the ledger, every minute, and at once if the mark `hydrated` is missing. Without that mark, or with 100,000 waiting events, admission stops.

The details, and what can still be lost, are in [Limits, budgets, and ledger](../architecture/limits-and-ledger.md#5c-when-things-break).

## Consequences

- Redis is a hard dependency for new requests.
- A Redis failover can lose the newest writes. The loss is bounded and reconciled, not prevented.
- Budgets can be exceeded by a documented amount.
- Over-counting is possible while outcomes are uncertain.
- All admission keys must live on one primary. Redis Cluster would need a redesign around hash slots.
