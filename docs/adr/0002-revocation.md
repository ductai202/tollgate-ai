# 0002: Revoke keys through the admission check

- Status: Accepted on 2026-12-24
- Date: 2026-12-23

## Context

Snapshots alone would leave a revoked key usable for one poll interval, and for up to 15 minutes if a gateway cannot reach the control plane. Every request already makes one atomic Redis call for admission.

## Decision

Commit the revocation and an outbox row in PostgreSQL, relay it to a Redis marker, and check the marker inside the admission script. The next snapshot removes the key as well.

Before Redis arrives in Phase 5, revocation relies on snapshots only, and the documentation must say so.

## Alternatives considered

- **Shorter poll interval.** Still not a bound during a partition, and more load.
- **Redis publish/subscribe.** Messages are lost if a gateway is disconnected when they are sent.
- **Checking the control plane per request.** Breaks the separation in ADR-0001.

## Consequences

- No extra network call per request.
- The bound depends on the relay and Redis. It is described as fast, never immediate.
- If the relay fails, the snapshot is the backup, bounded at 15 minutes.
- Active streams are not interrupted.
