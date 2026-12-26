# Phase 6b Evidence

- Date: 2026-12-26
- Code: the commit that adds this file
- Environment: Windows 11 laptop. Go 1.27.5, .NET 10, PostgreSQL 18, and Redis 8 in Docker 24.0.6

These are local runs with the scripted fake provider and prepared answers.

## Results

| Check | Command | Result |
| --- | --- | --- |
| Gateway tests, Windows, with a real Redis | `go test ./...` in `gateway/` | Pass |
| Gateway tests, Linux container, with the race detector | `go test -race ./...` | Pass |
| Go lint | `golangci-lint run`, v2.16.0 | 0 issues |
| Whole system in containers | `python tests/e2e/policy.py` | Pass |
| Deliberate breakage of the new or moved code | `python tests/mutation/run.py <names>` | 42 of 42 caught |

The control plane has no change, so its tests ran only in CI. CI also runs the full list of 174 gateway breakages.

## Acceptance criteria

| Criterion | Tests |
| --- | --- |
| Each failure is repeated only where the table allows it, and charged as it says (INV-08) | `TestEachFailureIsRepeatedOnlyWhereItMay`, `TestAProviderThatCannotBeReachedIsReplaced` |
| Output of two attempts never mixes, and a tool call is never repeated (INV-07, INV-14) | `TestOutputOfTwoAttemptsNeverMixes`: four kinds of failure, at seven positions |
| No call without its own reservation, at its own price (INV-12) | `TestEveryAttemptHasItsOwnReservation`, `TestEveryAttemptHasItsOwnPrice` |
| Three attempts at most, within the deadline | `TestAtMostThreeAttempts`, `TestALongWaitIsLeftToTheClient` |
| A request counts once, and needs one concurrency lease (FS-13) | `TestAttemptsShareOneSmallLimit`, with a real Redis |
| The client sees one quiet stream | `TestTheClientSeesOneQuietStreamDuringAWait` |
| Nothing starts for a client that left, or after shutdown | `TestNothingIsRepeatedForAClientThatLeft`, `TestAWaitNeverOutlivesTheRequest`, `TestShutdownEndsAWait` |

In the whole-system run, the cheapest deployment always answered 500. The next one answered the client, and the log had both attempts. The failed one was in the ledger with its full estimate.

## Found along the way

An independent review found no defect in the money or the output. It ran 500 random requests, and each reservation was closed exactly once. It did find these, and all are fixed:

- **Two gaps in the tests.** Nothing checked the price and the credential of a later attempt, or a provider that cannot be reached. The code was right, but a broken version passed.
- **`Retry-After` was ignored** if it was a date, or came with a 500. That was harmless while the gateway only passed it on.
- **An account out of funds was called three times** if the body of its 429 was slow.
- **A client that left during the second admission** was logged as an error of the provider.
- **Long streams held a copy of the prompt** that they no longer needed. With 20 streams of 1.8 MB prompts, the memory went from 110 MB to 74 MB, the same as before this phase.

## Limits of this evidence

- No call was made to OpenAI or Anthropic.
- The memory was measured once, on one laptop.
- The added latency of a fallback was not measured. That is Phase 7.
