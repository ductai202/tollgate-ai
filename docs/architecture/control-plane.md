# Phase 4 Design: Control Plane

- Status: Approved on 2026-12-25
- Date: 2026-12-25
- Decided by the project owner on 2026-12-25: three parts, locally signed tokens, no outbox yet, allowed models per tenant, tenant administrators may appoint others, keys must expire, disabling is a pause

Related: [Architecture](README.md) · [Data model](data-model.md) · [Invariants](invariants-and-failures.md) · [Threat model](../security/threat-model.md)

## Why

Today policy is a JSON file that someone edits by hand, followed by a gateway restart. Phase 4 gives administrators an API for it, with permissions, history, and rollback. A running gateway picks up changes by itself.

## Three parts

Each part is its own pull request, with a stop for review.

![Phase 4 parts: identity, policy, and distribution](images/phase-4-parts.png)

| Part | Delivers | Finished when |
| --- | --- | --- |
| **4a. Identity** | Tenants, projects, keys, roles, audit | Cross-tenant tests cover every endpoint and the database (INV-01). Every change has an audit event |
| **4b. Policy** | Deployments, aliases, compiler, versions, rollback | Go accepts what .NET compiles, using shared fixtures. Rollback works |
| **4c. Distribution** | Gateway polling and freshness | An invalid snapshot is refused (FS-18). Outage tests match the freshness table (INV-09) |

A key issued in 4a cannot call a model until 4c is done.

**Not in Phase 4:** limits and budgets (Phase 5, because the gateway still refuses a snapshot that has them), the outbox and Redis revocation (Phase 5), the console and its login (Phase 8).

## Part 4a in detail

### Endpoints

All are under `/admin/v1`.

| Endpoint | Platform admin | Tenant admin | Tenant viewer |
| --- | --- | --- | --- |
| `GET`, `POST /tenants` | Yes | No | No |
| `GET /tenants/{t}` | Yes | Yes | Yes |
| `PATCH /tenants/{t}`: name, status, allowed regions and retention | Yes | No | No |
| `GET /tenants/{t}/members` | Yes | Yes | No |
| `POST /tenants/{t}/members`, `PATCH`, `DELETE …/members/{m}` | Yes | Yes | No |
| `GET /tenants/{t}/projects`, `…/projects/{p}` | Yes | Yes | Yes |
| `POST /tenants/{t}/projects`, `PATCH …/{p}` | Yes | Yes | No |
| `GET /tenants/{t}/projects/{p}/keys` | Yes | Yes | Yes |
| `POST …/keys`, `POST …/keys/{k}/rotate`, `POST …/keys/{k}/revoke` | Yes | Yes | No |
| `GET /tenants/{t}/audit-events` | Yes | Yes | No |

Nothing is deleted except memberships. Tenants and projects are disabled, and keys are revoked, so history keeps its references.

A member is identified by issuer and subject in the request body, not in the URL, because an issuer contains slashes and URLs end up in access logs.

Errors use the standard ProblemDetails format. Lists are paged with a cursor. No answer contains a key's hash.

### One write

![The steps of issuing a key, from token check to commit](images/phase-4a-write-workflow.png)

### Rules

1. **Tenant isolation (INV-01).** The tenant comes from the URL. The role comes from the configuration for a platform administrator, and from `memberships` for everyone else. Another tenant's ID gives the same 404 as an ID that does not exist. Endpoints are closed by default.
2. **Two layers.** The application filters by tenant, and PostgreSQL row-level security filters again. One helper opens the transaction and calls `set_config(…, true)` for every request, reads included. The setting ends with the transaction. If it is missing or empty, no rows match.
3. **Row-level security is not authorization.** It trusts the tenant that the application sets. The role check still has to happen, so both layers have their own tests.
4. **Listing tenants** needs rows from all of them. A second setting, made only after the platform administrator check, opens `SELECT` on `tenants` and nothing else.
5. **Secrets.** A key is `tgw_<key id>_<secret>`. The secret is 32 random bytes as 64 lowercase hexadecimal characters. The stored hash is SHA-256 **of that text**, not of the 32 bytes, because that is what the gateway hashes. Go and .NET test against one shared example.
6. **IDs** match `^[a-z0-9_]{1,64}$`, as the snapshot contract requires.
7. **Expiry.** Every key expires: after 90 days by default, and 1 year at most.
8. **Rotation.** A new key is created, and the old one expires after an overlap: 24 hours by default, 7 days at most, and never later than its own expiry. A revoked, expired, or already rotated key cannot be rotated.
9. **Disabling is a pause.** Keys of a disabled tenant or project work again when it is enabled. Revoked and expired keys never do. New keys cannot be issued while it is disabled, and issuing one waits for a change of the status that is under way.
10. **Audit (T-12).** The change and its audit event commit together. The server sets the actor and the time, and only listed fields are recorded. The application's database role can insert and read audit events, but not change, delete, or truncate them.
11. **Lost updates.** `PATCH` needs `If-Match`. The value comes from the `ETag` header, or from `etag` in the list of members. A missing header gives 428, and an old version gives 412.
12. **Members.** Only the two tenant roles can be granted. A tenant administrator can appoint another one. Removing a member does not revoke the keys they issued. It does stop a request of theirs that has not finished.

