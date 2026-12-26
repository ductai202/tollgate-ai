# Phase 5c Review Guide

What happens to limits, budgets, and the ledger when a gateway, Redis, or PostgreSQL fails. The [design](../architecture/limits-and-ledger.md#5c-when-things-break) gives the rules.

## Architecture

Blue boxes are new safeguards, or what they protect.

![The sweeper in every gateway, and the worker that compares Redis with the ledger](../architecture/images/phase-5c-architecture.png)

## A gateway that is gone

![Another gateway charges the estimate. A late close corrects it](../architecture/images/phase-5c-lost-gateway.png)

## Redis without its data

![Nobody is admitted until the counters are rebuilt from the ledger](../architecture/images/phase-5c-empty-redis.png)

## Reading order

1. [`admit.lua`](../../gateway/internal/admission/admit.lua): the checks of `hydrated` and of the number of waiting events, before everything else.
2. [`close.lua`](../../gateway/internal/admission/close.lua): the mark `held:`, which tells a late close what was already charged.
3. `Sweep` and `KeepSweeping` in [`admission.go`](../../gateway/internal/admission/admission.go), and their start and stop in [`main.go`](../../gateway/cmd/gateway/main.go).
4. [`BudgetCounters.cs`](../../control-plane/src/ControlPlane/Usage/BudgetCounters.cs): the comparison of Redis with the ledger. `RunBatchAsync` in [`UsageRecorder.cs`](../../control-plane/src/ControlPlane/Usage/UsageRecorder.cs) calls it, and the order there matters.
5. [`CorrectionEndpoints.cs`](../../control-plane/src/ControlPlane/Usage/CorrectionEndpoints.cs): the correction by hand.
6. `newUpstreamClient` in [`upstream.go`](../../gateway/internal/server/upstream.go): a connection to a provider that died silently is now replaced.

The [Go guide](go-for-csharp-developers.md#a-background-worker) compares the background worker with a `BackgroundService`.

## Questions to check

- Why is a lost attempt charged in full, and who can correct it?
- What does a client see while the counters are rebuilt?
- An event arrives while the counters are compared. Can it be counted twice, or not at all?
- Which costs are lost if Redis and a gateway fail together?

What was tested is in the [Phase 5c evidence](../evidence/phase-5c.md).
