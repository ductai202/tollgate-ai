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

## Consequences

- Redis is a hard dependency for new requests.
- A Redis failover can lose the newest writes. The loss is bounded and reconciled, not prevented.
- Budgets can be exceeded by a documented amount.
- Over-counting is possible while outcomes are uncertain.
- All admission keys must live on one primary. Redis Cluster would need a redesign around hash slots.