### Failure modes

| Failure | Required behavior | Test |
| --- | --- | --- |
| Administrator of tenant A uses IDs of tenant B | 404, nothing changes | Every endpoint, generated from the route table. A new endpoint without a case fails the test. Also tenant A's URL with a project or key of B |
| Application code forgets the tenant filter | No rows from other tenants | Direct SQL as the application's role. Another test checks that every tenant table has row-level security on |
| Tests run as a superuser, which bypasses row-level security | Impossible | The API under test connects as the application's role, and a test asserts that role's rights |
| A pooled connection still holds the last tenant | Impossible: the setting ends with the transaction | Two tenants on a pool of one connection |
| Token with a wrong issuer, audience, signature, or expiry, or with `alg: none` | 401 | Table test |
| Audit insert fails | The change is rolled back | Remove the insert permission, then try each write |
| Two edits at the same time | One wins, the other gets 412 | Concurrent requests |
| Two rotations of one key at the same time | One new key, the other call gets 409 | Concurrent requests |
| .NET and Go hash a key differently | Impossible | Shared example of a key and its hash |
| Development signing keys in production | The control plane refuses to start | Start with each unsafe configuration |
| The last administrator of a tenant removes themself | Allowed. A platform admin can add another | Test |
| Response lost after a key is created | A repeat gives 409, because the key's name is taken. The administrator revokes it and creates another | Test |
| PostgreSQL is down | 503 for the Admin API. The gateway is not affected | Stop the container |
| Secret or token in logs, traces, or audit | Never | Canary strings, then a scan |

### Technology

| Choice | Why | Alternative not chosen |
| --- | --- | --- |
| ASP.NET Core minimal APIs, .NET 10 LTS | Little code per endpoint. Supported until November 2028 | Controllers: more structure than about 15 endpoints need. .NET 11: shorter support |
| One project with a folder per feature, and one test project | Easy to follow and review | Clean Architecture with four projects: more files, and no second user of the layers |
| EF Core 10 with PostgreSQL 18 | Migrations, change tracking, concurrency checks | Dapper: clearer SQL, but these must be written by hand |
| Row-level security as the second layer | Also protects against a mistake in a query | Query filters only: one forgotten filter leaks data. One database per tenant: heavy for 1,000 tenants |
| JwtBearer with one trusted OIDC issuer | No passwords to store | Local accounts |
| xUnit and Testcontainers with a real PostgreSQL | Row-level security cannot be tested in memory | EF in-memory provider |

**Development login.** `dotnet user-jwts` creates local tokens, and tests sign their own. So Phase 4 does not prove that a real identity provider works.

**Migrations** run as a separate command with an owner role. The application uses a role that owns nothing and cannot bypass row-level security.

## Part 4b in detail

Platform administrators edit one shared draft of the routing, look at the difference, and publish it. Tenants and keys take effect without publishing. [ADR-0010](../adr/0010-policy-versions.md) has the reasons.

### Endpoints

| Endpoint | Platform admin | Tenant admin | Tenant viewer |
| --- | --- | --- | --- |
| `GET`, `PUT /routing/draft` | Yes | No | No |
| `GET /routing/draft/changes`: what publishing would change | Yes | No | No |
| `POST /routing/draft/publish` | Yes | No | No |
| `GET /routing/versions`, `…/{version}` | Yes | No | No |
| `GET /routing/versions/{version}/changes`: what a rollback would change | Yes | No | No |
| `POST /routing/versions/{version}/rollback` | Yes | No | No |
| `GET /audit-events`: events that belong to no tenant | Yes | No | No |
| `PATCH /tenants/{t}`: now also the allowed aliases | Yes | No | No |
| `PATCH …/keys/{k}`: the aliases a key may use | Yes | Yes | No |

### Rules

1. **Only valid drafts are saved.** The rules are those of the gateway, so every published version is one that the gateway understands. Its own list of allowed hosts is the exception.
2. **Publishing needs two versions:** the draft in `If-Match`, and the routing version in force as `current_version`. If either changed since the administrator looked, nothing is published.
3. **Every change that can alter a snapshot raises the version** in the same transaction (INV-13).
4. **A rollback copies routing, never keys or tenants** (INV-03).
5. **A key gets the aliases that it, its tenant, and the current routing all allow.** Taking an alias away from a tenant works at once. Giving it back restores it, like disabling and enabling.
6. **The compiler leaves out** disabled tenants, keys of disabled projects, and revoked or expired keys.
7. **A new key without aliases can call no model.** A rotated key passes its aliases to its successor.

