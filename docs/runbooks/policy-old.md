# Policy is old

A gateway has not confirmed its policy for more than 5 minutes. At 15 minutes it refuses every request.

## What clients notice

Nothing yet. After 15 minutes: `503 policy_expired`. Until then, changes do not reach this gateway. While PostgreSQL does not answer, a change in the Admin API can wait 60 seconds for its 503.

**The time you have is 15 minutes minus the age.**

## Check first

1. `curl http://127.0.0.1:18081/policy`
   `age_seconds` and `freshness` say how urgent it is. `problem` says why the last update failed.
2. `docker logs --since 20m tollgate-full-gateway-1 2>&1 | grep -E 'policy update failed|policy freshness changed'`
3. `curl -i http://127.0.0.1:18090/readyz`
   200 means the control plane and its database answer. 503 or no answer means they do not.
4. `docker logs --since 20m tollgate-full-control-plane-1 2>&1 | grep -E 'database is not available|file with the gateway tokens'`
5. `docker ps -a --filter label=com.docker.compose.project=tollgate-full`
   Shows stopped or paused containers.

## Causes and what to do

| `problem` shows | Cause | Do |
| --- | --- | --- |
| `lookup control-plane`, connection refused, or timeout | Control plane is down or unreachable | See step 5. If PostgreSQL is paused too, first `docker unpause tollgate-full-postgres-1`. Then `docker start tollgate-full-control-plane-1`. Not `docker compose start`: for some seconds it calls PostgreSQL unhealthy, and refuses |
| `status 503` | PostgreSQL does not answer | If paused: `docker unpause tollgate-full-postgres-1`. Check `docker logs tollgate-full-postgres-1` |
| `status 401`, or `read the service token` | Service token is wrong or unreadable | Make the gateway and `Gateway:TokenFile` hold the same token ([how](../../control-plane/README.md#connect-a-gateway)) |
| `is older than` or `issued twice` | The control plane database went back, for example to a backup | Ask the owner of the data first. Revocations may be missing in it. A restarted gateway accepts the older version |
| A decode or validation error | The snapshot is not valid for this gateway | Check the gateway and control plane versions. Roll back the last routing change ([how](../../control-plane/README.md#change-the-routing)) |

## What not to do

- **Do not restart gateways while the control plane is away.** Policy is only in memory. A restarted gateway has none and refuses everything at once.
- Do not restart PostgreSQL in the local system. It would lose all data.

## Afterwards

- TelemetryMissing also fires if the control plane is down, and ends with it. UsageWaiting cannot fire in this time, because the control plane reports its number.
- Usage events waited in Redis. Watch panel **Usage events waiting** fall to near 0.
- `/policy` shows `"freshness":"fresh"` and no `problem`.
- Revocations and routing changes made during the outage are now in force.
- Refused requests cost nothing.
