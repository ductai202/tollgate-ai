# Phase 3 Evidence

- Date: 2026-12-25
- Code: the commit that adds this file
- Environment: Windows 11 laptop. Go 1.27.5. Docker 24.0.6 with Linux containers

**This phase is not accepted yet.** The gateway has not been run against the real OpenAI or Anthropic API, so that criterion stays open. CI later passed on the [pull request](https://github.com/ductai202/tollgate-ai/actions/runs/51803669296) and on [`main`](https://github.com/ductai202/tollgate-ai/actions/runs/51803953025).

## Acceptance criteria

| Criterion | State |
| --- | --- |
| The fake provider and both adapters pass one conformance suite | Pass, but with fixtures **written by hand** from the documentation. The roadmap asks for recorded ones |
| A disconnect at every event boundary is an explicit error (INV-06) | Pass, `TestConformanceCutAtEveryEventBoundary` |
| Every OpenAI request field is honored or rejected (INV-11) | Pass, `TestEveryOpenAIFieldIsHonoredOrRejected`, `TestAnthropicHonorsOrRefusesEveryField` |
| Official OpenAI SDKs complete, stream, call tools, and surface mid-stream errors | Pass, against the fake provider |
| A spend-capped live test is recorded for each provider | **Not done** |

## Results

| Check | Command | Result |
| --- | --- | --- |
| Tests, Windows | `go test -count=1 ./...` in `gateway/` | Pass |
| Tests with race detector, Linux container | `go test -race -count=2 ./...` | Pass, no races |
| Deliberate breakage | `python tests/mutation/run.py` | 49 of 49 caught |
| Lint | `golangci-lint run`, v2.16.0 | 0 issues |
| Known vulnerabilities | `govulncheck ./...`, v1.11.0 | None |
| Image scan, high and critical, fixable | Trivy on `tollgate-gateway` | None |
| Containers working together | `sh tests/e2e/smoke.sh` | Pass |
| OpenAI Python SDK 3.76.1 | `python tests/sdk/check.py` | Pass |
| OpenAI TypeScript SDK 7.82.1 | `node tests/sdk/check.mjs` | Pass |

## Rehearsal of the live test

`TestLive` passed in both API formats through OpenRouter, with the free model `nvidia/nemotron-3.5-lightning:free`: one completion, one stream, and one tool loop each. The traffic went through a local reverse proxy in the test.

This shows that the adapters work with a real model over the internet. It does **not** show that they match OpenAI or Anthropic, because OpenRouter is a third implementation of both formats.

## Found along the way

A review of the first version found these defects. Each has a test that failed before the fix.

- A provider that refused a call and then stalled was reported at random as "outcome unknown". Without streaming, the answer waited for the whole request timeout.
- An Anthropic tool call was passed on after a refusal or a token limit, although it must not run.
- An unknown Anthropic event with an unexpected shape ended a good stream.
- `strict: false` and a missing schema name were dropped without an error.
- `X-Should-Retry: false` was ignored on some 5xx answers.

In one full breakage run, `ignore-openai-error` was caught by an unrelated test, `TestAcceptance04…`, on a busy machine. Alone, it is caught by the intended test. `TestAcceptance04…` then passed 40 times in a row.

## Limits of this evidence

- Hand-written fixtures repeat any mistake in our reading of the documentation.
- Anthropic can report a spending limit as a plain 400. The gateway cannot tell it from a bad request.
- When an Anthropic answer fails, the token counts it reported are not logged, although it may be billed. Phase 5 needs them.
- In a stream, fragments of a tool call are sent before the stop reason is known. Clients must check `finish_reason`.
- Policy accepts `retry_uncertain` and `context_tokens`, but nothing uses them yet.
- A changed credential needs a restart.
- Nothing here measures performance.
