# 0004: Allow failover only before content commit

- Status: Accepted on 2026-12-24
- Date: 2026-12-23

## Context

A failed request may still have been processed and billed. Joining two models' partial outputs produces a response that neither model wrote. Reasoning models can also stay silent for a long time, and intermediaries may close an idle connection.

## Decision

Track HTTP commit and content commit separately. Another attempt is allowed only before content commit. Keep-alive comments may commit HTTP earlier without ending the chance to fall back.

Attempts with an uncertain outcome are retried only when the alias opts in, except for an explicit 5xx, which is retried within the normal bounds.

## Alternatives considered

- **Never fall back once headers are sent.** Simpler, but it loses failover exactly for slow reasoning models.
- **Buffer the whole response.** Allows late failover but defeats streaming and makes memory unbounded.
- **Continue from the partial output on another provider.** Changes the meaning of the response and hides the failure.
- **Always retry timeouts.** Higher success rate, but silently doubles cost.

## Advantages

- A slow reasoning model can still be replaced after keep-alive comments have gone out.
- Every answer comes from one attempt, so the client never receives a mix of two models.
- A failure after output is explicit, so a cut answer is not mistaken for a complete one.
- A repeat that may be billed twice happens only when an operator has chosen it, except for an explicit 5xx.

## Trade-offs

| Alternative | What it does better | Why we did not choose it |
| --- | --- | --- |
| No fallback after headers | One error form for clients | Slow reasoning models would lose failover |
| Buffer the whole response | Can fail over at any point | No streaming, and memory is unbounded |
| Continue on another provider | More requests finish | The answer changes meaning without saying so |
| Always retry timeouts | Higher success rate | Cost can double silently |

## Implementation

Built in Phase 6b:

- `run` in [attempts.go](../../gateway/internal/server/attempts.go) is the loop. Each kind of failure says if another attempt may follow, and where. At most 3 attempts run within the client's deadline.
- `relayStream` in [chat.go](../../gateway/internal/server/chat.go) holds back every chunk without output, such as one with only a role. The first text, tool call, refusal, or finish reason is content commit. After 64 KiB it lets go in any case, which also ends the chance to repeat.
- `sendEvent` in `chat.go` records HTTP commit. Keep-alive comments go on while the gateway waits for another attempt.
- `send` in [upstream.go](../../gateway/internal/server/upstream.go) reports whether the provider may have received the request. If it may have, only `retry_uncertain` allows another attempt.
- Each attempt has its own reservation, which is closed before the next one is admitted.
- If any attempt had an unknown outcome, the final error tells SDKs not to repeat the request.

Designed, not built. Planned for Phase 6c: the retry budget and circuit breakers of [ADR-0015](0015-circuits-and-retry-budget.md).

## Consequences

- After HTTP commit, errors arrive inside the stream, so clients must handle both forms.
- A default alias will not recover from a first-token timeout. Operators opt in, knowing the cost.
- Provider events with no visible text, such as reasoning, count as progress but not as content.
