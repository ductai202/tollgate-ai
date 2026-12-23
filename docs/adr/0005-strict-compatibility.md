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

## Consequences

- Some existing clients must remove fields before they work.
- The reasoning warning is a known limitation and belongs in the README.
- Capability data must be maintained as models change.
