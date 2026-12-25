# Phase 5b Evidence

- Date: 2026-12-26
- Code: the commit that adds this file
- Environment: Windows 11 laptop. .NET SDK 10.0.405, Go 1.27.5, PostgreSQL 18 and Redis 8 in Docker 24.0.6

These are local runs with the scripted fake provider, except the token measurement below.

## Results

| Check | Command | Result |
| --- | --- | --- |
| Control-plane tests, with a real PostgreSQL and Redis | `dotnet test` in `control-plane/` | 315 of 315 pass |
| Gateway tests, Windows, with a real Redis | `go test ./...` in `gateway/` | Pass |
| Gateway tests, Linux container, with the race detector | `go test -race ./...` | Pass |
| Go lint | `golangci-lint run`, v2.16.0 | 0 issues |
| Whole system in containers | `python tests/e2e/policy.py` | Pass |
| Deliberate breakage of the control plane, 32 cases by hand | One change at a time, then `dotnet test` | All caught |

The full list of gateway breakages runs in CI.

## Acceptance criteria

| Criterion | Tests |
| --- | --- |
| Several gateways never pass a budget together (INV-01) | `TestGatewaysTogetherNeverPassALimit` |
| One attempt is charged once (INV-05) | `TestClosingChargesOnceAndWritesOneEvent`, `Every_attempt_is_charged_once_however_often_and_in_whatever_order_events_arrive` |
| An event leaves Redis only after its row is committed | `An_event_stays_in_redis_until_its_row_is_committed`, `A_crash_after_the_commit…` |
| An unknown outcome is charged at the estimate (INV-08) | `TestChargesWhatWasReallyUsed` |
| A broken event stops nothing | `A_broken_event_is_kept_apart_and_blocks_nothing` |
| Every call to the provider is in the ledger (INV-12) | The whole-system run |

In the whole-system run, a key with a budget of 600 micro-USD spent 451 in 41 requests, from 8 clients at once, and was then refused. The number of ledger entries was the number of calls that the provider logged, also after the control plane had been stopped for some requests.

## Found along the way

An independent review of the finished code found three important defects. All are fixed, and each has a test and a deliberate breakage.

- **One request could use up the month of a whole tenant.** A client could ask for an output of any size and leave, and the estimate stayed charged. More than the context window of the model is now refused.
- **A stream that never reached the provider was charged in some cases,** in 8 of 20 runs.
- **Incomplete numbers from a provider were believed,** so an answer could be free.

It also found that a rotated key starts with a fresh budget, and that the order of an upgrade matters. Both are now [documented](../architecture/limits-and-ledger.md#known-limits).

One gateway test was unstable on a busy machine. Its counters expired while it ran. The test was wrong, not the gateway.

## Token estimates against a real model

The estimate decides how much a request reserves. It was compared with the token counts of one free model through OpenRouter, with one request for each kind of text. The result is estimate divided by real count, so below 1 is too low.

| Text | Ratio |
| --- | --- |
| Digits | 0.91 |
| Chinese | 1.09 |
| Symbols | 1.37 |
| JSON | 1.63 |
| Vietnamese | 1.66 |
| Code | 1.68 |
| English | 1.95 |
| One word | 3.25 |

Other models count differently. [ADR-0012](../adr/0012-token-estimation.md) explains what a low estimate can cost.

## Limits of this evidence

- No call was made to OpenAI or Anthropic, and no invoice was compared.
- Throughput and added delay were not measured.
- An emptied Redis, or a gateway that is killed, is not handled yet. That is Phase 5c.
