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

Built today: no retry and no fallback. The pieces the rule will use exist:

- `sendEvent` in [chat.go](../../gateway/internal/server/chat.go) records HTTP commit, and `relayStream` sends keep-alive comments and tracks whether any chunk was sent.
- `send` in [upstream.go](../../gateway/internal/server/upstream.go) reports whether the provider may have received the request. `abort` in `chat.go` uses both facts to choose the error.
- The chunk flag is also set by a chunk that holds only the role. Phase 6 must separate that from content commit.
- `retry_uncertain` is read from the snapshot and has no effect yet.

Designed, not built. Planned for Phase 6:

- At most 3 attempts within the client's deadline, with backoff, full jitter, a 10% retry budget per deployment, and circuit breakers. See [Retries, failover, and streaming](../architecture/README.md#retries-failover-and-streaming). One reservation per attempt comes with Phase 5.

## Consequences

- After HTTP commit, errors arrive inside the stream, so clients must handle both forms.
- A default alias will not recover from a first-token timeout. Operators opt in, knowing the cost.
- Provider events with no visible text, such as reasoning, count as progress but not as content.