### Failure modes

| Failure | Required behavior | Test |
| --- | --- | --- |
| .NET publishes what Go refuses | Impossible, except for the host list | A shared compiled example that Go parses, shared invalid cases, and a shared table of capabilities |
| Rollback to a version older than a revocation | The key stays revoked | Test |
| Two administrators publish at the same time | One succeeds, the other gets 409 | Concurrent requests |
| A key is revoked while a snapshot is read | The snapshot has the state of its own version number | A change between the reads |
| A change does not raise the version | Impossible | Every kind of change: if the content differs, the version is higher |
| The rules become stricter after a draft or version was saved | 400 when it is published or rolled back | Outdated content written directly to the database |
| A tenant administrator reads routing or other tenants through the new settings | 403, and no rows in the database | Access table, and direct SQL |

## Part 4c in detail

![A poller fetches snapshots, checks them, and swaps them in memory. Requests read from memory only](images/phase-4c-architecture.png)

### Rules

1. **A request takes one snapshot when it starts** and uses it until it ends (INV-13).
2. **Age counts from the question of the last successful poll.** "Not modified" counts as success. A refused snapshot does not.
3. **A snapshot is refused as a whole** if it breaks the contract, is older, or reuses a version number.
4. **A model is switched off alone** if its host is not allowed on this gateway or its credential cannot be read.
5. **The snapshot endpoint has its own token.** Administrators cannot use it, and the token opens nothing else.

### Failure modes

| Failure | Required behavior | Test |
| --- | --- | --- |
| Control plane down | The freshness table (INV-09) | A fake clock, past each limit |
| Gateway starts first | Alive, not ready, then ready without a restart | Test with a control plane that starts later |
| Invalid, older, cut-off, or oversized answer | The current policy stays, an error is logged, its age keeps growing (FS-18) | One case for each |
| Host not allowed, or credential missing | 503 for that model only. The provider is not called | Test, and the end-to-end run |
| New snapshot during a request | The request and its log keep the old version | The swap happens inside the provider call |
| Wrong, short, or missing service token | 401 without any policy | Test |

[ADR-0011](../adr/0011-policy-distribution.md) gives the reasons. The [review guide](../guides/phase-4c-review.md) has the workflow.

## Changes to the approved design

Reading the design again showed these problems. They need approval too.

1. **No `Idempotency-Key`.** The data model stores the response of a repeated request, which would put a plaintext key in PostgreSQL. *Instead:* names are unique, for tenants, for projects in a tenant, and for keys in a project that are not revoked or rotated. An expired key keeps its name until it is revoked. A rotated key gives its name to its successor. A repeat gives 409 and creates nothing twice. The table `idempotency_keys` is dropped.
2. **A rollback must not bring back revoked keys or old data rules.** The architecture says that rollback publishes the old content, which includes both. *Instead, in 4b:* only routing is rolled back. Tenants and keys always come from their current state.
3. **The first administrator.** Nothing says who that is. *Instead:* platform administrators are listed in the control plane's configuration, by issuer and subject. The cost is that a change needs a restart and has no audit event.
4. **The outbox moves to Phase 5.** Nothing could read it before Redis exists. Until then a revocation takes effect through snapshots.
5. **Allowed models per tenant.** Platform administrators choose which aliases a tenant may use, and tenant administrators choose from those for each key. They are a column of `tenants` and of `api_keys`. Keys get their models in 4b, not in 4a.
6. **Shared aliases only.** The data model lets two tenants have an alias with the same name, but the gateway refuses duplicate names. Aliases per tenant wait until someone needs them.
7. **Routing is one document, not five tables** (4b). The tables `providers`, `deployments`, `price_versions`, `model_aliases`, and `alias_targets` are not built. See [ADR-0010](../adr/0010-policy-versions.md).
8. **One model with a wrong host does not block a snapshot** (4c). The architecture refused the whole snapshot, which could hold back a revocation. See [ADR-0011](../adr/0011-policy-distribution.md).

## Known limits after Phase 4

- If the identity provider is down when the control plane starts, valid tokens get 401, not 503.
- A revoked key works for a few more seconds, and up to 15 minutes if a gateway cannot reach the control plane. Phase 5a adds a [fast path through Redis](limits-and-ledger.md#fast-revocation).
- The control plane does not know a gateway's own list of allowed provider hosts, so one of its models may be switched off there. Only that gateway's log and `/policy` show it.
- The routing document can be at most 1 MiB, which is about 1,000 models.
- Until a new provider credential is on a gateway, its models give 503 there.
- All gateways may share one service token, so the control plane cannot tell them apart.
