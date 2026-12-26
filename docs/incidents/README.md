# Incidents

Outages that were played through on the whole system, with Prometheus and Grafana running. Each report has the timeline, what clients noticed, what the alerts and the runbook missed, and what changed.

| Incident | What happened | What it found |
| --- | --- | --- |
| [Silent provider](2026-12-26-provider-silent.md) | A provider accepts connections and never answers | The circuit never opened. Fixed, and played again |
| [Redis failover](2026-12-26-redis-failover.md) | A copy that is 31 seconds behind takes over | Short outages were missing on the dashboard. Fixed |
| [Control plane away](2026-12-26-control-plane-away.md) | PostgreSQL and the control plane stop for longer than 15 minutes | The runbook missed the order and the right command. Fixed |

These are simulations with the scripted fake provider on one laptop. No customer was affected, because there are none.

[`tests/e2e/incidents.py`](../../tests/e2e/incidents.py) plays them again. It sends 10 requests a second at fixed times, even when earlier ones still wait, so slow answers do not hide failures. It writes its numbers to [`data`](data).
