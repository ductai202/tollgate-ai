# Phase 5a Review Guide

Limits that hold across all gateways, and a revocation that works within a second or two. The [design](../architecture/limits-and-ledger.md) gives the rules.

## Architecture

Blue boxes are safeguards.

![Limits travel with the snapshot. Markers travel through the outbox. Both meet in the script in Redis](../architecture/images/phase-5a-architecture.png)

## One request

![Admission before the provider call, and settlement after it](../architecture/images/phase-5a-admission.png)

## One revocation

![The fast path through the outbox and Redis, and the backup through snapshots](../architecture/images/phase-5a-revocation.png)

## Reading order

1. [`admit.lua`](../../gateway/internal/admission/admit.lua) and [`close.lua`](../../gateway/internal/admission/close.lua): the heart of this phase. Check first, then change.
2. [`admission.go`](../../gateway/internal/admission/admission.go): the Go side of the scripts.
3. [`reserve.go`](../../gateway/internal/server/reserve.go): when a request is admitted, and what is charged at the end.
4. `LimitsFor` and `validateLimit` in [`policy.go`](../../gateway/internal/policy/policy.go).
5. [`LimitEndpoints.cs`](../../control-plane/src/ControlPlane/Limits/LimitEndpoints.cs): who may set what.
6. [`Outbox.cs`](../../control-plane/src/ControlPlane/Revocation/Outbox.cs) and [`RevocationRelay.cs`](../../control-plane/src/ControlPlane/Revocation/RevocationRelay.cs): why the order is safe.
7. [`admission_test.go`](../../gateway/internal/admission/admission_test.go), beginning with `TestGatewaysTogetherNeverPassALimit`.

The [Go guide](go-for-csharp-developers.md#calling-a-script-in-redis) explains the new techniques, with C# comparisons.

## A bucket, by example

A key has `rpm` 60 and `burst` 10. The bucket holds 10 requests and gains one each second.

| Time | What happens | Level after |
| --- | --- | --- |
| 0 s | 10 requests at once | 0 |
| 0.4 s | One more. It is refused, with `retry-after: 1` | 0.4 |
| 1 s | One more. It passes | 0 |
| 60 s | Nothing for a long time | 10, not 59 |

## Questions to check

- Can two gateways both take the last place?
- Can a refused request use up a limit?
- What happens to a reservation if the answer of Redis is lost?
- Can "enable" overtake "disable" on the way to Redis?
- Who pays when nobody knows whether the provider did the work?

What was tested is in the [Phase 5a evidence](../evidence/phase-5a.md).
