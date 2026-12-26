# Budget counters repaired or lost

The budget counters in Redis did not match the ledger, or were gone. The control plane has already repaired them. Two alerts lead here.

## Which case is it?

| | BudgetCountersRepaired | RedisDataLost |
| --- | --- | --- |
| What happened | Redis lost a part, for example its last writes in a failover | Redis lost everything |
| Mark `hydrated` | Was still there | Was gone |
| Metric | `tollgate_budget_repaired_total` | `tollgate_budget_lost_total` |
| Log message | `budget counters did not match the ledger, and were repaired` | `Redis had lost its data. The budget counters are back, from the ledger.` |
| Requests | Went on, maybe past a budget | Refused until the counters were back |

A correction by hand also repairs counters. The alert stays quiet for those, if the correction was made in the 10 minutes before.

## What clients notice

- Repaired: nothing. A budget may have been passed for a moment.
- Lost: `503 admission_unavailable` until the rebuild. Rate limits and concurrency start from full again.

## Check first

1. Panel **Budget counters repaired or lost**. It also shows the corrections.
2. `docker logs --since 1h tollgate-full-control-plane-1 2>&1 | grep -E 'budget counters did not match|Redis had lost its data'`
3. `docker exec tollgate-full-redis-1 sh -c 'REDISCLI_AUTH="$(cat /run/secrets/redis-password)" redis-cli EXISTS hydrated'`
   `1` means the counters are complete.
4. `docker ps -a --filter name=tollgate-full-redis`
   A recent start time explains a loss. If another Redis took over, use its name in step 3.
5. Panel **Refused admissions**. `not_rebuilt` shows how long nobody was admitted.

## Causes and what to do

| You see | Cause | Do |
| --- | --- | --- |
| Redis restarted | No persistence, or a crash | Find out why it restarted |
| A failover: the old Redis is gone, and another one has its name | The replica had not copied the last writes | Check the replication. Do the checks under Afterwards |
| A correction more than 10 minutes before | A late repair after a correction | Nothing. Close the ticket |
| Lost, and `hydrated` is still `0` | The rebuild did not finish | [Admission unavailable](admission-unavailable.md) |
| Neither | Someone changed Redis by hand, or a defect | Find the change. Report it |

## What not to do

- Do not edit `budget:*` keys by hand. The control plane writes them from the ledger every minute.
- Do not set `hydrated` by hand. Gateways would admit with empty counters, and lost revocation markers would not come back.
- Do not delete the stream `usage-events`.

## Afterwards

- Each counter equals the ledger plus the waiting events. The control plane checks this every minute, and no new warning appears.
- **Money may be missing.** A usage event that Redis lost before the recorder stored it is in no counter and no ledger. The Admin API can only correct an attempt that is in the ledger. The section below finds them. Record them in the incident report, and compare with the provider's invoice.
- Open requests at the time of the loss are charged when their gateway closes them. If that gateway also died, they are never charged.
- Revocations: after a full loss, the markers of the last 24 hours are written again. After a partial loss, a lost marker does not come back, and the key stops with the next snapshot. Check that recently revoked keys get `401`.

### Find the lost charges

Requests that called a provider are in the log of the gateways. This lists those that are not in the ledger. Wait until panel **Usage events waiting** is near 0, and put in the names of all gateways:

```sh
for name in tollgate-full-gateway-1; do docker logs --since 1h "$name" 2>&1; done \
  | grep '"attempts":\[' | grep -o '"request_id":"[^"]*"' | cut -d'"' -f4 | sort > called.txt
docker exec tollgate-full-postgres-1 psql -U postgres -d tollgate -Atc \
  "SELECT DISTINCT request_id FROM usage_entries" | sort > recorded.txt
comm -23 called.txt recorded.txt
```

Requests of the last few seconds can be in the list for a moment. A request that a provider refused, for example with 429, costs nothing and is always in the list. The log line of each request has its tenant, tokens, and `estimated_cost_micro_usd`.
