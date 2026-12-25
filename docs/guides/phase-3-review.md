# Phase 3 Review Guide

A reading order for the provider adapters. For Go itself, see [Go for C# developers](go-for-csharp-developers.md).

## Architecture

Blue is new in Phase 3. The dashed box is designed, not built.

![Gateway packages, the snapshot and credentials they read, and the providers they call](../architecture/images/phase-3-architecture.png)

Only `internal/server` uses the network. An adapter translates, and nothing else. [ADR-0007](../adr/0007-provider-adapters.md) gives the reasons and trade-offs.

## One request

![The steps of one chat request, with its error, streaming, and non-streaming paths](../architecture/images/phase-3-request-workflow.png)

## One Anthropic stream

![What the gateway does with each type of Anthropic event](../architecture/images/phase-3-anthropic-stream.png)

The gateway sends `[DONE]` on one path only: `message_stop` after a known stop reason.

## Reading order

1. [`provider/provider.go`](../../gateway/internal/provider/provider.go): the interface.
2. [`provider/openai.go`](../../gateway/internal/provider/openai.go): the simple adapter.
3. [`server/chat.go`](../../gateway/internal/server/chat.go): `relay` and `relayStream`, which call the adapter.
4. [`provider/anthropic.go`](../../gateway/internal/provider/anthropic.go): `Encode`, then `Translate`.
5. [`server/conformance_test.go`](../../gateway/internal/server/conformance_test.go): one set of checks for every provider.
6. [`cmd/gateway/main.go`](../../gateway/cmd/gateway/main.go): `loadCredentials`.

## Questions to check

- Can any failure look like a complete answer?
- Is there a request field that is dropped without an error?
- Can a provider key or a provider's error text reach a client or a log?
- Can the client receive a tool call that must not run?

What was tested is in the [Phase 3 evidence](../evidence/phase-3.md).

The images are rendered from the `.mmd` files in [`docs/architecture/images`](../architecture/images). Render them again after a change.
