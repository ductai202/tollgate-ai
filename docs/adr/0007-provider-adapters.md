# 0007: Provider adapters over plain HTTP

- Status: Proposed
- Date: 2026-12-25

## Context

The gateway must call OpenAI and Anthropic. Their formats differ, and both keep changing. Streaming, cancellation, and retry rules must stay the same for every provider.

The developer chose the API version and the credential source on 2026-12-25.

## Decision

- **An adapter only translates.** It turns a request into bytes and events into chunks. It does no I/O, so timeouts, limits, and cancellation stay in the server.
- **No provider SDK.** The adapters write and read the wire format directly.
- **Anthropic API version `2026-10-21`.** It refuses `temperature` and `top_p` for every model. A snapshot that declares a capability the provider cannot offer stops startup.
- **Credentials come from files.** `TOLLGATE_CREDENTIALS_DIR` holds one file per `credential_ref`. A missing or empty file stops startup.
- **HTTPS only for real providers.** Plain HTTP remains possible only for the fake provider.
- **An answer is complete only when the provider says so.** An unknown stop reason is an error. For Anthropic, the finish reason is sent to the client only after `message_stop`.
- **One conformance suite for all providers.** A new adapter must pass it.

## Alternatives considered

- **Provider SDKs.** Less code, but they retry and buffer by their own rules, which would hide failures the gateway must report.
- **Anthropic's OpenAI-compatible endpoint.** No translation needed, but it ignores some fields silently, which breaks ADR-0005.
- **Anthropic version `2023-06-01`.** Older models would keep `temperature`. Newer models refuse it anyway, so support would vary by model, and an upgrade would still be needed later.
- **Credentials in environment variables.** Simpler to run locally, but easier to leak through process inspection, and easy to confuse with keys already set on a developer machine.

## Advantages

- Timeouts, size limits, and cancellation are written once and apply to every provider.
- An adapter can be tested with bytes alone, without a network or a key.
- No library retries behind the gateway, so each provider call is one the gateway made.
- Provider keys are not in the snapshot or in environment variables.

## Trade-offs

| Alternative | What it does better | Why we did not choose it |
| --- | --- | --- |
| Provider SDKs | Less code, and the vendor follows API changes | Their retries and buffering would hide failures |
| Anthropic's compatible endpoint | No translation to write | It ignores some fields silently |
| Anthropic version `2023-06-01` | Older models keep `temperature` | Support would differ by model, and an upgrade would still come |
| Environment variables for keys | Simpler local setup | Easier to leak or to pick up the wrong key |

## Implementation

Built today (Phase 3):

- `Adapter` and `For` are in [provider.go](../../gateway/internal/provider/provider.go), with [openai.go](../../gateway/internal/provider/openai.go) and [anthropic.go](../../gateway/internal/provider/anthropic.go).
- All I/O is in [upstream.go](../../gateway/internal/server/upstream.go) and [chat.go](../../gateway/internal/server/chat.go).
- `loadCredentials` in [main.go](../../gateway/cmd/gateway/main.go) reads the key files. `validate` in [policy.go](../../gateway/internal/policy/policy.go) enforces HTTPS and capabilities.
- [conformance_test.go](../../gateway/internal/server/conformance_test.go) covers the fake, OpenAI, and Anthropic formats with [hand-written fixtures](../../gateway/internal/server/testdata/README.md).
- `TestLive` in [live_test.go](../../gateway/internal/server/live_test.go) runs only when its variables are set. Results are in the [Phase 3 evidence](../evidence/phase-3.md).

## Consequences

- Clients that send `temperature` get an error on an alias served by Anthropic.
- Changing a credential needs a restart.
- Some conversations that OpenAI accepts are refused for Anthropic, such as one that ends with an assistant message.
- The adapters must be checked again when a provider changes its API. Hand-written fixtures cannot notice such a change. Only the live test can.
