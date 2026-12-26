# Admission unavailable

The gateway cannot check limits in Redis, so it refuses most new requests.

## What clients notice

`503 admission_unavailable` with `retry-after`. Requests that already run go on.

## Check first

1. Panel **Refused admissions**, or:
   `sum by (reason) (rate(tollgate_admissions_refused_total[5m]))`
   The reason is `unavailable`, `not_rebuilt`, or `backlog`.
2. `docker ps -a --filter name=tollgate-full-redis-1`
   Is Redis running and healthy?
3. `docker exec tollgate-full-redis-1 sh -c 'REDISCLI_AUTH="$(cat /run/secrets/redis-password)" redis-cli EXISTS hydrated'`
   `1` means the counters are complete. `0` means Redis lost its data and waits for the control plane.
4. `docker logs --since 15m tollgate-full-control-plane-1 2>&1 | grep -E 'do not reach|not available'`
   For example `Usage events do not reach the ledger, and wait:` with `Redis` or `PostgreSQL`.
5. `docker logs --since 5m tollgate-full-gateway-1 2>&1 | grep '"error_code":"admission_unavailable"' | tail -5`
   `detail` holds the error from Redis.

## Causes and what to do

| You see | Cause | Do |
| --- | --- | --- |
| `unavailable`, Redis stopped | Redis is down | `docker start tollgate-full-redis-1`. It comes back empty, and the control plane rebuilds the counters |
| `unavailable`, Redis runs | Redis is slow, or the gateway cannot reach or log in to it | Read `detail`. Check `docker stats --no-stream`, the network, and that the password file is the one Redis uses. Do not print it |
| `not_rebuilt` | Redis is empty, and the control plane has not rebuilt yet | Make sure the control plane and PostgreSQL run. A rebuild needs both. It starts within a second |
| `not_rebuilt` for minutes | The rebuild fails, or summing a large ledger is slow | Read the control plane log. The sum gives up after 5 minutes and tries again |
| `backlog` | 100,000 usage events wait | [Usage waiting](usage-waiting.md) |

## What not to do

- Do not set `hydrated` by hand. Gateways would admit at once with empty counters, so used budgets could be spent again, and the revocation markers would not be restored.
- Do not restart or empty a Redis that runs (`FLUSHALL`, `FLUSHDB`). Counters and events that are not yet in the ledger are lost.
- Do not delete the stream `usage-events` to clear a backlog. These are charges that the ledger does not have yet.
- Do not restart PostgreSQL in the local system. Its data is in memory, so the ledger would be lost.

## Afterwards

- `EXISTS hydrated` answers `1`, and panel **Refused admissions** shows none of the three reasons.
- After a loss, see [Budget counters repaired or lost](budget-counters-repaired.md).
