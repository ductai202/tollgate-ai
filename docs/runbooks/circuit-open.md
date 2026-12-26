# Circuit open

A deployment has been switched off for at least 5 minutes because its calls keep failing.

## What clients notice

- With a fallback in the alias: requests go on, maybe slower or more expensive.
- Without one: `503 no_healthy_deployment` with `retry-after`.

Each gateway has its own circuits.

## Check first

1. Panel **Circuit state**. It names the deployment. 0 is closed, 1 probing, 2 open.
2. `docker logs --since 30m tollgate-full-gateway-1 2>&1 | grep '"msg":"circuit opened"'`
   `account_refused: true` means a refused credential or no funds. `false` means half of at least 10 calls failed.
3. Panel **Provider calls by outcome**. Shows if calls still fail, and if other deployments work.
4. `docker logs --since 30m tollgate-full-gateway-1 2>&1 | grep '{"deployment":"<deployment>","outcome"' | tail -5`
   These requests really called the deployment. The others only list it in `route` as `"refused":"circuit"`.
   `provider_status` shows what the provider answered. `detail` shows other errors.
5. Panel **First calls, retries, fallbacks**. A rise of fallbacks confirms that traffic moved.

## Causes and what to do

| You see | Cause | Do |
| --- | --- | --- |
| `account_refused: true`, status 401 | Wrong or expired credential | Replace the file for its `credential_ref` in `TOLLGATE_CREDENTIALS_DIR`. It is read for each call. No restart |
| `account_refused: true`, another status | The account has no funds or quota | Fix it at the provider |
| Status 429 | Provider rate limit | Wait, or ask the provider for a higher limit |
| Status 403 or 404 | Access or model withdrawn | Change the routing draft and publish it ([how](../../control-plane/README.md#change-the-routing)) |
| Status 5xx, or no status | Provider outage, a silent provider, or the network to it. `duration_ms` near 60000 means silent | Wait. If there is no fallback, publish one |

One request at a time still goes to the deployment as a probe. If the provider is silent, that client waits 60 seconds for an error. This is normal.

After a repair the gateway finds out by itself, within 2 to 3 minutes. The log says `circuit closed`.

## What not to do

- Do not restart the gateway to reset the circuit. It forgets the circuit and sends real requests to the broken deployment again. While the control plane is away, it would also start without any policy.
- Do not add a fallback in a region that the tenant does not allow. The gateway will not use it.

## Afterwards

- `max by (deployment) (tollgate_circuit_state)` is 0 for the deployment. A circuit that nobody uses can stay at 1.
- Failed calls with status 5xx, a timeout, or a lost connection are charged with their estimate. Check `GET /admin/v1/tenants/{tenant}/usage/uncertain`, compare with the provider's invoice, and correct ([how](../../control-plane/README.md#correct-a-cost)).
