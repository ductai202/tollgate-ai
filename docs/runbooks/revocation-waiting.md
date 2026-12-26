# Revocation waiting

A revocation (or re-enabling) is older than 30 seconds and not yet in Redis. A revoked key may still work.

## What clients notice

Nothing. The risk is that a revoked key, or a disabled project or tenant, is still accepted. It stops when the gateway gets the next snapshot. If a gateway cannot reach the control plane, that takes up to 15 minutes.

## Check first

1. Panel **Revocations waiting** and panel **Age of the oldest revocation**.
2. `docker logs --since 15m tollgate-full-control-plane-1 2>&1 | grep -E 'Revocations'`
   `Revocations do not reach Redis, and wait:` names `Redis` or `PostgreSQL`.
3. `curl http://127.0.0.1:18081/policy`
   If `freshness` is `fresh`, the gateway already has the revocation from its snapshot.
4. `docker exec tollgate-full-redis-1 sh -c 'REDISCLI_AUTH="$(cat /run/secrets/redis-password)" redis-cli PING'`
5. `docker exec tollgate-full-postgres-1 psql -U postgres -d tollgate -c "SELECT id, topic, created_at FROM outbox WHERE sent_at IS NULL ORDER BY id LIMIT 20"`
   The messages that wait.

## Causes and what to do

| You see | Cause | Do |
| --- | --- | --- |
| Log names `Redis` | Redis down, or the control plane's user may not `SET` or `DEL` `revoked:*` | Repair Redis or the [rights](../../control-plane/README.md#revoke-quickly). The messages are sent by themselves |
| Log names `PostgreSQL` | Database trouble | Repair it |
| `ConnectionStrings:Redis is not set` | Wrong configuration | Set it, and restart the control plane |

## What not to do

- Do not delete rows from `outbox`, or mark them as sent. The revocation would never reach Redis.
- Do not delete `revoked:*` keys by hand. The key would work again until the snapshot removes it.
- Do not restart gateways while the control plane is away. They would start without any policy.

## Afterwards

- The log says `Revocations reach Redis again`, and `max(tollgate_revocations_waiting)` is 0.
- A call with the revoked key gets `401`.
- If the key may have leaked, look for its requests after the revocation time in the usage report (`group_by=api_key`). Those charges are real. A correction is only for a wrong cost.
