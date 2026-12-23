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

## Consequences

- Two toolchains, and a contract that needs its own tests.
- Policy changes take effect within seconds, not instantly.
- New pods cannot start while the control plane is down.
- The 15-minute limit trades outage tolerance against how long outdated policy can remain in force.
