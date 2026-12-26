# Deployment

`compose/` holds the local environments: `compose.yaml` for the gateway, `control-plane.yaml` for the PostgreSQL of the control plane, and `full.yaml` for the whole system, which `tests/e2e/policy.py` starts. `postgres/` creates its database roles. `helm/` is for the Kubernetes charts of Phase 9.

## Telemetry

`compose/telemetry.yaml` adds Prometheus, Jaeger, and Grafana to the whole system. It is for development only: there is no login and no TLS, and a restart loses the data. This command creates the passwords, starts everything, sends some requests, checks the result, and leaves it running:

```sh
python tests/e2e/telemetry.py --keep
```

| Address | What to look at |
| --- | --- |
| <http://127.0.0.1:13000> | Grafana, the dashboard **Tollgate**: start at the top row, then requests, providers, money, ledger, and runtime |
| <http://127.0.0.1:16686> | Jaeger: pick the service `tollgate-gateway` and open one trace from the request to the ledger. The `trace_id` of a log line finds its trace |
| <http://127.0.0.1:19090/alerts> | Prometheus: which alerts wait or fire. Nobody is called |

The alert rules are in [`observability/alerts.yml`](observability/alerts.yml). The number of gateways that should report is set there too, in `tollgate:gateways_expected`. Test the rules after a change:

```sh
docker run --rm -v "$PWD/observability:/rules:ro" --entrypoint promtool prom/prometheus:v3.17.0 test rules /rules/alerts_test.yml
```

Run this in `deploy/`. In Git Bash on Windows, put `MSYS_NO_PATHCONV=1` before it.

To stop everything: `docker rm --force $(docker ps --all --quiet --filter label=com.docker.compose.project=tollgate-full)`.
