# Architecture

- Status: Approved on 2026-12-24
- Date: 2026-12-23

Related: [API contract](api-contract.md) · [Data model](data-model.md) · [Invariants and failures](invariants-and-failures.md) · [Threat model](../security/threat-model.md) · [ADRs](../adr/README.md)

All durations and sizes below are proposed defaults. They become configuration, and tests exercise them with shorter values.

## System context (C4 level 1)

```mermaid
flowchart LR
    app["Application or agent<br/>(OpenAI-compatible client)"]
    admin["Tenant or platform administrator"]
    oncall["On-call engineer"]
    tollgate["<b>Tollgate AI</b><br/>Governs access, routing, cost,<br/>and failure handling for LLM calls"]
    openai["OpenAI API"]
    anthropic["Anthropic API"]
    idp["OIDC identity provider"]

    app -->|"Chat completions, SSE"| tollgate
    admin -->|"Manages keys, policy, budgets"| tollgate
    oncall -->|"Reads metrics and traces"| tollgate
    tollgate -->|"HTTPS"| openai
    tollgate -->|"HTTPS"| anthropic
    tollgate -->|"Validates admin tokens"| idp
```

## Containers (C4 level 2)

```mermaid
flowchart TB
    client["Client"]
    admin["Administrator"]
    providers["LLM providers"]

    subgraph tollgate["Tollgate AI"]
        gw["<b>Gateway</b> (Go)<br/>Stateless replicas<br/>Auth, admission, routing,<br/>streaming, adapters"]
        cp["<b>Control plane</b> (ASP.NET Core)<br/>Admin API, snapshot compiler,<br/>ledger consumer, reservation sweeper"]
        console["<b>Console</b> (Angular)<br/>Phase 8"]
        redis[("<b>Redis</b><br/>Limits, budget counters,<br/>revocations, usage stream")]
        pg[("<b>PostgreSQL</b><br/>Configuration, ledger, audit")]
        otel["<b>Prometheus, Jaeger, Grafana</b><br/>Metrics, traces, dashboards"]
    end

    client -->|"HTTPS, SSE"| gw
    gw -->|"HTTPS"| providers
    gw -->|"Atomic admission and settlement"| redis
    gw -->|"Polls policy snapshot, off the request path"| cp
    admin --> console
    console -->|"HTTPS"| cp
    admin -->|"Admin API"| cp
    cp --> pg
    cp -->|"Consumes usage stream, publishes revocations"| redis
    gw -->|"OTLP, off the request path"| otel
    cp -->|"OTLP"| otel
```

The control plane runs as one deployable. Its background workers can be split out later if their load ever requires it. There is no message broker in v1: Redis Streams carries usage events because it lets the budget counter and the event change in one atomic step. See [ADR-0003](../adr/0003-admission-and-ledger.md).

## Service boundaries

| Concern | Gateway (Go) | Control plane (.NET) |
| --- | --- | --- |
| API keys | Verifies a presented key against snapshot hashes | Creates, rotates, revokes. Shows the secret once |
| Policy | Enforces a validated snapshot | Authors, validates, versions, publishes, rolls back |
| Limits and budgets | Reserves and settles in Redis | Defines limits, sweeps stale reservations, rebuilds counters |
| Usage | Emits one record per provider attempt | Owns the ledger and reconciliation |
| Provider credentials | Reads them from mounted secrets by reference | Stores the reference name only |
| Provider calls | Makes all of them | Makes none on the serving path |
| PostgreSQL | No access | Sole owner |

Contracts between the two are files in `contracts/`: the snapshot JSON Schema and the usage-event JSON Schema. Both sides test against the same fixtures.

## Request lifecycle

```mermaid
sequenceDiagram
    autonumber
    participant C as Client
    participant G as Gateway
    participant R as Redis
    participant P as Provider
    participant W as Control plane

    C->>G: POST /v1/chat/completions
    G->>G: Authenticate and validate against snapshot N
    G->>G: Route: filter by hard constraints, then rank
    G->>R: Admit: revocation, concurrency, rate, tokens, budget
    alt Rejected
        R-->>G: Reason
        G-->>C: Structured error
    else Reserved
        R-->>G: Reservation for attempt 1
        G->>P: Request with deadline
        P-->>G: Stream events
        G-->>C: Normalized SSE chunks
        P-->>G: Final usage
        G-->>C: Finish chunk and [DONE]
        G->>R: Settle: adjust counters and append usage event
        R-->>W: Usage event
        W->>W: Idempotent insert into ledger
    end
```

