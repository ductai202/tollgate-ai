# 0008: Isolate tenants in the application and in PostgreSQL

- Status: Accepted on 2026-12-25, as part of the [Phase 4 design](../architecture/control-plane.md)
- Date: 2026-12-25

## Context

INV-01 says that no request may read or change another tenant's data. A filter in application code is easy to forget, and one forgotten filter is a data leak.

## Decision

Use two layers. The application filters by tenant, and PostgreSQL row-level security filters again. The control plane is one ASP.NET Core project on EF Core and PostgreSQL 18.

## Alternatives considered

- **Application filters only.**
- **One schema or one database per tenant.**
- **Dapper or plain SQL** in place of EF Core.
- **Four projects in layers** (Clean Architecture) in place of one project with a folder per feature.

## Advantages

- A query without a filter returns no foreign rows. A test proves it with direct SQL.
- A foreign key contains the tenant, so a key cannot point to another tenant's project. This matters because PostgreSQL skips row-level security when it checks foreign keys.
- The tenant setting ends with the transaction, so a pooled connection cannot carry it to the next request.
- One place opens the transaction, sets the tenant, checks the role, and commits. An endpoint cannot forget a step.
- The application's role cannot change or delete audit events, even if the application is compromised.

## Trade-offs

| Alternative | What it does better | Why we did not choose it |
| --- | --- | --- |
| Application filters only | Simpler migrations. No transaction for reads | One mistake leaks data |
| Database per tenant | The strongest separation | 1,000 tenants mean 1,000 migrations and connection pools |
| Dapper | The SQL is visible | Migrations, change tracking, and concurrency checks must be written by hand |
| Four projects | Dependencies are checked by the compiler | More files, and nothing else uses the layers |

Costs that we accept:

- Every request, reads included, needs a transaction and one more statement. The added time has not been measured.
- Row-level security trusts the tenant that the application sets. It is not authorization, so the role check has its own tests.
- Policies and grants are SQL written by hand in the migration. A test fails if a table has none.
- A database superuser bypasses all of it.

## Implementation

Built in Phase 4a:

- [TenantTransaction.cs](../../control-plane/src/ControlPlane/Access/TenantTransaction.cs) runs around every endpoint.
- [ControlPlaneDb.cs](../../control-plane/src/ControlPlane/Data/ControlPlaneDb.cs) sets the tenant, holds the query filters, and refuses a save without an audit event.
- The [first migration](../../control-plane/src/ControlPlane/Data/Migrations) creates the policies and grants.
- [10-roles.sh](../../deploy/postgres/10-roles.sh) creates one role that owns the tables and one that serves requests. `/readyz` reports not ready if the application runs as a role that bypasses the policies.

Designed, not built: a read-only role for the snapshot compiler, which must read all tenants (Phase 4b).

## Consequences

- A new table needs a policy and grants in its migration.
- Tests need Docker, because an in-memory database has no row-level security.
