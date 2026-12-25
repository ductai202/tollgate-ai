# Phase 4c Review Guide

How a published change reaches a running gateway. [ADR-0011](../adr/0011-policy-distribution.md) gives the reasons.

## Architecture

Blue boxes are safeguards.

![The poller asks the control plane, checks the answer, and stores it. Requests read the store](../architecture/images/phase-4c-architecture.png)

## One poll, and one request

![The steps of a poll, for an unchanged, a new, and a broken snapshot](../architecture/images/phase-4c-poll-workflow.png)

The two never wait for each other. The only thing they share is one pointer in memory.

## How long old policy is used

![Four states: missing, fresh, stale after 30 seconds, and expired after 15 minutes](../architecture/images/phase-4c-freshness.png)

A refused snapshot counts as a failed poll. If it renewed the old policy, a gateway could ignore a revocation forever.

## Reading order

1. [`store.go`](../../gateway/internal/policy/store.go): short, and everything else depends on it.
2. [`poller.go`](../../gateway/internal/distribution/poller.go): read `Run`, then `poll`, then `report`.
3. `handle` and `authenticate` in [`exchange.go`](../../gateway/internal/server/exchange.go): one snapshot per request.
4. `chat` in [`chat.go`](../../gateway/internal/server/chat.go): the two checks that switch off one model.
5. `policySource` in [`main.go`](../../gateway/cmd/gateway/main.go): control plane or file.
6. [`SnapshotEndpoint.cs`](../../control-plane/src/ControlPlane/Snapshots/SnapshotEndpoint.cs) and [`GatewayTokens.cs`](../../control-plane/src/ControlPlane/Snapshots/GatewayTokens.cs).
7. [`policy.py`](../../tests/e2e/policy.py): the whole story, from a new key to its revocation.

The [Go guide](go-for-csharp-developers.md) explains `atomic.Pointer`, the background worker, and the fake clock, with C# comparisons.

## Questions to check

- Can a request see two versions?
- Can old policy live longer than 15 minutes?
- Can one wrong model stop a revocation?
- Can a gateway send data to a host that its operator did not allow?

What was tested is in the [Phase 4c evidence](../evidence/phase-4c.md).
