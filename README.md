# Tollgate AI

An enterprise, multi-tenant AI gateway that gives applications and AI agents one secure, observable, cost-governed interface to multiple LLM providers.

> **Status: Phase 7 done.** The Go gateway has adapters for OpenAI and Anthropic, tested with prepared responses. It has not been run against either real API yet. The control plane manages tenants, API keys, and versioned model routing, and running gateways pick up each change within seconds. Request, token, and concurrency limits hold across gateways, and a revoked key stops in about a second. Monthly budgets block before they are exceeded, apart from small estimation errors, and every charged attempt is in a ledger. Limits and the ledger recover from a killed gateway, an emptied Redis, and a stopped PostgreSQL. A model name can lead to several deployments, chosen by priority, cost, or latency, and a failed call is repeated or moves to the next one. A deployment that keeps failing is left alone for a while. Both services send metrics and traces, with a dashboard, tested alert rules, and runbooks. Three outages were played through and written up. Load tests on one laptop met the targets, see the [benchmark report](docs/benchmarks/README.md). Nobody has tested its security from outside, and it has not run on a server, so the project is not ready for real use. The rest of this README describes the intended design.
>
> What has been tested, and how: [Phase 2](docs/evidence/phase-2.md), [Phase 3](docs/evidence/phase-3.md), and Phase [4a](docs/evidence/phase-4a.md), [4b](docs/evidence/phase-4b.md), [4c](docs/evidence/phase-4c.md), [5a](docs/evidence/phase-5a.md), [5b](docs/evidence/phase-5b.md), [5c](docs/evidence/phase-5c.md), [6a](docs/evidence/phase-6a.md), [6b](docs/evidence/phase-6b.md), [6c](docs/evidence/phase-6c.md), [7a](docs/evidence/phase-7a.md), [7b](docs/evidence/phase-7b.md), and [7c](docs/evidence/phase-7c.md) evidence.

## Try it

With Docker running, from the repository root:

```sh
docker compose -f deploy/compose/compose.yaml up --build --detach
sh tests/e2e/smoke.sh
```

The [gateway README](gateway/README.md) shows how to send requests and trigger failures.

To see everything together with a dashboard, traces, and alerts, follow [Telemetry](deploy/README.md#telemetry).

The [admin console design](docs/design/console/README.md) shows mockups of the planned console.

## Intended design

| Component | Stack | Responsibility |
| --- | --- | --- |
| [`gateway/`](gateway) | Go | Data plane: request handling, streaming, provider adapters, routing, admission control, failover |
| [`control-plane/`](control-plane) | C# / .NET | Tenants, API keys, policies, budgets, usage ledger, audit |
| [`console/`](console) | Angular | Administrative UI |
| [`contracts/`](contracts) | OpenAPI / JSON Schema | Public API and the policy-snapshot contract between the two planes |

Supporting infrastructure: PostgreSQL (authoritative state) and Redis (distributed admission control). Other infrastructure is added only when a workload justifies it.

The data plane never calls the control plane synchronously per LLM request. It serves traffic from versioned, validated policy snapshots.

## Design documents

- [Product requirements](docs/PRD.md)
- [Architecture](docs/architecture/README.md), [API contract](docs/architecture/api-contract.md), and [data model](docs/architecture/data-model.md)
- [Invariants and failure scenarios](docs/architecture/invariants-and-failures.md)
- [Threat model](docs/security/threat-model.md)
- [Architecture decisions](docs/adr/README.md)
- [Roadmap and acceptance tests](docs/ROADMAP.md)
- [Reading the gateway code as a C# developer](docs/guides/go-for-csharp-developers.md)
- [Phase 3 review guide, with diagrams](docs/guides/phase-3-review.md)
- [Phase 4 design](docs/architecture/control-plane.md) with diagrams in the review guides for [4a](docs/guides/phase-4a-review.md), [4b](docs/guides/phase-4b-review.md), and [4c](docs/guides/phase-4c-review.md)
- [Phase 5 design](docs/architecture/limits-and-ledger.md), with diagrams in the review guides for [5a](docs/guides/phase-5a-review.md), [5b](docs/guides/phase-5b-review.md), and [5c](docs/guides/phase-5c-review.md)
- [Phase 6 design](docs/architecture/routing-and-resilience.md), with diagrams in the review guides for [6a](docs/guides/phase-6a-review.md), [6b](docs/guides/phase-6b-review.md), and [6c](docs/guides/phase-6c-review.md)
- [Phase 7 design](docs/architecture/observability-and-load.md), with diagrams in the review guides for [7a](docs/guides/phase-7a-review.md), [7b](docs/guides/phase-7b-review.md), and [7c](docs/guides/phase-7c-review.md)
- [Benchmark report](docs/benchmarks/README.md)
- [Runbooks](docs/runbooks/README.md), [incident reports](docs/incidents/README.md), and [the test of each failure](docs/architecture/failure-tests.md)

## Repository layout

```text
gateway/          Go data plane
control-plane/    .NET control plane
console/          Angular admin console
contracts/        API and cross-service contracts
deploy/           Docker Compose and Helm
observability/    Dashboards, alerts, collector configuration
tests/            Cross-service contract, load, and end-to-end tests
docs/             Requirements, architecture, ADRs, runbooks, evidence
```

Unit and integration tests live next to the code they cover.

## Roadmap

| Phase | Scope | Status |
| --- | --- | --- |
| 0 | Repository and environment investigation | Done |
| 1 | PRD, architecture, ADRs, threat model, acceptance criteria | Done |
| 2 | Minimal Go gateway, fake provider, API contract | Done |
| 3 | Real provider adapters and streaming correctness | Merged. Test against the real APIs still open |
| 4 | .NET control plane, tenant and API-key management | Done |
| 5 | Distributed quotas, budgets, usage ledger | Done: limits (5a), budgets and ledger (5b), failures (5c) |
| 6 | Routing, retries, failover, circuit breakers | Done |
| 7 | Observability, fault injection, load testing | Done |
| 8 | Admin console, prompt registry, evaluation hooks | Not started |
| 9 | Kubernetes, Helm, CI/CD, documentation, demo | Not started |
| 10 | Optional: MCP, semantic cache, advanced governance | Not started |
