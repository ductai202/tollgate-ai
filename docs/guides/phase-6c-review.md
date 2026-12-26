# Phase 6c Review Guide

A gateway now stays away from a deployment that keeps failing, and limits how many retries it sends. The [design](../architecture/routing-and-resilience.md#6c-staying-away-from-what-is-broken) has the numbers, and [ADR-0015](../adr/0015-circuits-and-retry-budget.md) the reasons.

## Workflow

![A circuit opens on failures, and closes after successful probes](../architecture/images/phase-6c-circuit.png)

## Reading order

1. [`circuit.go`](../../gateway/internal/server/circuit.go): `enter` gives a permit for one call. `good`, `bad`, and `leave` say how the call went. This file knows nothing about HTTP.
2. `isFailure` and `enter` in [`attempts.go`](../../gateway/internal/server/attempts.go): what counts as a failure, and where a call asks for its permit.
3. `exclude` in [`route.go`](../../gateway/internal/policy/route.go): an open circuit is the last hard rule of a decision.
4. `nobody` in [`routing.go`](../../gateway/internal/server/routing.go): which error the client gets when no deployment is left.
5. [`circuit_test.go`](../../gateway/internal/server/circuit_test.go): the first half tests the state on a fake clock, and the second half the whole gateway.

The [Go guide](go-for-csharp-developers.md#a-permit-that-must-be-returned) compares the permit with `IDisposable`.

## Try it

Put a deployment with the model name `fake:{"status":503}` first in an alias, and a good one behind it. Send 15 requests. All of them succeed. The first ones have two `attempts` in the log. Then this line appears, and the bad deployment has `"refused":"circuit"` in each `route`:

```json
{
  "level": "WARN",
  "msg": "circuit opened",
  "deployment": "d_a",
  "for_ms": 14210,
  "calls": 10,
  "failures": 10,
  "account_refused": false
}
```

## Questions to check

- The circuit is open, and its time is over. Two requests arrive together. What happens to each?
- A stream sent its first words, and then broke. Is that a success or a failure?
- A call started before the outage and ends during the probes. Why must its result not count?
- A tenant sends many wrong requests, and the provider answers 400. Can that open the circuit for others? And 500?
- Every deployment of an alias has an open circuit. Why is 503 right, and 400 wrong?

What was tested is in the [Phase 6c evidence](../evidence/phase-6c.md).
