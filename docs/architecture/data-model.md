# Data Model

- Status: Approved on 2026-12-24
- Date: 2026-12-23

PostgreSQL is authoritative. Only the control plane connects to it. Each table is created by a migration in the phase that first needs it, not all at once.

```mermaid
erDiagram
    TENANTS ||--o{ PROJECTS : owns
    PROJECTS ||--o{ API_KEYS : owns
    TENANTS ||--o{ MEMBERSHIPS : has
    TENANTS ||--o{ LIMITS : "limited by"
    PROVIDERS ||--o{ DEPLOYMENTS : hosts
    DEPLOYMENTS ||--o{ PRICE_VERSIONS : "priced by"
    MODEL_ALIASES ||--o{ ALIAS_TARGETS : "routes to"
    DEPLOYMENTS ||--o{ ALIAS_TARGETS : "used by"
    PROJECTS ||--o{ RESERVATIONS : holds
    RESERVATIONS ||--o{ USAGE_ENTRIES : "accounted by"
    PRICE_VERSIONS ||--o{ USAGE_ENTRIES : prices
    TENANTS ||--o{ AUDIT_EVENTS : records
```

## Tables

### Identity and access (Phase 4)

| Table | Key columns | Constraints |
| --- | --- | --- |
| `tenants` | `id`, `name`, `status`, `allowed_regions`, `allowed_retention`, `row_version` | `UNIQUE (name)` |
| `projects` | `id`, `tenant_id`, `name`, `status`, `row_version` | `UNIQUE (tenant_id, name)`, `UNIQUE (tenant_id, id)` |
| `api_keys` | `id`, `tenant_id`, `project_id`, `secret_sha256`, `scopes`, `expires_at`, `revoked_at`, `rotated_from` | `FK (tenant_id, project_id)` |
| `memberships` | `tenant_id`, `subject`, `role` | `PK (tenant_id, subject)`. `subject` is the OIDC issuer and subject |

### Models and policy (Phase 4)

| Table | Key columns | Constraints |
| --- | --- | --- |
| `providers` | `id`, `kind`, `status` | – |
| `deployments` | `id`, `provider_id`, `region`, `base_url`, `upstream_model`, `credential_ref`, `retention`, `capabilities`, `context_tokens` | `UNIQUE (provider_id, region, upstream_model, credential_ref)` |
| `price_versions` | `id`, `deployment_id`, `effective_from`, prices per token class | `UNIQUE (deployment_id, effective_from)`. Rows are never updated |
| `model_aliases` | `id`, `tenant_id` (null means shared), `name`, `strategy`, `retry_uncertain`, `default_max_output_tokens` | `UNIQUE NULLS NOT DISTINCT (tenant_id, name)` |
| `alias_targets` | `alias_id`, `deployment_id`, `priority` | `PK (alias_id, deployment_id)` |
| `limits` | `tenant_id`, `scope_type`, `scope_id`, `rpm`, `burst`, `tpm`, `concurrency`, `monthly_budget_micro_usd` | `PK (scope_type, scope_id)` |
| `policy_versions` | `version`, `content`, `content_sha256`, `published_by`, `published_at`, `rolled_back_from` | `PK (version)`. Rows are never updated |

### Accounting (Phase 5)

| Table | Key columns | Constraints |
| --- | --- | --- |
| `reservations` | `request_id`, `attempt_no`, `tenant_id`, `project_id`, `api_key_id`, `deployment_id`, `reserved_micro_usd`, `state`, `expires_at` | `PK (request_id, attempt_no)` |
| `usage_entries` | `id`, `request_id`, `attempt_no`, `kind`, `sequence`, `basis`, token counts by class, `cost_micro_usd`, `price_version_id`, `policy_version`, `outcome`, `occurred_at` | `UNIQUE (request_id, attempt_no, kind, sequence)`. Append-only |

- `kind` is `settlement`, `uncertain_hold`, or `adjustment`.
- `basis` is `estimated`, `provider_reported`, or `reconciled`.
- A correction is a new `adjustment` row holding the difference. The sum of rows is always the current cost.

### Operations (Phase 4)

| Table | Key columns | Constraints |
| --- | --- | --- |
| `audit_events` | `id`, `tenant_id`, `actor`, `action`, `target`, `changes`, `trace_id`, `occurred_at` | The application role has insert and select only |
| `outbox` | `id`, `topic`, `payload`, `created_at`, `sent_at` | Used only to publish revocations to Redis |
| `idempotency_keys` | `subject`, `key`, `request_sha256`, `response`, `expires_at` | `PK (subject, key)` |

### Later (Phase 8)

`prompts`, `prompt_versions`, `prompt_rollouts`, `evaluation_datasets`, `evaluation_runs`, `evaluation_results`. Designed when that phase starts.

## Rules

- **Money** is a `bigint` in micro-USD. Each attempt's cost is rounded up once, so rounding adds less than one micro-USD per attempt. Floating point is not used.
- **Tenant isolation** has three layers: authorization in the application, tenant ID in composite foreign keys, and PostgreSQL row-level security as a safety net. The application role does not own the tables and cannot bypass row-level security.
- **Concurrent edits** are detected with `row_version`, exposed as `ETag`. A stale update returns `412`.
- **Transactions.** A configuration change and its audit event commit together. A revocation, its audit event, and its outbox row commit together. A usage event updates the reservation and inserts the ledger entry together, and is acknowledged in Redis only after the commit.
- **Duplicates** from the usage stream hit the unique constraint and change nothing.
- **Migrations** are backward-compatible for one release (expand, then contract) and run as a separate job, never at application startup.
- **Retention defaults:** ledger 13 months, audit 12 months, operational rows 30 days. Prompts and responses are not stored.
- **Partitioning** `usage_entries` by month is deferred until measured volume needs it. Partitioning would force the partition column into the unique constraint that prevents double charging, so it is not a free change.

## Why there is no `organizations` table

The brief lists organizations and tenants. In v1 the **tenant** is the single isolation boundary. A second level above it would add authorization rules to every query before any workflow uses it. A nullable `organization_id` on `tenants` can be added later without rewriting data.

## Redis keys

| Key | Type | Purpose |
| --- | --- | --- |
| `hydrated` | String | Present only when counters are trustworthy |
| `revoked:{key\|project\|tenant}:{id}` | String, 24 h expiry | Revocation fast path |
| `rate:{scope}:{id}`, `tokens:{scope}:{id}` | Hash | Token buckets, using Redis server time |
| `inflight:{scope}:{id}` | Sorted set | Concurrency leases by expiry |
| `budget:{scope}:{id}:{yyyymm}` | Hash | `spent` and `reserved`, in micro-USD |
| `reservation:{request}:{attempt}` | Hash | State of one attempt |
| `reservations:expiry` | Sorted set | Work list for the sweeper |
| `usage-events` | Stream | Consumed by the control plane, deleted after commit |

Budget months follow UTC. An attempt is charged to the month in which it was reserved, even if it settles in the next one.

The revocation expiry is longer than the 15-minute snapshot limit. By the time a marker expires, any gateway still serving has a snapshot that already omits the key.
