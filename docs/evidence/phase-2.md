# Phase 2 Evidence

- Date: 2026-12-24
- Code: the commit that adds this file
- Environment: Windows 11 laptop. Go 1.27.5. Docker 24.0.6 with Linux containers
- Provider: the fake provider only. No real LLM was called

The results below are from local runs. CI later passed on the [pull request](https://github.com/ductai202/tollgate-ai/actions/runs/51412577603) and on [`main`](https://github.com/ductai202/tollgate-ai/actions/runs/51412811726).

## Results

| Check | Command | Result |
| --- | --- | --- |
| Tests, Windows | `go test ./...` in `gateway/` | Pass |
| Tests with race detector, Linux container | `go test -race -count=3 ./...` | Pass, no races |
| Deliberate breakage | `python tests/mutation/run.py` | 29 of 29 caught |
| Lint | `golangci-lint run`, v2.16.0 | 0 issues |
| Known vulnerabilities | `govulncheck ./...`, v1.11.0 | None |
| Image scan, high and critical, fixable | Trivy on `tollgate-gateway` | None |
| Containers working together | `sh tests/e2e/smoke.sh` | Pass |
| `docker compose stop` during a stream | Manual | The stream finished with `[DONE]`, exit code 0 |

## Acceptance tests

Tests are in `gateway/internal/server/acceptance_test.go` unless noted.

| # | Requirement | Test |
| --- | --- | --- |
| 1 | Streaming and non-streaming content match | `TestAcceptance01…` |
| 2 | Any split of the byte stream parses the same | `TestReaderIsIndependentOfReadBoundaries` in `internal/sse`, `TestAcceptance02…` |
| 3 | An interruption at any event boundary is an explicit error | `TestAcceptance03…`, 21 cases |
| 4 | A client disconnect cancels the provider call within 1 s, with no goroutine left | `TestAcceptance04…`, 20 clients |
| 5 | A stalled client does not grow memory and is disconnected | `TestAcceptance05…` |
| 6 | All invalid keys get the same 401 | `TestAcceptance06…` |
| 7 | Unknown and unsupported fields are rejected by name | `TestAcceptance07…`, `TestEveryOpenAIFieldIsHonoredOrRejected` in `internal/api` |
| 8 | Shutdown drains streams or ends them explicitly | `TestAcceptance08…` |
| 9 | No key or prompt content in logs or traces | `TestAcceptance09…` |
| 10 | An unlisted provider host stops startup | `TestRefusesToStartWithUnsafeConfiguration` in `cmd/gateway` |

## Found along the way

- `govulncheck` reported GO-2026-7051 in `golang.org/x/net` v0.63.0. Upgraded to v0.64.0.
- The first breakage run caught 29 of 30. The survivor showed that one line was redundant, because `net/http` already clears the read deadline after the body. The line was removed.

## Limits of this evidence

- Test 5 allows up to 64 MiB of heap and of data taken from the provider, while 2 GiB is on offer. It proves the absence of unbounded buffering, not the exact 64 KiB bound in the design.
- Nothing here measures performance.
- Trace export to a real collector has not been tried. Tests read traces in memory.
- The official OpenAI SDKs have not been run against the gateway. That is part of Phase 3.
- An alias has one deployment, and provider failures are not retried.
