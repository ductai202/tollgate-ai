# 0012: Estimate tokens from bytes, and correct afterwards

- Status: Proposed by the author on 2026-12-25, in the work that the developer delegated. Awaits review
- Date: 2026-12-25

## Context

Limits must be checked before the provider is called, but only the provider knows the real token count. Each provider and model splits text differently, and Anthropic does not publish its tokenizer.

## Decision

Estimate input as **one token for every 3 bytes** of the request that goes to the provider, rounded up. Assume that the output reaches the limit that is sent to the provider. Replace both with the reported numbers when the attempt ends.

## Alternatives considered

- **Run the provider's tokenizer in the gateway.** Exact for some OpenAI models.
- **Ask the provider to count first.** Anthropic has an endpoint for it.
- **One token for each byte.** With byte-based tokenizers this is close to an upper bound.

## Advantages

- It is the same for every provider and costs almost nothing.
- JSON structure, tool definitions, and non-English text are counted, because all bytes are.
- English text has about 4 bytes per token, so the estimate is usually too high, which is the safe direction.

## Trade-offs

| Alternative | What it does better | Why we did not choose it |
| --- | --- | --- |
| Provider's tokenizer | Nearly exact | A vocabulary to ship and update for each model, and none exists for Anthropic |
| Ask the provider | Exact, for one provider | One more call and more delay for each request |
| One token for each byte | Almost never too low | About four times too high for English, so small limits would refuse normal requests |

We accept that text with very short tokens, such as random symbols, is estimated too low. The real count is charged afterwards, so the error does not add up. It can only let the requests that run at that moment pass a limit.

## Implementation

- `Estimate` in [admission.go](../../gateway/internal/admission/admission.go). The limit that is sent to the provider bounds the output.
- The error is not measured yet. That is part of Phase 5b.

## Consequences

- A client that asks for a large output reserves a large amount, even if the answer is short. A smaller `max_completion_tokens` lets more requests run at once.
- If a better number is needed for one provider, only this function changes.