Settlement does not delay the client. If it fails, the reservation stays held and is later marked uncertain.

## Policy snapshots

The control plane compiles all configuration into one immutable document with a monotonically increasing version. The gateway polls `GET /internal/v1/snapshot` every 5 s with jitter, using `ETag`, and swaps the snapshot in memory atomically. A request uses one snapshot from start to finish, and records its version.

A new snapshot is accepted only if it matches the schema, its version is higher than the current one, and every reference resolves. If any check fails, the gateway keeps the current snapshot and raises an alert. A model whose host is not on this gateway's allowlist, or whose credential is missing, is switched off alone and gives 503. The rest of the snapshot takes effect ([ADR-0011](../adr/0011-policy-distribution.md)). **Rollback** publishes the old routing under a new, higher version, so versions never go backward. Keys and tenant rules keep their current state, so a rollback cannot bring back a revoked key.

Freshness is measured from the last successful poll, including "not modified" answers:

| State | Age | Behavior |
| --- | --- | --- |
| Fresh | ≤ 30 s | Normal |
| Stale | 30 s to 15 min | Serves traffic and raises an alert |
| Expired | > 15 min | Rejects with `503 policy_expired`. Not ready |
| Never loaded | – | Not ready. Rejects everything |

**Known limitation:** a gateway pod that starts during a control-plane outage cannot become ready, so scaling out and rolling restarts are blocked until the control plane returns. Running pods are unaffected. [ADR-0001](../adr/0001-control-and-data-plane.md) records the alternative and when to adopt it.

### Consistency by type of data

| Data | Consistency | Bound |
| --- | --- | --- |
| Routing, aliases, limits, prices | Eventual, through snapshots | One poll interval. Up to 15 min when partitioned |
| Key, project, or tenant revocation | Redis fast path, with the snapshot as backup | Target p99 ≤ 2 s. Up to 15 min in the worst case |
| Limits and budget counters | Atomic in one Redis primary | Exact while Redis keeps its data |
| Ledger | Durable in PostgreSQL, fed asynchronously | Seconds behind normally |

### Revocation

Revocation is committed to PostgreSQL with an outbox row in the same transaction. A relay writes the marker to Redis, and the admission script checks it on every request. The next snapshot also omits the key. **This is fast, not immediate.** Streams already running continue until they finish or reach their 10-minute deadline. See [ADR-0002](../adr/0002-revocation.md).

## Routing

A **deployment** is one upstream target: provider, region, upstream model, credential reference, capabilities, price, and data-retention class. An alias maps to one or more deployments.

Routing is a pure function of the snapshot, a health view, and the request's features:

1. **Filter** by hard constraints: tenant policy, region, retention class, capabilities, and context limit.
2. **Remove** deployments whose circuit is open.
3. **Rank** by the alias strategy: static, priority, cost, or latency.
4. **Break ties** by priority, then deployment ID.

Cost and latency never re-admit a filtered deployment. If the filter leaves nothing, the request fails with a specific error. Latency is ranked in coarse bands so that small changes do not cause flapping.

Health is observed per replica and not shared, so two replicas may rank differently at the same moment. The decision is reproducible because the trace records the snapshot version and the health view used.

Capabilities belong to the **deployment, not the provider**. For example, Anthropic's current models reject `temperature` values that older ones accept, and several reject a forced `tool_choice`.

## Retries, failover, and streaming

Two separate moments matter in a stream:

- **HTTP commit:** status and headers are sent. An error can no longer change the status code.
- **Content commit:** the first model output is sent. From here no other attempt may contribute output.

Reasoning models can stay silent for a long time before their first visible token. The gateway sends an SSE comment every 10 s of silence to keep connections open. That commits HTTP but not content, so failover remains possible.

| Failure | Provider outcome | Retry or fall back? |
| --- | --- | --- |
| Connection or TLS failure before the request is sent | Not executed | Yes |
| 429 or explicit overload | Not executed | Yes, honoring `Retry-After`. Prefer another deployment |
| Provider account out of quota, credential rejected, or 404 for the model | Not executed | Other deployment only. Opens the circuit and alerts |
| Other 4xx | Rejected | No |
| 5xx before content commit | Uncertain | Yes, bounded |
| Timeout or disconnect after sending, before content commit | Uncertain | Only if the alias sets `retry_uncertain` (default off), because both attempts may be billed |
| Any failure after content commit | Uncertain | Never |
| Client cancelled | Uncertain | Never |

Rules:

