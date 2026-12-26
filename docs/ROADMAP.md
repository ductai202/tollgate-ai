# Roadmap and Acceptance

- Status: Approved on 2026-12-24
- Date: 2026-12-23

A phase is done when its acceptance tests pass in CI, its documentation is current, and its evidence is recorded. A phase starts only after the previous one is accepted.

## Changes proposed to the original plan

1. **Kubernetes before the console.** Phase 9 runs before Phase 8. Multi-replica behavior is core evidence. The console is not.
2. **CI and basic tracing start in Phase 2**, not Phases 9 and 7. Adding them late means early phases have no evidence.
3. **Administrators sign in with OIDC from Phase 4.** Building local passwords first would be throwaway security code. Per-tenant enterprise SSO stays P1.
4. **No message broker in v1.** See [ADR-0003](adr/0003-admission-and-ledger.md).
5. **No `organizations` table in v1.** See the [data model](architecture/data-model.md#why-there-is-no-organizations-table).

**Portfolio-complete** means Phases 2–7 and 9. Phases 8 and 10 are extensions, and the project is presentable without them.

## Phases

### Phase 2: Minimal gateway

The first vertical slice. See [below](#first-vertical-slice).

### Phase 3: Real providers and streaming correctness

- **Deliver:** OpenAI and Anthropic adapters, tool calls, conformance suite, provider difference notes.
- **Accept:**
  - The fake provider and both adapters pass the same conformance suite, using recorded and scrubbed fixtures.
  - A disconnect at every event boundary yields an explicit error (INV-06).
  - Every field in the OpenAI request schema is either honored or rejected (INV-11).
  - The official OpenAI Python and TypeScript SDKs complete, stream, call tools, and surface mid-stream errors through the gateway.
  - A manual, spend-capped live test is recorded for each provider.

### Phase 4: Control plane

- **Deliver:** tenants, projects, keys, RBAC, audit, snapshot compiler and distribution.
- **Accept:**
  - Cross-tenant tests cover every admin endpoint and the database layer (INV-01).
  - Go and .NET pass contract tests on shared snapshot fixtures.
  - An invalid snapshot is refused, and a rollback takes effect (FS-18).
  - Outage tests match the freshness table (INV-09).
  - Every privileged change has an audit event.

### Phase 5: Limits, budgets, and ledger

- **Deliver:** admission and settlement scripts, usage stream, ledger, sweeper, counter rebuild, fast revocation.
- **Accept:**
  - Concurrent load on several replicas never exceeds a counted limit (INV-04).
  - Killing a gateway at each step leaves a correct ledger (INV-08, FS-13).
  - Duplicate and reordered events charge once (INV-05).
  - An emptied Redis blocks admission until counters are rebuilt (FS-15).
  - Estimation error is measured and published, along with the resulting overspend bound.

### Phase 6: Routing and resilience

- **Deliver:** routing strategies, retries, fallback, circuit breakers, decision trace.
- **Accept:**
  - Property tests never find a hard-constraint violation (INV-02).
  - The same snapshot and health view always give the same decision.
  - Fault tests never mix output from two attempts (INV-07).
  - Under a provider outage, total attempts stay within the retry budget (FS-05).

### Phase 7: Observability, faults, and load

- **Deliver:** dashboards, alerts, runbooks, fault suite, k6 scripts, benchmark report.
- **Accept:**
  - Every failure scenario is automated, or has a recorded manual run.
  - Results for each quality target are published with raw data, **including those that miss**.
  - Three incident simulations are written up from actual runs.
  - The telemetry scan finds no canary string (INV-10).

### Phase 9: Kubernetes and delivery

- **Deliver:** Helm chart, probes, autoscaling, disruption budget, network policies, image scanning, demo script.
- **Accept:**
  - A clean local cluster installs from documented commands and passes smoke tests.
  - A rolling update under streaming load ends no stream silently (FS-21).
  - Limits hold across at least three gateway pods.
  - Rollback of the application, with its database, is demonstrated.

### Phase 8: Console, prompts, and evaluation

- **Deliver:** administrative workflows, prompt registry, evaluation runs with stated limitations.
- **Accept:** a tenant administrator can create a project, issue and revoke a key, set a budget, and see usage without using the API. A prompt version can be rolled out by percentage and rolled back.

### Phase 10: Optional

MCP proxy, semantic cache, PII detection, SAML. Each needs its own requirements and threat review first.

## First vertical slice

One request travels the full path through a real network, with no database, no Redis, and no .NET.

**In scope**

- Go gateway with `POST /v1/chat/completions` (streaming and not), `GET /v1/models`, and probes.
- A fake provider as a **separate process**. Scripts choose its latency, chunking, errors, and disconnect point.
- A policy snapshot loaded from a file, in the proposed schema, with one development key stored as a hash.
- Strict field validation, structured errors, request IDs, deadlines, and cancellation.
- OpenTelemetry traces and structured logs without content.
- OpenAPI document and snapshot JSON Schema in `contracts/`.
- CI: formatting, linting, race-enabled tests, vulnerability scan, and image build.

**Out of scope:** real providers, retries, routing choices, limits, key management.

**Acceptance tests**

| # | Test | Covers |
| --- | --- | --- |
| 1 | Streaming and non-streaming requests give the same content for the same script | FR-01, FR-02 |
| 2 | Events split at every byte position are parsed identically | FS-01 |
| 3 | A disconnect at each event boundary gives an error and no `[DONE]` | INV-06, FS-02 |
| 4 | A client disconnect cancels the provider request within 1 s and leaves no goroutine behind | FS-10 |
| 5 | A client that stops reading does not grow memory beyond the bound, and is disconnected | FS-11 |
| 6 | Missing, unknown, malformed, and expired keys return the same 401 | INV-03 |
| 7 | Unknown and unsupported fields are rejected by name | INV-11 |
| 8 | `SIGTERM` with active streams drains them, or ends them explicitly | FS-21 |
| 9 | Canary strings in prompts and keys do not appear in logs or traces | INV-10 |
| 10 | A snapshot file with an unlisted provider host is refused at startup | T-05 |

All run with the Go race detector.

## Scope risks

| Risk | Response |
| --- | --- |
| The plan is large for one developer | The portfolio-complete line above. Later phases are cut first |
| Two backends slow every feature | The snapshot contract keeps the gateway testable without the control plane |
| Provider APIs change | Adapters are tested against recorded fixtures, with a periodic live check. Capabilities are data, not code |
| Benchmarks on a laptop are noisy | Record the environment, repeat runs, publish spread, and avoid general claims |
| Go is new to the developer | Start with one small slice. Review concurrency and shutdown code explicitly |
| Real-provider costs | Hard spend caps on test accounts. The fake provider for everything else |

## Deferred, and what would change that

| Item | Revisit when |
| --- | --- |
| Kafka or RabbitMQ | Several independent consumers, or real job workloads |
| Service mesh, Kubernetes operators | Not planned |
| Semantic or response caching | A benchmark shows value, and the privacy design is approved |
| LLM-based routing | It beats deterministic policy in a measured evaluation |
| Multi-region operation | A single region is proven first |
| More providers | Two real adapters have passed conformance unchanged |
| OpenAI Responses API | The chat-completions subset is stable |

## Environment gaps

Checked on the development machine on 2026-12-23.

| Tool | Found | Needed | By |
| --- | --- | --- | --- |
| Go | 1.25.0 | 1.27 | Phase 2 |
| Docker | 24.0.6, daemon not running | Running, current version | Phase 2 |
| `golangci-lint` | Missing | Installed | Phase 2 |
| .NET SDK | 8.0.203 and a 10.0.400 preview | 10.0 stable | Phase 4 |
| k6 | 0.46.0 | Current version. 2.4.0 runs in Docker | Phase 7 |
| kubectl | 1.27.2 | Within one minor version of the cluster | Phase 9 |
| Helm, kind | Missing | Installed | Phase 9 |
