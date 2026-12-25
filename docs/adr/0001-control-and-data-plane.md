# 0001: Separate control and data planes, joined by pulled snapshots

- Status: Accepted on 2026-12-24
- Date: 2026-12-23

## Context

The gateway handles long-lived, highly concurrent streams. Administration is transactional and changes for different reasons. A control-plane outage must not stop inference.

## Decision

Build the data plane in Go and the control plane in .NET. The gateway pulls complete, versioned snapshots over HTTP and serves from memory. It never calls the control plane during a request. Policy older than 15 minutes since the last successful poll is refused.

## Alternatives considered

- **One .NET service.** Simpler, and ASP.NET Core could handle this load. Rejected because learning Go for network-heavy services is an explicit project goal. It is not rejected on performance grounds, since nothing has been measured.
- **Gateway reads PostgreSQL.** Couples two languages to one schema and puts the database on the serving path.
- **Pushing changes over gRPC streams.** Faster updates, but adds connection and ordering logic. The poll interval is acceptable once revocation has its own path.
- **Incremental updates.** Less data at large scale, but partial-state bugs are hard to detect. Reconsider if snapshots exceed about 10 MB.
- **Signed copy in Redis for startup.** Would let new pods start during a control-plane outage, at the cost of key management. Reconsider if that limitation matters in practice.

## Advantages

- A request needs no call to the control plane or a database. The gateway reads policy from its own memory.
- Only the control plane connects to PostgreSQL, so the two languages share a contract, not a schema.
- A snapshot is complete. It is accepted or refused as a whole, so policy is never half applied.
- The gateway can be run and tested from a snapshot file, without a control plane.

## Trade-offs

| Alternative | What it does better | Why we did not choose it |
| --- | --- | --- |
| One .NET service | One toolchain and no cross-language contract | Learning Go is a project goal |
| Gateway reads PostgreSQL | Changes are visible at once | An outage of the database would reach inference. The delay of a poll is acceptable |
| Push over gRPC streams | Faster updates | Polling is simpler, and revocation gets its own path ([ADR-0002](0002-revocation.md)) |

## Implementation

Built today:

- `loadSnapshot` in [main.go](../../gateway/cmd/gateway/main.go) reads one snapshot from a file, for development. Otherwise `Poller` in [poller.go](../../gateway/internal/distribution/poller.go) polls `GET /internal/v1/snapshot` about every 5 s, with jitter and `ETag`.
- `Parse` in [policy.go](../../gateway/internal/policy/policy.go) validates it and refuses unknown fields.
- The format is in [snapshot.schema.json](../../contracts/snapshot/snapshot.schema.json). `TestExampleSatisfiesPublishedSchema` in [policy_test.go](../../gateway/internal/policy/policy_test.go) checks the examples against it.
- `Store` in [store.go](../../gateway/internal/policy/store.go) swaps it atomically. Policy is stale after 30 s and refused with `503 policy_expired` after 15 minutes. See [Architecture](../architecture/README.md#policy-snapshots).
- An invalid or older snapshot is refused. [ADR-0011](0011-policy-distribution.md) describes what happens when only one model cannot work.

## Consequences

- Two toolchains, and a contract that needs its own tests.
- Policy changes take effect within seconds, not instantly.
- New pods cannot start while the control plane is down.
- The 15-minute limit trades outage tolerance against how long outdated policy can remain in force.
