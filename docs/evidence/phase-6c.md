# Phase 6c Evidence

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
| Deliberate breakage of the new or moved code | `python tests/mutation/run.py <names>` | 43 of 43 caught |

The control plane has no change, so its tests ran only in CI. CI also runs the full list of 213 gateway breakages.

## Acceptance criteria

| Criterion | Tests |
| --- | --- |
| In an outage, attempts stay within the budget (FS-05) | `TestAnOutageIsLeftAlone`: 40 requests, 10 calls of the broken deployment, and no error for the client. `TestTheRetryBudgetIsATenthOfTheRequests`, `TestRetriesStopWhenTheirBudgetIsUsedUp` |
| An account without funds is left at once (FS-06) | `TestAnUselessAccountOpensTheCircuitAtOnce`, `TestAnAccountWithoutFundsOpensForEveryProvider` |
| Recovery starts with a few probes (FS-07) | `TestOneProbeAtATimeUntilThreeSucceed`, `TestAProbeThatSaysNothingMakesRoom`, `TestAProbeAlwaysEnds` |
| Only failures of the provider count | `TestWhatCountsAsAFailure`, `TestAClientThatLeavesSaysNothingAboutTheProvider`, `TestASlowClientIsNotTheFaultOfTheProvider` |
| No decision leads to an open circuit | `TestNoDecisionBreaksAHardRule`, now with random circuits too |
| The client hears when to come back, and is not blamed | `TestWhenEveryCircuitIsOpenTheClientHearsWhenToComeBack`, `TestAnOpenCircuitIsNotBlamedOnTheRequest` |

The tests of the state run on a fake clock, so they check minutes without waiting.

In the whole-system run, the first deployment refused the credential. All 20 requests succeeded, and it was called once.

## Found along the way

An independent review found four important defects. All are fixed, with tests:

- **Anthropic's answer for an empty account, 402, did not open the circuit.** Only the 429 of OpenAI did.
- **A burst could close a healthy deployment.** 10 quick refusals were compared with nothing, because 90 answers were still on their way. Running calls count now.
- **Old streams that broke were failures without a call.** They could open the circuit while all new calls worked.
- **Clients that read slowly could open the circuit for all tenants,** because the provider gave up on them.

It also led to smaller changes. An old outage is forgotten, and a retry that a limit refuses no longer uses the budget. Six broken versions of the code passed the tests, and none does now.

## A mistake in Phase 6b

Pull request 10 was merged although one of its checks had failed. The merge command hid the exit code of the check. The failed check was the list of breakages: one of 174 was no longer noticed, because the same rule had moved to a second place. The behavior was right. This phase removes the duplicate, and `forget-uncertain` guards the rule.

## Limits of this evidence

- No call was made to OpenAI or Anthropic.
- The numbers of the circuit and the budget are first values. Phase 7 tests them under load.
