# Product Requirements

- Status: Approved on 2026-12-24
- Date: 2026-12-23

## Problem

Teams that call LLM providers directly each solve the same problems separately: provider-specific APIs, outages and rate limits, unbounded spend, scattered credentials, and no shared audit trail. Tollgate AI puts one gateway in front of the providers so that access, routing, cost, and failure handling are governed in one place.

## Users

| User | Needs |
| --- | --- |
| Application developer | An OpenAI-compatible endpoint, stable model aliases, clear errors, working streams |
| Agent developer | Faithful tool-call payloads, cancellation, and no hidden replays |
| Tenant administrator | Keys, projects, limits, and usage for their own tenant only |
| Platform administrator | Providers, models, routing policy, budgets, and audit across tenants |
| On-call engineer | Traces, metrics, and runbooks that explain why a request failed or was rerouted |

## Goals

1. Applications switch providers by changing policy, not code.
2. Every request is authorized, limited, and accounted for per tenant.
3. Failures are explicit. A client can always tell a complete answer from a partial one.
4. Every claim about behavior or performance has reproducible evidence in this repository.

## Non-goals

- Full OpenAI API compatibility. Only a documented subset of chat completions is offered.
- Executing tools or running agents.
- Exact enforcement of provider invoices. Cost is estimated, then corrected. See [Budget semantics](architecture/README.md#admission-and-budgets).
- Hosting models, training, or fine-tuning.
- Billing tenants or processing payments.

## Functional requirements

Priority: **P0** is needed for the portfolio-complete release, **P1** follows it, **P2** is optional. Phases refer to the [roadmap](ROADMAP.md).

| ID | Requirement | Priority | Phase |
| --- | --- | --- | --- |
| FR-01 | Non-streaming chat completions through a versioned API | P0 | 2 |
| FR-02 | SSE streaming with an explicit terminal state | P0 | 2–3 |
| FR-03 | Model aliases that hide the provider and upstream model | P0 | 2 |
| FR-04 | Structured errors, request IDs, and trace correlation | P0 | 2 |
| FR-05 | Client cancellation propagated to the provider | P0 | 2 |
| FR-06 | Deterministic fake provider with scripted failures | P0 | 2 |
| FR-07 | OpenAI and Anthropic adapters that pass one conformance suite | P0 | 3 |
| FR-08 | Tool-call requests, responses, and streamed deltas | P0 | 3 |
| FR-09 | Tenant, project, and API-key lifecycle, including rotation and revocation | P0 | 4 |
| FR-10 | Versioned policy snapshots with validation and rollback | P0 | 4 |
| FR-11 | RBAC for administrators, and scoped API keys | P0 | 4 |
| FR-12 | Audit event for every privileged change | P0 | 4 |
| FR-13 | Request, concurrency, and token limits shared across replicas | P0 | 5 |
| FR-14 | Monthly budgets with reservation and settlement | P0 | 5 |
| FR-15 | Append-only usage ledger with reconciliation | P0 | 5 |
| FR-16 | Static, priority, cost-aware, and latency-aware routing | P0 | 6 |
| FR-17 | Region and residency as hard routing constraints | P0 | 6 |
| FR-18 | Bounded retries, policy-constrained fallback, and circuit breakers | P0 | 6 |
| FR-19 | Route-decision trace without credentials or prompt content | P0 | 6 |
| FR-20 | Metrics, traces, dashboards, and alert examples | P0 | 2–7 |
| FR-21 | Multi-replica Kubernetes deployment through Helm | P0 | 9 |
| FR-22 | Admin console | P1 | 8 |
| FR-23 | Prompt registry with versions, rollout percentage, and rollback | P1 | 8 |
| FR-24 | Evaluation runs over golden datasets | P1 | 8 |
| FR-25 | Per-tenant enterprise SSO | P1 | 8 |
| FR-26 | MCP proxy, semantic cache, PII detection, SAML | P2 | 10 |

## Quality targets

These are **targets, not results**. The first measurement on a recorded environment may show that a target is wrong. If so, the target is revised in the open, with the reason.

| ID | Target | Verified by |
| --- | --- | --- |
| NFR-01 | Added gateway latency: p99 ≤ 10 ms at 500 requests/s, non-streaming, fake provider, admission enabled | k6, Phase 7 |
| NFR-02 | 1,000 concurrent streams on one replica with no gateway-caused errors | k6, Phase 7 |
| NFR-03 | Memory per open stream stays bounded when clients read slowly | Slow-client test and heap profile |
| NFR-04 | Key revocation effective for new requests: p99 ≤ 2 s in normal operation, ≤ 15 min in the documented worst case | Integration and fault tests |
| NFR-05 | Running gateways keep serving for up to 15 min of control-plane outage | Fault test, Phase 4 |
| NFR-06 | Counted usage never exceeds a limit through concurrent admission | Multi-replica concurrency test |
| NFR-07 | On shutdown, active streams get a drain window, then a terminal error. None ends silently | Shutdown test |
| NFR-08 | No key, credential, or prompt content in default logs, traces, or metrics | Automated canary-string scan of all telemetry |

## Release acceptance

The portfolio-complete release (Phases 2–7 and 9) is accepted when:

1. Every [invariant](architecture/invariants-and-failures.md) has at least one automated test that fails when the invariant is broken.
2. Every P0 requirement links to its tests or evidence.
3. The demo runs from a clean checkout using only documented commands.
4. Benchmark reports include raw data, commit, environment, and command.
5. Known limitations are listed in the README.

## Assumptions

- One developer builds this, with AI assistance. Scope is cut before quality is.
- v1 is text-only. Image, audio, and file inputs are rejected.
- Real-provider tests use small, capped spend and are never part of load tests.
- Design scale for v1 is 1,000 tenants, 10,000 active keys, and one region. It is an assumption used for sizing, not a tested limit.