- At most 3 attempts per request, all within the client's deadline. The same deployment is called again only after exponential backoff with full jitter. Another one is called at once.
- A per-deployment retry budget caps retries at 10% of recent requests, so an outage does not multiply load.
- Every attempt gets its own reservation, because every attempt may be billed.
- After content commit, a failure ends the stream with an error object and **no** `[DONE]`. The ledger records it as partial.
- Tool calls are only passed through. The gateway never runs a tool, and never replays an attempt whose tool-call output reached the client.

See [ADR-0004](../adr/0004-failover-commit-points.md) and the [detailed design](routing-and-resilience.md#6b-more-than-one-attempt).

### Circuit breaker

One per deployment per replica. It opens on error rate over a minimum sample, stays open for a jittered cool-down, then lets a few probe requests through. Client errors and cancellations do not count.

### Backpressure

Each stream copies synchronously from provider to client through a buffer of at most 64 KiB, so a slow client slows the upstream read and memory stays bounded. A single SSE event may not exceed 1 MiB. A client that accepts no data for 30 s is disconnected and its upstream call is cancelled.

### Shutdown

On `SIGTERM` the gateway reports not ready, stops accepting connections, and gives active requests a drain window. Streams still open at the end of it get a terminal error, and their reservations are settled as partial.

## Admission and budgets

One Redis script checks everything first and then applies everything, so a rejected request consumes nothing:

1. Revocation markers for the key, project, and tenant.
2. Concurrent requests, held as leases that expire.
3. Requests per minute, as a token bucket with configurable burst.
4. Tokens per minute, from the estimate, corrected at settlement.
5. Budget: `spent + reserved + this request ≤ limit`.

**Estimating.** Input tokens are estimated from request size with a safety margin. Output is bounded by the requested limit, or by the alias default, which the gateway then sends to the provider. The estimate uses the most expensive applicable price.

**Attempt states:**

```mermaid
stateDiagram-v2
    [*] --> Reserved: admitted
    Reserved --> Released: provider did not execute
    Reserved --> Settled: usage known or estimated
    Reserved --> Uncertain: outcome unknown, or gateway crashed
    Uncertain --> Reconciled: late usage or provider report
    Settled --> Reconciled: correction needed
    Released --> [*]
    Settled --> [*]
    Reconciled --> [*]
```

An uncertain attempt keeps its full reserved amount counted as spent until it is reconciled. The system prefers to over-count than to under-count.

**Usage labels.** Every ledger entry says where its number came from: `estimated`, `provider_reported`, or `reconciled`. None is called a final bill. Only the provider's invoice is.

**Overspend bound.** Spending can pass a budget by at most the sum of:

- estimation error across requests in flight at that moment;
- settlements lost in a Redis failover before they were replicated;
- price changes not yet in a snapshot.

The first is measured in Phase 5 and published. The second depends on Redis replication settings and is tested in Phase 7.

### When Redis fails

- **Unreachable:** new requests are rejected with `503 admission_unavailable`. Running streams continue. Redis is therefore a hard dependency, by choice: failing open would remove every limit exactly when the system is unhealthy.
- **Data lost:** a missing counter must not be read as zero spend. A `hydrated` marker is checked by the admission script. If it is absent, admission fails until the control plane rebuilds counters from the ledger.
- **Control plane down:** usage events wait in the Redis stream. Memory is finite, so an alert fires early, and admission stops at a hard cap rather than lose accounting data.

Redis runs with append-only persistence and `noeviction`. v1 uses one primary with a replica, not Redis Cluster.

## Observability

One trace covers a request: authentication, routing, admission, each attempt, and settlement. The trace context travels inside the usage event so ledger processing joins the same trace.

Allowed metric labels are bounded sets: alias, provider, deployment, region, outcome, status class, and error code. Tenant, key, and request IDs go in traces and the ledger, never in metric labels. Prompt and response content is never recorded by default.

## Technology baseline

Checked on 2026-12-23 against official release feeds and endoflife.date.

| Component | Choice | Note |
| --- | --- | --- |
| Go | 1.27 | Current stable. 1.25 is out of support |
| .NET | 10 (LTS) | Supported to November 2028. .NET 8 and 9 are out of support |
| PostgreSQL | 18 | 19 exists only as 19.0. Move after it matures |
| Redis | 8 | Confirm the license suits the intended use. Valkey 9 is the fallback, so scripts avoid Redis-only commands |
| Angular | 22 | Phase 8. Recheck then |
| Kubernetes | 1.37 | Phase 9. Recheck then |
