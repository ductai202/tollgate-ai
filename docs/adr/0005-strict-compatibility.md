# 0005: Reject what cannot be honored

- Status: Accepted on 2026-12-24
- Date: 2026-12-23

## Context

Providers differ, and models from one provider differ from each other. Some compatibility layers ignore unsupported fields. That makes integration easy and wrong behavior hard to notice.

Anthropic's reasoning blocks are a special case. They should be returned with tool results, but the OpenAI chat format cannot carry them.

## Decision

- A request field is either honored or rejected with an error that names it.
- Capabilities are declared per deployment and used as routing constraints.
- For reasoning blocks, v1 removes **all** of them, never some, and adds a warning header.

## Alternatives considered

- **Ignore unsupported fields, with a warning.** Friendlier, but callers rarely read warnings.
- **Store reasoning blocks in the gateway.** Preserves quality, but makes the gateway stateful and retains model output.
- **Return them in an extension field for the client to send back.** Stateless and faithful, but only for clients that know the extension. This is the preferred next step if Phase 3 tests show a real quality loss.

## Advantages

- A caller learns at once, by name, which field does not work. Nothing fails quietly in production.
- Capability and field checks happen before the provider call, so a refused request costs nothing.
- A field the gateway has never seen is refused by default, not passed on.
- Removing all reasoning blocks keeps the gateway stateless and stores no model output.

## Trade-offs

| Alternative | What it does better | Why we did not choose it |
| --- | --- | --- |
| Ignore with a warning | Existing clients work unchanged | Callers rarely read warnings |
| Store reasoning in the gateway | Keeps quality across tool calls | Adds state and retains model output |
| Extension field for reasoning | Stateless and keeps quality | Only clients that know it benefit. It remains the next option |

We give up easy drop-in use and some quality in multi-step tool use. In return, behavior is predictable.

## Implementation

Built today (Phases 2 and 3):

- `ParseRequest` in [request.go](../../gateway/internal/api/request.go) refuses unknown and unsupported fields. `Requirements` lists the capabilities a request needs, and `route` in [chat.go](../../gateway/internal/server/chat.go) checks them.
- `validate` in [policy.go](../../gateway/internal/policy/policy.go) refuses a capability the provider cannot offer. `Encode` in [anthropic.go](../../gateway/internal/provider/anthropic.go) checks again.
- The warning header is set when an Anthropic request carries earlier tool calls.
- Tests: `TestEveryOpenAIFieldIsHonoredOrRejected` in [request_test.go](../../gateway/internal/api/request_test.go) and `TestAnthropicHonorsOrRefusesEveryField` in [anthropic_test.go](../../gateway/internal/provider/anthropic_test.go).

Designed, not built. Planned for Phase 6: capabilities filter several deployments of one alias. Today an alias has one.

## Consequences

- Some existing clients must remove fields before they work.
- The reasoning warning is a known limitation and belongs in the README.
- Capability data must be maintained as models change.
