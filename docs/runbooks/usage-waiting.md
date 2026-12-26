# Usage waiting

Usage events stay in Redis: more than 10,000 of them, or one older than 5 minutes. The ledger is behind.

## What clients notice

Nothing yet. Usage reports lag. At 100,000 waiting events, new requests get `503 admission_unavailable`.

## Check first

1. Panel **Usage events waiting** and panel **Age of the oldest usage event**. Is it growing or shrinking?
2. `docker logs --since 15m tollgate-full-control-plane-1 2>&1 | grep -E 'Usage events|usage events|usage_rejects'`
   `Usage events do not reach the ledger, and wait:` names `Redis` or `PostgreSQL`.
3. `docker ps -a --filter label=com.docker.compose.project=tollgate-full`
   Is the control plane or PostgreSQL stopped or paused?
4. `docker exec tollgate-full-redis-1 sh -c 'REDISCLI_AUTH="$(cat /run/secrets/redis-password)" redis-cli XLEN usage-events'`
   The number that waits now.
5. `docker exec tollgate-full-postgres-1 pg_isready -U tollgate_app -d tollgate`

## Causes and what to do

| You see | Cause | Do |
| --- | --- | --- |
| Log names `PostgreSQL` | Database down, paused, full, or locked | `docker unpause` or repair it. Events are stored when it is back |
| Log names `Redis` | The control plane cannot use Redis, maybe missing rights of its user | Check the [rights](../../control-plane/README.md#revoke-quickly) |
| No log lines, control plane stopped | No worker | `docker start tollgate-full-control-plane-1` |
| `ConnectionStrings:Redis is not set` | Wrong configuration | Set it, and restart the control plane |
| Number shrinks | It is catching up | Wait |
| Number grows while all is healthy | Load is higher than the recorder stores, or a slow comparison | Reduce load. Report it |

## What not to do

- **Never delete or trim the stream `usage-events`.** The events are not in the ledger yet, so the charges would be lost.
- Do not restart or stop Redis or PostgreSQL in the local system. Both lose their data.

## Afterwards

- The log says `Usage events reach the ledger again`, and the number is near 0.
- Look for refused events:
  `docker exec tollgate-full-postgres-1 psql -U postgres -d tollgate -c "SELECT stream_id, reason, recorded_at FROM usage_rejects ORDER BY recorded_at DESC LIMIT 20"`
  A rejected event is not charged. Check each one.
- No correction is needed for events that only waited.
