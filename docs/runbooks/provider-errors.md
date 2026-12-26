# Provider errors

More than 10 percent of requests failed for 5 minutes in a call of a provider, and no fallback helped. It is mostly the provider's fault, but not always: our own setup or the requests of one client can cause it too.

## What clients notice

- `502 provider_error`: the provider answered with an error, or could not be reached.
- `502 provider_outcome_unknown`: it went silent. Clients waited 60 seconds for that.
- `503 no_healthy_deployment`: every circuit of the alias is open, the provider limits requests, the account has no funds, or this gateway has no credential for the model.
- `504 deadline_exceeded`: nothing came for 10 minutes. This happens without streaming, where the gateway cannot see silence.
- `stream_interrupted` at the end of a stream: the provider broke off in the middle.

Clients that give up earlier are not counted. **If all of them do, and none uses streaming, this alert stays quiet.** Then only the panels **Active requests** and **Requests by outcome** (`client_cancelled`) show it.

## Check first

1. Panel **Failed requests by error code**. It says which of these it is.
2. Panel **Provider calls by outcome**. It says which deployment fails, and if another one works.
3. Panel **Circuit state**. An open circuit means that the gateway already avoids the deployment.
4. `docker logs --since 10m tollgate-full-gateway-1 2>&1 | grep -E '"error_code":"(provider_error|provider_outcome_unknown|no_healthy_deployment|stream_interrupted|deadline_exceeded)"' | tail -5`
   `attempts` shows each deployment with the status it gave. `detail` shows silence and broken connections. `route` shows which fallbacks were possible.
5. The status page of the provider.

## Causes and what to do

| You see | Cause | Do |
| --- | --- | --- |
| Only one deployment in `route` | The alias has no fallback, or the tenant's region rules exclude it | Publish a fallback that the tenant allows ([how](../../control-plane/README.md#change-the-routing)) |
| `provider sent nothing for too long`, circuit closed | Too few streams to open the circuit: it needs 10 failures in 30 seconds | Give the fallback a better priority, and publish |
| Many `deadline_exceeded` or `client_cancelled`, few streams | The provider is silent, and requests without streaming do not notice it | The same. The circuit does not help here |
| `"refused":"gateway"` in `route` | This gateway may not call the host, or has no credential for it | Check `TOLLGATE_PROVIDER_HOSTS` and `TOLLGATE_CREDENTIALS_DIR` ([how](../../gateway/README.md)) |
| `provider_status` 400 or 422 | One client sends requests that the provider refuses | Find `key_id` in the log, and tell its owner. The provider is fine |
| `provider_status` 401, 402, 403, 404, 429 | Account, access, or limit | [Circuit open](circuit-open.md#causes-and-what-to-do) |

## What not to do

- Do not restart gateways. They forget which deployments fail, and send requests there again.
- Do not lower a budget or a limit to protect the provider. The circuit does that.

## Afterwards

- Panel **Failed requests by error code** is empty again, and circuits are closed.
- If you changed a priority, change it back.
- Calls with an unknown outcome were charged with their full estimate. Check `GET /admin/v1/tenants/{tenant}/usage/uncertain`, compare with the provider's invoice, and correct ([how](../../control-plane/README.md#correct-a-cost)).
