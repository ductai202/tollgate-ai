# Failure Tests

Which automated test covers each [failure scenario](invariants-and-failures.md#failure-scenarios). The links were made by reading the test code. The [evidence of Phase 7b](../evidence/phase-7b.md) says which of them were run.

**Full** means the tests check the expected behavior. **Partial** means a part of it is not checked.

Where the tests are:

- Go tests: under `gateway/`, named here as `package.Test`. `server`, `sse`, `admission`, and `distribution` are in `gateway/internal/`.
- .NET tests: [`control-plane/tests/ControlPlane.Tests`](../../control-plane/tests/ControlPlane.Tests), named as `Class.Method`.
- End to end: [`tests/e2e/policy.py`](../../tests/e2e/policy.py) and [`tests/e2e/faults.py`](../../tests/e2e/faults.py).
- Recorded by hand: the [incidents](../incidents/README.md).
- Alert rules: [`alerts_test.yml`](../../deploy/observability/alerts_test.yml), named by the case.

## Provider and stream

| ID | Tests | Coverage | Remark |
| --- | --- | --- | --- |
| FS-01 | `sse.TestReaderIsIndependentOfReadBoundaries`, `server.TestAcceptance02ByteByByteStream` | Full | |
| FS-02 | `server.TestAcceptance03InterruptedStreamIsNeverComplete`, `server.TestConformanceCutAtEveryEventBoundary`, `server.TestChargesWhatWasReallyUsed` ("cut after output") | Full | |
| FS-03 | `server.TestProviderFailuresBeforeAnyOutput` ("silent stream"), `server.TestAStreamThatGoesWrongEndsTheProviderCall` ("silent after some output"), `server.TestASilentProviderOpensTheCircuit`, [incident](../incidents/2026-12-26-provider-silent.md) | Full | Only streams. A request without streaming waits until its deadline |
| FS-04 | `server.TestKeepAliveDuringSilence`, `server.TestASlowStreamIsNotMistakenForASilentProvider` | Full | |
| FS-05 | `server.TestEveryFormOfRetryAfterIsHonored`, `server.TestOnlyTheSameDeploymentIsWaitedFor`, `server.TestRetriesStopWhenTheirBudgetIsUsedUp`, `server.TestWhatCountsAsAFailure` | Full | The retry budget is tested with 503, not 429 |
| FS-06 | `server.TestWhatCountsAsAFailure` (no funds: at once), `server.TestEachFailureIsRepeatedOnlyWhereItMay` ("no funds"), `server.TestAnAccountWithoutFundsOpensForEveryProvider` | Full | |
| FS-07 | `server.TestOneProbeAtATimeUntilThreeSucceed`, `server.TestAnOpenCircuitWaitsLongerEachTime` | Full | Tested on the circuit itself, not with traffic through the gateway |
| FS-08 | `server.TestChargesWhatWasReallyUsed` ("answer without usage", "stream without usage") | Full | |
| FS-09 | `sse.TestReaderRejectsOversizedEvents`, `server.TestOversizedProviderOutputIsRefused`, `server.TestAcceptance03InterruptedStreamIsNeverComplete` ("malformed_after"), `server.TestAStreamThatGoesWrongEndsTheProviderCall` ("event that is too large") | Full | |

## Client

| ID | Tests | Coverage | Remark |
| --- | --- | --- | --- |
| FS-10 | `server.TestAcceptance04ClientDisconnectCancelsProvider`, `server.TestAClientThatLeavesIsStillSettled`, `admission.TestClosingReturnsTheLeaseAndTheUnusedTokens` | Full | Lease release is tested apart from the disconnect |
| FS-11 | `server.TestAcceptance05StalledClientIsBoundedAndDisconnected` | Full | |
| FS-12 | `server.TestDeadlineDuringStream`, `server.TestProviderFailuresBeforeAnyOutput` ("slow non-streaming reply"), `server.TestALongWaitIsLeftToTheClient`, `server.TestAcceptance04ClientDisconnectCancelsProvider` | Partial | HTTP has no deadline of the client. When its time is up, it leaves, and the call is cancelled. The gateway's own deadline is checked before the wait for a retry, not before a first attempt |

## Platform

| ID | Tests | Coverage | Remark |
| --- | --- | --- | --- |
| FS-13 | `admission.TestSweepChargesWhatNobodyClosed`, `tests/e2e/policy.py` (`failures`: kills the gateway) | Full | |
| FS-14 | `server.TestARefusedAdmissionNeverReachesTheProvider`, `admission.TestWithoutRedis`, `server.TestSettlementIsTriedAgain`, `server.TestShutdownMakesOneLastAttemptAndSaysWhatIsLeft`, `tests/e2e/policy.py` (`failures`: stops Redis), `tests/e2e/faults.py` (`slow`: a stream ends while Redis is silent, and is charged later) | Full | |
| FS-15 | `admission.TestNobodyIsAdmittedUntilCountersAreRebuilt`, `BudgetCounterTests.After_a_loss_the_counters_are_rebuilt_at_every_scope_and_then_marked`, `BudgetCounterTests.When_redis_is_emptied_under_traffic_the_counters_are_right_again`, `BudgetCounterTests.After_a_loss_nobody_is_admitted_before_the_markers_of_the_last_day_are_back`, `tests/e2e/policy.py` (`failures`) | Full | |
| FS-16 | `tests/e2e/faults.py` (`failover`: a copy that is behind takes over during traffic), `BudgetCounterTests.A_wrong_counter_is_repaired_and_reported_without_its_name`, [incident](../incidents/2026-12-26-redis-failover.md) | Full | Only charges that were not yet in the ledger are lost, so those of about the last second |
| FS-17 | `distribution.TestFreshnessDuringAnOutage`, `distribution.TestTheExactLimits`, `server.TestServesOnlyWithCurrentPolicy`, `tests/e2e/policy.py` (`scenario`: stops the control plane until `stale`), [incident](../incidents/2026-12-26-control-plane-away.md) | Full | The 20 minutes in real time are a recorded run, not a test in CI |
| FS-18 | `distribution.TestKeepsThePolicyInForceWhenAnUpdateIsRefused`, `distribution.TestRefusedUpdatesLetThePolicyExpire`, alert case "one of two gateways has an old policy: fires" | Full | The alert comes when the policy is 5 minutes old, not at once. The log has an error at once |
| FS-19 | `admission.TestTooManyWaitingEventsStopAdmission`, `BudgetCounterTests.Too_many_waiting_events_are_reported_also_without_postgresql`, `TelemetryTests.Waiting_events_and_their_age_are_known_while_the_ledger_is_away`, alert cases "more than 10,000 events: fires" and "oldest event more than 5 minutes: fires" | Full | The cap is tested with a small value, not 100,000 |
| FS-20 | `admission.TestALateCloseCorrectsTheSweep`, `BudgetCounterTests.Events_that_wait_count_once` | Full | |
| FS-21 | `server.TestAcceptance08ShutdownDrainsActiveStreams`, `server.TestAcceptance08ShutdownEndsLongStreamsExplicitly`, `tests/e2e/faults.py` (`rolling`: two gateways are replaced under streaming load) | Full | Kubernetes follows in Phase 9 |
| FS-22 | `UsageTests.While_postgresql_is_away_events_wait_and_none_is_lost`, `StartupTests.Without_a_database_the_api_answers_503`, `tests/e2e/policy.py` (`failures`: pauses PostgreSQL, and tries a change) | Full | A change can wait 60 seconds for its 503 |

## Slow Redis

Not one of the 22 scenarios. The [Phase 7 design](observability-and-load.md#7b-faults) lists it as open.

| Case | Tests | Coverage | Remark |
| --- | --- | --- | --- |
| Redis is slow | `tests/e2e/faults.py` (`slow`), `server.TestASilentRedisIsNotWaitedForLong`, `admission.TestASilentRedisLeavesTheOutcomeOpen`, `admission.TestALostAnswerIsNotAskedAgain` | Full | Pauses of 0.4 s only cost time. During one of 4 s, requests are refused after 1 s |
