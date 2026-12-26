# Runbooks

One runbook for each alert in [`alerts.yml`](../../deploy/observability/alerts.yml). Severity `page` means act now. `ticket` means act during working hours.

| Alert | Runbook | Severity |
| --- | --- | --- |
| AdmissionUnavailable | [Admission unavailable](admission-unavailable.md) | page |
| GatewayErrors | [Gateway errors](gateway-errors.md) | page |
| PolicyOld | [Policy is old](policy-old.md) | page |
| ProviderErrors | [Provider errors](provider-errors.md) | page |
| RevocationWaiting | [Revocation waiting](revocation-waiting.md) | page |
| TelemetryMissing | [Telemetry missing](telemetry-missing.md) | page |
| UsageWaiting | [Usage waiting](usage-waiting.md) | page |
| BudgetCountersRepaired | [Budget counters repaired or lost](budget-counters-repaired.md) | ticket |
| CircuitOpen | [Circuit open](circuit-open.md) | ticket |
| GatewayOverhead | [Gateway overhead](gateway-overhead.md) | ticket |
| RedisDataLost | [Budget counters repaired or lost](budget-counters-repaired.md) | ticket |

If several alerts fire, start with TelemetryMissing, then AdmissionUnavailable, then the others.

## The commands are for the local system

The commands are for the local system from [`full.yaml`](../../deploy/compose/full.yaml) with [`telemetry.yaml`](../../deploy/compose/telemetry.yaml) (project `tollgate-full`). Other platforms have their own commands. Run them in a POSIX shell, such as Git Bash.

| What | Address |
| --- | --- |
| Gateway policy and readiness | <http://127.0.0.1:18081/policy>, <http://127.0.0.1:18081/readyz> |
| Control plane readiness | <http://127.0.0.1:18090/readyz> |
| Grafana, dashboard **Tollgate** | <http://127.0.0.1:13000> |
| Prometheus, queries and alerts | <http://127.0.0.1:19090> |

With [`faults.yaml`](../../deploy/compose/faults.yaml) there is a second gateway, `tollgate-full-gateway-2-1`, with its policy and readiness on port 18083. Check both.

Redis commands read the password inside the container, so it is never printed:

```sh
docker exec tollgate-full-redis-1 sh -c 'REDISCLI_AUTH="$(cat /run/secrets/redis-password)" redis-cli XLEN usage-events'
```

**The local Redis and PostgreSQL keep nothing on disk.** Stopping or restarting either container deletes its data.

## Incidents

What happened when they were used: [incident reports](../incidents/README.md).
