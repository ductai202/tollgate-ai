# Architecture Decision Records

One file per decision, named `NNNN-short-title.md`. Copy [`template.md`](template.md) to start.

Every ADR has Advantages, Trade-offs, and Implementation sections. Accepted ADRs are not rewritten: missing detail may be added, but a change of decision needs a later ADR that supersedes it.

## Records

| ADR | Decision | Status |
| --- | --- | --- |
| [0001](0001-control-and-data-plane.md) | Separate control and data planes, joined by pulled snapshots | Accepted |
| [0002](0002-revocation.md) | Revoke keys through the admission check | Accepted |
| [0003](0003-admission-and-ledger.md) | Admission in Redis, ledger in PostgreSQL | Accepted |
| [0004](0004-failover-commit-points.md) | Allow failover only before content commit | Accepted |
| [0005](0005-strict-compatibility.md) | Reject what cannot be honored | Accepted |
| [0006](0006-gateway-foundations.md) | Standard library gateway, and a separate fake provider | Proposed |
| [0007](0007-provider-adapters.md) | Provider adapters over plain HTTP | Proposed |
| [0008](0008-tenant-isolation.md) | Isolate tenants in the application and in PostgreSQL | Accepted |
| [0009](0009-administrator-access.md) | OIDC sign-in, with roles kept in the control plane | Accepted |
| [0010](0010-policy-versions.md) | One routing document, explicit publishing, and one version sequence | Accepted |
| [0011](0011-policy-distribution.md) | How a gateway takes over policy, and what it does with a broken part | Accepted |
| [0012](0012-token-estimation.md) | Estimate tokens from bytes, and correct afterwards | Proposed |
| [0013](0013-redis-server.md) | Redis 8, with only the commands that Valkey has too | Accepted |
| [0014](0014-routing-rules.md) | Route by fixed rules, with hard rules first | Accepted |
| [0015](0015-circuits-and-retry-budget.md) | One circuit and one retry budget per deployment, in each gateway | Accepted |
| [0016](0016-telemetry.md) | Send metrics and traces with OTLP, without a collector | Accepted |
| [0017](0017-load-tests.md) | Measure on one machine, with a steady arrival rate and a small reference in ASP.NET Core | Accepted |

## Backlog

Each is written at the start of the phase that needs it.

| Topic | Current leaning | Phase |
| --- | --- | --- |
| Secret delivery in Kubernetes | Mounted secrets, external store optional | 9 |
| Response caching | None in v1 | 10 |
