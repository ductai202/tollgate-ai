# Redis failed over to a copy that was behind

- Date: 2026-12-26, a simulation on the whole system
- Traffic: 10 requests a second over two gateways, half of them streams
- Fault: the copy of Redis stops copying. 31 seconds later the main Redis dies, and the copy takes its place
- Repeat it: `python tests/e2e/incidents.py redis`

## Summary

Clients got 34 errors in about 4 seconds, and nothing else. The copy had missed 3,355 micro-USD of spending and a revoked key. **The control plane repaired the counter within 12 seconds.** The key stayed refused, because the policy in each gateway knows it too. One charge was lost for good, because it was not yet in the ledger.

| | Result |
| --- | --- |
| Failed requests | 34 of 9,483, all with `admission_unavailable` |
| Slowest answer | 1.1 s |
| Counter repaired | 12 s after the takeover |
| Alert | BudgetCountersRepaired, 53 s after the takeover |
| Charges lost for good | 1 of 9,452 provider calls, 11 micro-USD |

Raw data: [redis.json](data/redis.json).

## Timeline

![Dashboard: a short dip in requests, and one peak in the duration of Redis](images/redis-failover.png)

| Second | What happened |
| --- | --- |
| 0 | Traffic starts |
| 125 | The copy stops copying. A key is revoked: its marker reaches only the main Redis |
| 156 | The main Redis dies. New requests are refused, because nobody can check their budget. One second later the copy takes over |
| 168 | The counter agrees with the ledger again. The revoked key is refused, although its marker is lost |
| 210 | BudgetCountersRepaired fires, and stays for 10 minutes |

## Why it happened

Redis copies its writes later, not at once. A failover can always lose the last ones. The design accepts this, because the ledger in PostgreSQL has the truth: the control plane compares every minute, and at once after its connection to Redis was lost.

The lost charge belongs to a request in the last second before Redis died. Its usage event was only in Redis, and the control plane had not read it yet.

## What the alerts and the runbook missed

- The panel **Refused admissions** showed 0, although 34 requests were refused. The counter did not exist before its first refusal, and Prometheus sees no increase in a counter that begins at 34.
- [Budget counters repaired](../runbooks/budget-counters-repaired.md) said to compare log and ledger, but not how. Its command for Redis also failed, because the container with that name was dead.
- AdmissionUnavailable did not fire. This is right: the outage was shorter than its minute.

## What changed

1. The counters of refusals now exist from the start, with 0 (`TestCountersOfRefusalsExistBeforeTheFirstOne`).
2. The runbook has a command that lists the lost charges. During this incident it found the one that was lost.
3. The runbook says which name to use when another Redis took over.

## Still open

- A lost charge cannot be added to the ledger: the Admin API corrects entries, but does not create them. It stays in the incident report. At this rate, a failover loses less than a second of charges.
- Other counters can also begin above 0, such as the first error of a new kind. They have too many label combinations to create all of them.
