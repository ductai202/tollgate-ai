# Limits, Budgets, and Ledger (Phase 5 Design)

- Status: Accepted. The developer chose the points marked **(developer)** on 2026-12-25. The other details are the author's defaults and await review
- Date: 2026-12-25

This page details the approved [admission design](README.md#admission-and-budgets). [ADR-0002](../adr/0002-revocation.md) and [ADR-0003](../adr/0003-admission-and-ledger.md) give the basic reasons.

## Parts

Each part is one pull request **(developer)**.

| Part | Delivers | Done when |
| --- | --- | --- |
| **5a. Rates and revocation** | Limits API, admission script, request and token rates, concurrency, fast revocation | Several gateways under load never pass a limit (INV-04). A revoked key stops within 2 s |
| **5b. Budgets and ledger** | Monthly budgets, one reservation per attempt, usage events, the ledger, a usage report | A repeated event charges once (INV-05). No provider call without a reservation (INV-12). The estimation error is published |
| **5c. Failures** | Sweeper, counter rebuild, corrections by hand, a cap on waiting events | A killed gateway leaves a correct ledger (INV-08, FS-13). An emptied Redis admits nobody until counters are rebuilt (FS-15) |

## Who sets limits **(developer)**

| Scope | Set by | Budget |
| --- | --- | --- |
| Tenant | Platform administrator | Required. A tenant without one is blocked |
| Project, key | Tenant administrator | Optional |

Every request must fit **all** of its scopes, so a project can never use more than its tenant may. A value above the tenant's own is refused when it is entered. If the tenant's value is lowered later, the lower one wins. The values of several projects may add up to more than the tenant's: they are ceilings, not shares.

A missing value means no limit of that kind at that scope. `0` blocks. A rotated key passes its limits on to its successor.

## Rules

1. **Check everything, then change everything.** One script does both, so a refused request consumes nothing, and two gateways cannot take the same remainder.
2. **No provider call without an admission** (INV-12).
3. **Redis unavailable means no new requests.** Running streams go on.
4. **Closing an attempt twice has the effect of closing it once.**
5. **An unknown outcome is counted in full.** It is never free.
6. **Redis time is the only clock** for rates and leases, so gateways with wrong clocks agree.

## Counters

| Limit | How it counts |
| --- | --- |
| Requests per minute | A token bucket. `burst` is its size, or `rpm` if it is not set |
| Tokens per minute | A bucket of one minute's size. The estimate is taken at admission, and corrected at the end. It can go below zero, and then refills first |
| Concurrency | A lease per request. A crashed gateway cannot return it, so it ends by itself after the longest possible request, plus one minute |
| Monthly budget (5b) | `spent + reserved + this request ≤ limit`, by UTC month |

A request whose estimate is larger than the whole token bucket can never pass. It is refused with `x-should-retry: false`.

## Estimating tokens

The gateway has no tokenizer. [ADR-0012](../adr/0012-token-estimation.md) explains why. For input, each digit and symbol of the request counts as one token, and the other text as one token for 3 bytes. Output is the limit that is sent to the provider. The real count replaces the estimate when the answer ends.

## Admission, and what the client sees

| Refused because | Answer |
| --- | --- |
| Key, project, or tenant revoked or disabled | 401 `invalid_api_key` |
| Too many requests at once | 429 `concurrency_limited` |
| Request rate | 429 `rate_limited`, with `retry-after` |
| Token rate | 429 `token_rate_limited`, with `retry-after` |
| Budget (5b) | 429 `budget_exceeded`, `x-should-retry: false` |
| Redis does not answer | 503 `admission_unavailable` |

![Admission before the provider call, and settlement after it](images/phase-5a-admission.png)

The gateway waits at most one second for Redis, and never asks twice: a repeated question could reserve twice. If the answer is lost, it closes the reservation in the background, in case there is one. A question that arrives after its close is refused.

The client does not wait for the closing, but its next request on the same connection does. So a client that sends one request after another never meets its own lease.

## Fast revocation

![A revocation goes through the outbox and a relay to Redis, and through the next snapshot](images/phase-5a-revocation.png)

A revoked key, or a disabled project or tenant, writes a row to `outbox` in the same transaction. A worker in the control plane copies the rows to Redis in order. Enabling again removes the marker. One worker runs at a time, chosen by a PostgreSQL lock, so the order holds with several control planes.

## 5b: from estimate to ledger

![A reservation, its close, and the way of the event into the ledger](images/phase-5b-ledger.png)

The reservation in Redis holds everything that the ledger will need, because the gateway may be gone when the attempt is closed. Closing changes the counters and appends one event to a stream, in one script. The control plane inserts it into `usage_entries`, and deletes it from the stream only after the commit.

| Attempt ended | Charged | `kind` | `basis` |
| --- | --- | --- | --- |
| Provider reported usage | Real tokens | `settlement` | `provider_reported` |
| Complete answer without usage | The estimate, in full | `settlement` | `estimated` |
| Provider surely did not run it | Nothing, and no entry | | |
| Unknown | The estimate, in full | `uncertain_hold` | `estimated` |

`outcome` says how the request ended, for example `completed` or `deadline`. The [event contract](../../contracts/usage/usage-event.schema.json) lists all fields.

**The month.** An attempt counts in the UTC month in which it was reserved, even if it ends in the next one. So a counter never gets back what it did not hold.

**Money.** All amounts are whole micro-USD. A cost is computed once from both token counts, and rounded up.

**Storing events.** One worker in the control plane reads the stream in order, a batch at a time. A PostgreSQL lock lets only one control plane do it.

1. Insert the batch into `usage_entries`. An attempt that is already there is skipped, because each attempt can have only one charge.
2. Commit.
3. Delete the events from the stream.

A crash between 2 and 3 repeats the insert, which changes nothing. An event that cannot be understood, or a different charge for an attempt that has one, goes to `usage_rejects`, unchanged, with an error in the log. It neither blocks the others nor gets lost.

The ledger has no foreign keys to tenants or keys: what was spent must be stored, even if something else is wrong. The application can add entries, but not change or delete them.

**Report.** `GET /admin/v1/tenants/{tenant}/usage` sums one month by day, project, key, model, or deployment. It comes from the ledger, so it can be some seconds behind the counters.

## 5c: when things break

| What happens | What the system does |
| --- | --- |
| A gateway is killed | Its attempts pass their end. Any gateway sweeps them, and charges the estimate as `uncertain_hold` with the outcome `gateway_lost` (FS-13) |
| The gateway was only slow, and closes after the sweep | The difference is written as an `adjustment` (FS-20) |
| Redis is empty | Nobody is admitted until the control plane has rebuilt the counters from the ledger (FS-15) |
| Redis lost its last writes | The regular comparison repairs the counters (FS-16). Charges that were not yet in the ledger are lost, so those of about the last second |
| PostgreSQL is down | Events wait in the stream. At 100,000 of them, admission stops (FS-19) |
| An outcome stays unknown | The estimate stays charged until a platform administrator corrects it, with a reason **(developer)** |

### Comparing Redis with the ledger

`spent` of a scope must always be the sum of its ledger entries, plus the events that still wait in the stream. The recorder makes it so every minute, and at once when the mark `hydrated` is missing.

1. Read how many events were ever deleted from the stream (`entries-added` minus the length). This is the fence.
2. Record a batch as usual. If the batch was full, more events wait, so go on recording and compare later.
3. Otherwise everything up to the last event of the batch is now in the ledger. In the same transaction, sum the ledger for the current month, by tenant, project, and key. If the mark is missing, also read the revocations of the last 24 hours.
4. Run one script. It checks the fence, writes the markers of revoked keys, writes the sums as `spent`, adds the cost of every event that arrived after that last one, and sets `hydrated`. A counter that has such an event but no sum yet starts from zero, because `close.lua` has already counted the event.
5. Commit. Then delete the batch from the stream, as usual.

The script runs before the commit, because it needs two locks: that of the recorder, so nobody else adds waiting events to the ledger, and that of the relay, so no newer change of a marker is undone. If the commit fails, the counters are still right, because the batch is still in the stream.

New events may arrive at any time: before the script, they are in the stream and are added, and after it, `close.lua` adds them to the counter. If another recorder deleted events between steps 1 and 4, the fence has moved. The script then changes nothing, and the next round tries again. It also changes nothing if `hydrated` was there in step 1 and is gone, because then the markers are gone too.

`reserved` is not touched. After a loss, open attempts are forgotten with the rest, and are charged when their gateway closes them.

The markers come back together with `hydrated`, and not a moment later. A gateway can have an old snapshot that still contains a revoked key, for example if the control plane was away as well.

### Correcting by hand

`POST /admin/v1/tenants/{tenant}/usage/corrections` takes a request ID, an attempt number, the right cost, and a reason. It adds an `adjustment` with the difference and the basis `reconciled`, and an audit event. The same cost again confirms the estimate, and takes the attempt off the list. The next comparison brings the counter up to date, within about a minute. For a day after a sweep, an attempt cannot be corrected by hand, because its gateway may still come back with the real cost. `GET /admin/v1/tenants/{tenant}/usage/uncertain` lists the attempts that wait for a correction.

## Changes to the approved design

1. **No `reservations` table in PostgreSQL.** Open reservations live in Redis, and closed attempts in the ledger. A table would only repeat what the event says.
2. **`limits` has nullable values.** "No limit" and "zero" are different.

## Upgrading from an earlier part

A gateway of 5a refuses a snapshot that contains a budget, because it cannot enforce it. A gateway of 5b blocks every tenant without one. So the order matters:

1. Migrate the database and replace the control plane.
2. Set the monthly budget of every tenant. From now on, old gateways keep their last snapshot, for at most 15 minutes.
3. Replace all gateways within these 15 minutes.

Between 5b and 5c, replace the control plane first too. A 5c gateway admits nobody until the control plane has set `hydrated`, and an older control plane cannot read the events of the sweeper.

## Known limits

- The comparison reads all entries of the month, every minute. A million took 0.5 to 0.7 seconds. While it runs, new events wait in Redis. After 5 minutes it gives up, and if Redis was emptied, admission then stays closed. No index or partition helps it yet. Phase 7 measures how large the ledger may become.
- Redis answers nobody else while the script of the comparison runs. With 10,000 counters that was about 50 ms, once a minute. More tenants and keys take longer.
- The comparison repairs only counters that have an entry in the ledger this month, or a waiting event. If the only event of a new key was refused, its counter stays too high until the month ends.
- After a correction by hand, the log also says that counters did not match. So look for a correction first.
- The 24 hours of a lost attempt count from its entry in the ledger. If the event of a late gateway waits longer than that, a correction by hand and the late difference can both count.
- If Redis loses its data after a sweep, a gateway that comes back sends a second charge. It goes to `usage_rejects`, and the estimate stays until someone corrects it.

- An emptied Redis also forgets rates and leases, so these start again from full, and it forgets the cost of the attempts that are open. If a gateway dies as well, these attempts are never charged.
- A gateway with a policy file and Redis has no control plane. So it writes no usage events, and has no ledger. An emptied Redis then starts from zero, because nobody can rebuild the counters.
- If Redis loses only its last writes, for example in a failover, `hydrated` is still there, so lost revocation markers do not come back. Such a key stops with the next snapshot.
- A reservation that cannot be read is moved to `reservations:unreadable`, with an error in the log. Its cost stays reserved until the month ends. Only a defect or a change by hand can cause this.
- A crashed gateway holds its concurrency leases for up to 11 minutes. The same happens when Redis is away for more than a minute after a request ends.
- Changing a limit does not empty the buckets. A larger bucket fills up at the new rate. Requests that started under the old limit give no tokens back to the new one, which evens out within a minute.
- During the overlap of a rotation, the old and the new key each have the key's full limits. A monthly budget starts from zero with each rotation, because the new key has a new ID. Those of the project and tenant still hold, so set a budget there if it must not be passed.
- `GET /v1/models` checks the key against the snapshot only. So a revoked key can still read the names of its models for some seconds, but it cannot call one.
- In an outage of Redis, each gateway keeps at most 1,000 finished requests that wait to be closed. The rest are swept like those of a crashed gateway, so they are charged at their full estimate.
- Estimates can be too low for some text. The bucket then goes below zero, and a budget can be passed by that error. ADR-0012 has the measurement.
- Redis must be one primary. The scripts use keys that Redis Cluster would spread over several servers.
