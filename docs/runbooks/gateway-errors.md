# Gateway errors

More than 2 percent of requests failed because of the gateway for 5 minutes: a panic, no usable policy, or Redis could not be asked.

## What clients notice

- `503 policy_expired`: the gateway refuses every request.
- `503 admission_unavailable` with `retry-after`: limits cannot be checked.
- After a panic, the connection breaks without a proper answer.

## Check first

1. Panel **Failed requests by error code**, or in Prometheus:
   `sum by (outcome, error_code) (rate(tollgate_requests_total[5m]))`
   This shows which of the three causes it is.
2. `curl http://127.0.0.1:18081/policy`
   `freshness` must be `fresh`. If it is `stale`, `expired`, or `missing`, read `problem`.
3. `docker logs --since 15m tollgate-full-gateway-1 2>&1 | grep '"outcome":"panic"'`
   Any line is a defect. `operation` and `request_id` say which request.
4. `docker logs --since 15m tollgate-full-gateway-1 2>&1 | grep 'http: panic serving'`
   Shows the stack of the panic.
5. `docker logs --since 15m tollgate-full-gateway-1 2>&1 | grep '"error_code":"admission_unavailable"' | tail -5`
   `detail` holds the error from Redis, if there was one.

## Causes and what to do

| You see | Cause | Do |
| --- | --- | --- |
| `policy_expired` | No confirmed policy for 15 minutes, or none since the start | [Policy is old](policy-old.md) |
| `admission_unavailable` | Redis, or counters not rebuilt, or too many events wait | [Admission unavailable](admission-unavailable.md) |
| `"outcome":"panic"` | A defect in the gateway | Save the log with the stack. Report it. If a new version caused it, go back to the old one |

## What not to do

- Do not restart a gateway that has a valid policy while the control plane is away. Policy is only in memory, so the gateway would start with none and refuse everything.
- Do not restart a gateway with less than 30 seconds to stop. It drains for up to 25 seconds, and then closes its last reservations. If you must restart, run `docker restart -t 40 tollgate-full-gateway-1`, then `docker restart tollgate-full-fake-provider-1`, which shares its network.

## Afterwards

- The share of failed requests (panel **Failed through our fault**) is below 2 percent.
- `/readyz` answers 200.
- A request refused with these errors was not sent to a provider. It normally costs nothing. But if Redis gave no answer and then stayed away for over a minute, a reservation can stay and be charged later with its full estimate (outcome `gateway_lost`).
- A panic after a provider call is charged with the full estimate. Check `GET /admin/v1/tenants/{tenant}/usage/uncertain`, and correct wrong costs ([how](../../control-plane/README.md#correct-a-cost)).
