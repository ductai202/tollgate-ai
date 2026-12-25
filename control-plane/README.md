# Control plane

C#/.NET service for administrators. Today it manages tenants, members, projects, API keys, and the audit log. Models, policy versions, and delivery to the gateway come in Phases 4b and 4c, so **a key issued here cannot call a model yet**.

[Design](../docs/architecture/control-plane.md) · [API contract](../contracts/openapi/admin.v1.json) · [Review guide](../docs/guides/phase-4a-review.md)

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

## Tests

```sh
dotnet test
```

The tests start their own PostgreSQL in Docker. With Docker older than version 25, set `DOCKER_API_VERSION=1.43` first.

After an intended change of the API, set `UPDATE_CONTRACT=1` for one run, and review the new contract.

## Add a database change

```sh
dotnet ef migrations add <Name> -p src/ControlPlane -o Data/Migrations
```

A new table also needs row-level security and grants in the migration, written by hand. A test fails without them.
