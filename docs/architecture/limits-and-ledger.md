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

- **Gateway killed.** Its reservation passes its end time. The sweeper closes it as uncertain, at the full amount.
- **A close arrives after the sweep.** Redis remembers closed attempts for 24 hours, so it becomes an adjustment (FS-20).
- **Redis empty.** The `hydrated` marker is missing, so nobody is admitted. The control plane first stores all waiting events, then writes the sums of the ledger to Redis, and last the marker, in one script. The script refuses if a new event arrived in between.
- **Redis lost only the last writes.** The same comparison runs regularly and repairs the counters from the ledger (FS-16).
- **PostgreSQL down.** Events wait in the stream. At a hard cap, admission stops, so no accounting is lost (FS-19).
- **Money held for an unknown outcome** stays held until a platform administrator corrects it, with a reason **(developer)**.

## Changes to the approved design

1. **No `reservations` table in PostgreSQL.** Open reservations live in Redis, and closed attempts in the ledger. A table would only repeat what the event says.
2. **`limits` has nullable values.** "No limit" and "zero" are different.

## Upgrading from 5a

A gateway of 5a refuses a snapshot that contains a budget, because it cannot enforce it. A gateway of 5b blocks every tenant without one. So the order matters:

1. Migrate the database and replace the control plane.
2. Set the monthly budget of every tenant. From now on, old gateways keep their last snapshot, for at most 15 minutes.
3. Replace all gateways within these 15 minutes.

## Known limits

- Between 5a and 5c there is no protection against an emptied Redis: rates start again from full, and in 5b, budgets from zero.
- An emptied Redis also forgets revocation markers. The snapshot is then the only protection, which takes a few seconds, or up to 15 minutes if a gateway cannot reach the control plane.
- A crashed gateway holds its concurrency leases for up to 11 minutes. The same happens when Redis is away for more than a minute after a request ends.
- Changing a limit does not empty the buckets. A larger bucket fills up at the new rate. Requests that started under the old limit give no tokens back to the new one, which evens out within a minute.
- During the overlap of a rotation, the old and the new key each have the key's full limits. A monthly budget starts from zero with each rotation, because the new key has a new ID. Those of the project and tenant still hold, so set a budget there if it must not be passed.
- `GET /v1/models` checks the key against the snapshot only. So a revoked key can still read the names of its models for some seconds, but it cannot call one.
- In an outage of Redis, each gateway keeps at most 1,000 finished requests that wait to be closed. The rest keep their lease until it ends, and their cost stays reserved until the end of the month. They have no entry in the ledger. The same is true for the open requests of a crashed gateway. The sweeper of 5c closes both.
- Estimates can be too low for some text. The bucket then goes below zero, and a budget can be passed by that error. ADR-0012 has the measurement.
- Redis must be one primary. The scripts use keys that Redis Cluster would spread over several servers.
