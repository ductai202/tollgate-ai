# Phase 5b Review Guide

Monthly budgets that block before the money is spent, and a ledger with one charge for each attempt. The [design](../architecture/limits-and-ledger.md#5b-from-estimate-to-ledger) gives the rules.

## Architecture

Blue boxes are safeguards.

![Budgets are checked in Redis. Events travel through a stream to the ledger in PostgreSQL](../architecture/images/phase-5b-architecture.png)

## The way of one charge

![A reservation, its close, and the way of the event into the ledger](../architecture/images/phase-5b-ledger.png)

## Reading order

1. [`admit.lua`](../../gateway/internal/admission/admit.lua) and [`close.lua`](../../gateway/internal/admission/close.lua): the lines with `spending`, and the event at the end.
2. `result` in [`reserve.go`](../../gateway/internal/server/reserve.go): what is charged, and when nothing is.
3. `Price.Cost` in [`policy.go`](../../gateway/internal/policy/policy.go), and `EstimateInput` in [`admission.go`](../../gateway/internal/admission/admission.go).
4. The [event contract](../../contracts/usage/usage-event.schema.json), then [`UsageEvent.cs`](../../control-plane/src/ControlPlane/Usage/UsageEvent.cs), which reads it.
5. [`UsageRecorder.cs`](../../control-plane/src/ControlPlane/Usage/UsageRecorder.cs): the order of commit and delete.
6. [`UsageEndpoints.cs`](../../control-plane/src/ControlPlane/Usage/UsageEndpoints.cs): the report.
7. The `Ledger` migration: the two unique indexes, and what the application may not do.

The [Go guide](go-for-csharp-developers.md#calling-a-script-in-redis) explains the new techniques, with C# comparisons.

## A budget, by example

A key has a budget of 1,000 micro-USD. A request can cost 300 at most, and really costs 80.

| Step | Spent | Reserved | Next request of 300 |
| --- | --- | --- | --- |
| Start | 0 | 0 | Passes |
| Three requests run | 0 | 900 | Refused: 900 + 300 is more than 1,000 |
| They end | 240 | 0 | Passes |
| Six more, one after another | 720 | 0 | Refused: 720 + 300 is more than 1,000 |

So the last part of a budget often stays unused. That is the price of never passing it.

## Questions to check

- What is charged if the provider does not answer in time?
- Can one attempt be charged twice, if Redis delivers its event twice?
- What happens to events while PostgreSQL is down?
- Who can change an entry of the ledger?
- A client asks for an enormous output and leaves at once. What does that cost its tenant?
- How far can a budget be passed, and why? [ADR-0012](../adr/0012-token-estimation.md) has the measurement.

What was tested is in the [Phase 5b evidence](../evidence/phase-5b.md).
