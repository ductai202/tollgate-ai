# Telemetry missing

Fewer gateways report metrics than expected, or the control plane reports none, for 2 minutes. Other alerts may miss a fault.

## What clients notice

Maybe nothing: telemetry never stops a request. But a gateway or the control plane may really be down.

## Check first

1. `docker ps -a --filter label=com.docker.compose.project=tollgate-full`
   Is the gateway, the control plane, or Prometheus stopped or restarting?
2. `curl -i http://127.0.0.1:18081/readyz` and `curl -i http://127.0.0.1:18090/readyz`
   200 means the service works and only its telemetry is missing.
3. `curl http://127.0.0.1:18081/policy`
   With `"freshness":"missing"`, the gateway runs but has no policy. It then sends no `tollgate_policy_age_seconds`, so this alert fires too.
4. In Prometheus: `count(present_over_time(tollgate_policy_age_seconds{job="tollgate-gateway"}[2m]))`
   Compare with `tollgate:gateways_expected`.
5. `docker logs --since 10m tollgate-full-gateway-1 2>&1 | grep '"msg":"telemetry may be lost"'`
   `detail` says why sending fails.

## Causes and what to do

| You see | Cause | Do |
| --- | --- | --- |
| A container is stopped | The service is down | Read `docker logs <container>`. Start it with `docker start <container>` |
| The control plane is stopped | It is down, and the gateways run on their old policy for 15 minutes | [Policy is old](policy-old.md) |
| `"freshness":"missing"` | No policy since the start | [Policy is old](policy-old.md) |
| `telemetry may be lost` | Prometheus is down or not reachable | `docker start tollgate-full-prometheus-1` |
| All works, no metrics | No OTLP endpoint set, for example started without `telemetry.yaml` | Start with [`telemetry.yaml`](../../deploy/compose/telemetry.yaml) |
| Fewer gateways on purpose | The expected number is old | Change `tollgate:gateways_expected` in [`alerts.yml`](../../deploy/observability/alerts.yml), and restart Prometheus |

## What not to do

- Do not restart a gateway that works, only to get metrics back, while the control plane is away. It would start without any policy.
- Do not restart Redis or PostgreSQL. They send no metrics here, and the local ones would lose their data.

## Afterwards

- The query in step 4 gives the expected number.
- Look through the gap: check the other panels and the logs for that time, because no alert could fire.
- No money needs a correction for missing metrics. The ledger does not depend on them.
