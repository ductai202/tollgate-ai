# Deployment

`compose/` holds the local environments: `compose.yaml` for the gateway, `control-plane.yaml` for the PostgreSQL of the control plane, and `full.yaml` for the whole system, which `tests/e2e/policy.py` starts. `postgres/` creates its database roles. `helm/` is for the Kubernetes charts of Phase 9.
