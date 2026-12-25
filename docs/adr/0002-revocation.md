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

## Advantages

- The revocation check travels inside the admission call, so it adds no round trip.
- The revocation and its outbox row commit together. A Redis outage at that moment delays the marker but does not lose it.
- There are two paths to the gateway. The snapshot still removes the key if the relay fails.
- A gateway that reconnects reads the current marker. It cannot miss it the way it can miss a published message.

## Trade-offs

| Alternative | What it does better | Why we did not choose it |
| --- | --- | --- |
| Shorter poll interval | No relay, outbox, or marker to build | It gives no bound during a partition |
| Redis publish/subscribe | Simpler than a stored marker | A disconnected gateway never gets the message |
| Ask the control plane per request | No delay after a revocation | A control-plane outage would stop inference |

We accept a short delay, and more moving parts, to keep the control plane off the request path.

## Implementation

Built in Phases 2 to 4: a key is revoked in PostgreSQL, and leaves the next snapshot. `Snapshot.Authenticate` in [policy.go](../../gateway/internal/policy/policy.go) then answers 401, the same as for an unknown key.

Built in Phase 5a:

- [Outbox.cs](../../control-plane/src/ControlPlane/Revocation/Outbox.cs) adds a row in the transaction of the change. Disabling a tenant or project writes `revoked`, and enabling it again writes `restored`.
- [RevocationRelay.cs](../../control-plane/src/ControlPlane/Revocation/RevocationRelay.cs) copies the rows to Redis about every 500 ms, in order. A PostgreSQL lock lets only one control plane send. A marker is `revoked:{key|project|tenant}:{id}` and lives 24 h.
- [admit.lua](../../gateway/internal/admission/admit.lua) checks the markers first. The client sees the same 401 as for an unknown key.

## Consequences

- No extra network call per request.
- The bound depends on the relay and Redis. It is described as fast, never immediate.
- If the relay fails, the snapshot is the backup, bounded at 15 minutes.
- Active streams are not interrupted.
