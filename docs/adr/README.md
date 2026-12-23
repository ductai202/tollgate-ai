# Architecture Decision Records

One file per decision, named `NNNN-short-title.md`. Copy [`template.md`](template.md) to start.

Accepted ADRs are not rewritten. A later ADR supersedes them.

## Records

| ADR | Decision | Status |
| --- | --- | --- |
| [0001](0001-control-and-data-plane.md) | Separate control and data planes, joined by pulled snapshots | Accepted |
| [0002](0002-revocation.md) | Revoke keys through the admission check | Accepted |
| [0003](0003-admission-and-ledger.md) | Admission in Redis, ledger in PostgreSQL | Accepted |
| [0004](0004-failover-commit-points.md) | Allow failover only before content commit | Accepted |
| [0005](0005-strict-compatibility.md) | Reject what cannot be honored | Accepted |

## Backlog

Each is written at the start of the phase that needs it.

| Topic | Current leaning | Phase |
| --- | --- | --- |
| Go HTTP stack | Standard library `net/http`, no framework | 2 |
| Fake provider as a separate process | Yes, so failures cross a real network | 2 |
| Provider SDKs or direct HTTP | Direct HTTP, for control over streaming and retries | 3 |
| Token estimation | Size-based with a measured margin, no tokenizer per provider | 5 |
| Administrator authentication | Validate OIDC tokens from the start, no local passwords | 4 |
| Row-level security with EF Core | Use as a second layer. Confirm the cost with pooled connections | 4 |
| Redis or Valkey | Redis 8 after a license check | 5 |
| Latency ranking and flapping | Coarse bands over a moving average | 6 |
| Circuit-breaker state sharing | Per replica | 6 |
| Trace sampling | Keep errors and slow requests, sample the rest | 7 |
| .NET reference gateway for comparison | Minimal, for benchmarks only | 7 |
| Secret delivery in Kubernetes | Mounted secrets, external store optional | 9 |
| Response caching | None in v1 | 10 |
