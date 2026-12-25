# Control plane

C#/.NET service for administrators. It manages tenants, members, projects, API keys, limits, the routing to models with its versions, the usage ledger, and the audit log. Gateways fetch the result from `/internal/v1/snapshot`.

[Design](../docs/architecture/control-plane.md) · [API contract](../contracts/openapi/admin.v1.json) · Review guides: [4a](../docs/guides/phase-4a-review.md), [4b](../docs/guides/phase-4b-review.md), [4c](../docs/guides/phase-4c-review.md)

## Run it on your machine

You need the .NET SDK 10.0.405 or a later patch, and Docker.

1. Copy `deploy/compose/.env.example` to `deploy/compose/.env` and choose two passwords.
2. Start PostgreSQL, from the repository root:

   ```sh
   docker compose -f deploy/compose/control-plane.yaml up -d --wait
   ```

3. In `control-plane/src/ControlPlane`, store the two connection strings outside the repository:

   ```sh
   dotnet user-secrets set "ConnectionStrings:Owner" "Host=127.0.0.1;Port=5433;Database=tollgate;Username=tollgate_owner;Password=<owner password>"
   dotnet user-secrets set "ConnectionStrings:ControlPlane" "Host=127.0.0.1;Port=5433;Database=tollgate;Username=tollgate_app;Password=<app password>"
   ```

4. Create the tables, then start:

   ```sh
   dotnet run -- migrate
   dotnet run
   ```

5. Create a local token for the platform administrator, and use it:

   ```sh
   dotnet user-jwts create --name platform-admin --audience tollgate-admin --output token
   curl -H "Authorization: Bearer <token>" http://127.0.0.1:8090/admin/v1/tenants
   ```

`dotnet user-jwts` is for development. In any other environment the control plane refuses to start with local signing keys, and needs an `https` OIDC authority.

## Change the routing

1. Read `GET /admin/v1/routing/draft`. The answer has an `ETag`.
2. Send the whole new document with `PUT /admin/v1/routing/draft` and that value in `If-Match`. Every problem is listed if it is not valid.
3. Read `GET /admin/v1/routing/draft/changes`. It shows the differences and the version in force.
4. Send `POST /admin/v1/routing/draft/publish` with `{"current_version": <that version>}` and the draft's `ETag` in `If-Match`. Before the first publish, the version is `null`.

Then allow the aliases for a tenant, and for its keys. `POST /admin/v1/routing/versions/{version}/rollback` puts an old version in force again.

## Revoke quickly

Revoking a key, or disabling a tenant or project, reaches gateways through Redis in about a second. Set `ConnectionStrings:Redis`, for example to `127.0.0.1:6379` in Development. In any other environment it is required and must have `ssl=true`. The Redis user needs only `SET` and `DEL` on `revoked:*`, `XRANGE` and `XDEL` on `usage-events`, and the connection commands `PING`, `ECHO`, and `HELLO`.

Without Redis, or while it is down, revocations reach gateways only with the next snapshot. The messages wait in the table `outbox`, and the log says so.

## Read the usage

`GET /admin/v1/tenants/{tenant}/usage?month=202612&group_by=project` sums one month, in whole micro-USD. `group_by` can be `day`, `project`, `api_key`, `alias`, or `deployment`. Without it there is only the total, and without `month` it is the current month in UTC.

The numbers come from the ledger, a few seconds behind the gateways. A request that began in the last minutes of a month belongs to that month, so `day` can show the first day of the next one.

Set `monthly_budget_micro_usd` together with the other limits, with `PUT` on `/limits` of the tenant, project, or key. **A tenant without a budget is blocked by the gateway.** Only a platform administrator can set it. Projects and keys do not need one.

A worker moves usage events from Redis to the ledger. Without Redis, or while PostgreSQL is down, they wait in Redis, and the log says so. An event that is not valid, or a second and different charge for the same attempt, goes to the table `usage_rejects` and does not count. The log has its stream ID or request ID. No tenant can see that table, so look at it with an administrator of the database:

```sql
SELECT stream_id, reason, fields FROM usage_rejects ORDER BY recorded_at;
```

## Connect a gateway

1. Write a random token of at least 32 characters to a file, for example with `openssl rand -hex 32`. Never commit it.
2. Give its path to the control plane as `Gateway:TokenFile`. Without it, no gateway gets policy. Outside Development it is required.
3. Give the gateway the same token, see its [README](../gateway/README.md#configuration).

To replace a token, add the new one as a second line, change all gateways, then remove the old line. Do not expose `/internal` to the internet.

To run the whole system once, with a fake provider and an automatic test, use `python tests/e2e/policy.py` from the repository root.

## Tests

```sh
dotnet test
```

The tests start their own PostgreSQL and Redis in Docker. With Docker older than version 25, set `DOCKER_API_VERSION=1.43` first.

After an intended change of the API, set `UPDATE_CONTRACT=1` for one run, and review the new contract.

## Add a database change

```sh
dotnet ef migrations add <Name> -p src/ControlPlane -o Data/Migrations
```

A new table also needs row-level security and grants in the migration, written by hand. A test fails without them.
