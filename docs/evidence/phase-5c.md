# Phase 5c Evidence

- Date: 2026-12-26
- Code: the commit that adds this file
- Environment: Windows 11 laptop. .NET SDK 10.0.405, Go 1.27.5, PostgreSQL 18 and Redis 8 in Docker 24.0.6

These are local runs with the scripted fake provider.

## Results

| Check | Command | Result |
| --- | --- | --- |
| Control-plane tests, with a real PostgreSQL and Redis | `dotnet test` in `control-plane/` | 363 of 363 pass |
| Gateway tests, Windows, with a real Redis | `go test ./...` in `gateway/` | Pass |
| Gateway tests, Linux container, with the race detector | `go test -race ./...` | Pass |
| Go lint | `golangci-lint run`, v2.16.0 | 0 issues |
| Whole system in containers, with failures | `python tests/e2e/policy.py` | Pass |
| Deliberate breakage of the control plane, by hand | One change at a time, then the tests of that part | 41 of 41 caught, four of them only after a test was made stricter |

The full list of gateway breakages runs in CI.

## Acceptance criteria

| Criterion | Tests |
| --- | --- |
| The attempts of a killed gateway are charged, and its leases return (FS-13) | `TestSweepChargesWhatNobodyClosed`, and the whole-system run |
| A close after the sweep corrects the charge (FS-20) | `TestALateCloseCorrectsTheSweep` |
| An emptied Redis admits nobody until the budgets are back (FS-15) | `TestNobodyIsAdmittedUntilCountersAreRebuilt`, `BudgetCounterTests`, and the whole-system run |
| Wrong counters are repaired from the ledger (FS-16) | `BudgetCounterTests` |
| Too many waiting events stop admission (FS-19) | `TestTooManyWaitingEventsStopAdmission` |
| Only a platform administrator can correct a cost, with a reason | `CorrectionTests`, `AccessTests` |

In the whole-system run:

- PostgreSQL was paused during three requests. All three were in the ledger afterwards.
- A gateway was killed during a request. The next one charged the estimate. The test moves the end of the reservation, instead of waiting for 11 minutes.
- Redis was stopped and started again without its data. A budget that was used up was still used up, a revoked key was still refused, and the counter was the sum of the ledger. Until the control plane was back, nobody was admitted.

## Time of the comparison

Measured once, on the same laptop with other containers running. PostgreSQL kept its files in memory, so a real disk is slower.

| Step | Data | Time |
| --- | --- | --- |
| Sum the ledger | 1,000,000 entries in the month, 5,000 keys | 0.5 to 0.7 s |
| Write the counters | 10,000 counters | About 50 ms, in which Redis serves nobody else |
| Write the counters | 10,000 counters and 2,000 waiting events | About 65 ms |

## Found along the way

The first version passed its tests. Then an independent review found four important defects, and its fixes led to a fifth. All are fixed.

- **A gateway with a policy file stopped for good after 100,000 requests.** Nobody read its usage events, and too many waiting events stop admission. It now writes none.
- **Each finished request left a mark in Redis for a day instead of an hour.** At 100 requests per second that would be about 1 GB, by calculation. Only swept attempts need the day.
- **No test noticed when the gateway did not wait for `hydrated`.** One now does. The whole-system run also keeps the control plane stopped after Redis is emptied, and checks that 20 requests in a row are refused.
- **A revoked key worked again for a moment.** If Redis was emptied while the control plane was away, gateways had an old snapshot, and admission opened about a second before the revocations were back. The stricter whole-system run found this, not the review. Both now return in one step.
- **Summing a large ledger could time out each time, so admission would stay closed.** The limit is now 5 minutes instead of 30 seconds. No test covers this, and the largest ledger that still works is unknown. It is a [known limit](../architecture/limits-and-ledger.md#known-limits).

The review also led to smaller fixes: one unreadable reservation no longer hides others, and an administrator can confirm an estimate.

## Limits of this evidence

- No call was made to OpenAI or Anthropic.
- One Redis and one PostgreSQL, without replicas. A failover of either was not tested.
- The time from the loss of a large Redis until requests pass again was not measured.
- Load was not tested. That is Phase 7.
