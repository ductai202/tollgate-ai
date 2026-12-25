# 0012: Estimate tokens from bytes, and correct afterwards

- Status: Proposed by the author on 2026-12-25, in the work that the developer delegated. Awaits review
- Date: 2026-12-25

## Context

Limits must be checked before the provider is called, but only the provider knows the real token count. Each provider and model splits text differently, and Anthropic does not publish its tokenizer.

## Decision

Estimate input from the request that goes to the provider: **one token for each digit and ASCII symbol, and one for every 3 other bytes**, rounded up. Assume that the output reaches the limit that is sent to the provider. Replace both with the reported numbers when the attempt ends.

## Alternatives considered

- **Run the provider's tokenizer in the gateway.** Exact for some OpenAI models.
- **Ask the provider to count first.** Anthropic has an endpoint for it.
- **One token for every 3 bytes, whatever they are.** This was the first version. The measurement below showed that it is far too low for digits and symbols.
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
| 3 bytes for all text | Simpler, and closer for plain text | Measured at 0.37 of the real count for digits, and 0.77 for JSON |
| One token for each byte | Almost never too low | About four times too high for English, so small limits would refuse normal requests |

We accept that some text is still estimated a little too low. The real count is charged afterwards, so the error does not add up. It can only let the requests that run at that moment pass a limit.

## Implementation

- `Estimate` in [admission.go](../../gateway/internal/admission/admission.go). The limit that is sent to the provider bounds the output.
- `TestLiveEstimate` in [live_test.go](../../gateway/internal/server/live_test.go) measures the error against a real provider.

### Measured

One model, `nvidia/nemotron-3.5-lightning:free` through OpenRouter, on 2026-12-26. One request for each kind of text. A ratio below 1 is an estimate that is too low.

| Text | First version | Now |
| --- | --- | --- |
| One word | 2.04 | 3.25 |
| English | 1.84 | 1.95 |
| Vietnamese | 1.57 | 1.66 |
| Chinese | 1.04 | 1.09 |
| Go code | 1.21 | 1.68 |
| JSON | 0.77 | 1.63 |
| Digits | 0.37 | 0.91 |
| Symbols | 0.58 | 1.37 |

Other models split text differently. OpenAI and Anthropic were **not** measured.

## Consequences

- **Overspend bound.** Output cannot pass its estimate if the provider obeys the limit. So a budget can be passed only by the input that was estimated too low, in the requests that run at the same moment. In these measurements that was at most 10% of their input cost. It is no guarantee: random letters, rare scripts, or another model can be worse, and a provider can add tokens of its own, for example for tools.
- A client that asks for a large output reserves a large amount, even if the answer is short, and pays all of it if the outcome stays unknown. So a request for more output than the model's context window is refused with 400. A smaller `max_completion_tokens` lets more requests run at once.
- If a better number is needed for one provider, only this function changes.
