# Phase 6b Review Guide

If a provider fails before the client has any output, the gateway now tries again: first with the next deployment of the decision, and otherwise with the same one after a wait. The [design](../architecture/routing-and-resilience.md#6b-more-than-one-attempt) has the table of failures.

## Workflow

![Attempts of one request, each with its own reservation](../architecture/images/phase-6b-attempts.png)

## Reading order

1. [`attempts.go`](../../gateway/internal/server/attempts.go): `run` is the loop, `try` is one call, and `prepareNext` decides if and where another one follows. Start with these three.
2. `afterStatus`, `broken`, and `abort` in the same file: together they are the table of failures.
3. `relayStream` in [`chat.go`](../../gateway/internal/server/chat.go): `heldBack` keeps everything until there is real output.
4. `settle` and `result` in [`reserve.go`](../../gateway/internal/server/reserve.go): what one attempt costs.
5. [`admit.lua`](../../gateway/internal/admission/admit.lua): `first` makes requests per minute count only once.
6. [`attempts_test.go`](../../gateway/internal/server/attempts_test.go): `TestEachFailureIsRepeatedOnlyWhereItMay` is the table again, as a test. It checks the calls, the answer, and the charge.

The [Go guide](go-for-csharp-developers.md#a-loop-that-returns-its-failures) compares the loop with Polly.

## Try it

The fake provider can play a deployment that always fails. Give one a model name such as `fake:{"status":500}`, and put another one behind the same alias. The log line then has both:

```json
{
  "outcome": "completed",
  "deployment": "d_b",
  "attempts": [
    { "deployment": "d_a", "outcome": "provider_error", "provider_status": 500 },
    { "deployment": "d_b", "outcome": "completed", "provider_status": 200 }
  ]
}
```

## Questions to check

- A provider answers 500, and the next one succeeds. What does the tenant pay, and who can correct it?
- A stream has sent only `role: assistant` when the connection breaks. May the gateway try again? And after the name of a tool?
- A tenant may run one request at a time. Why can its request still have three attempts?
- The second attempt does not fit into the budget. What does the client see, and what is in the log?
- The first attempt timed out, and the second got a 503. Why does the client get `x-should-retry: false`?

What was tested is in the [Phase 6b evidence](../evidence/phase-6b.md).
