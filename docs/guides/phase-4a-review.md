# Phase 4a Review Guide

A reading order for the first part of the control plane. The [design](../architecture/control-plane.md) gives the rules, and [ADR-0008](../adr/0008-tenant-isolation.md) and [ADR-0009](../adr/0009-administrator-access.md) give the reasons.

## Architecture

Blue boxes are safeguards. A request must pass all of them.

![A request passes the token check, the tenant transaction, the endpoint, the database context, and row-level security](../architecture/images/phase-4a-architecture.png)

## Issuing a key

![The steps of issuing a key, from token check to commit](../architecture/images/phase-4a-write-workflow.png)

The answer is sent only after the commit. This is why the transaction is an endpoint filter and not middleware: a filter still holds the result, while middleware would run after the answer has started.

## Reading order

1. [`Program.cs`](../../control-plane/src/ControlPlane/Program.cs): setup, and the list of routes.
2. [`Access/TenantTransaction.cs`](../../control-plane/src/ControlPlane/Access/TenantTransaction.cs): the most important file. Every admin request passes through it.
3. [`Data/ControlPlaneDb.cs`](../../control-plane/src/ControlPlane/Data/ControlPlaneDb.cs): the tenant filter and the audit rule.
4. The end of `Up` in the [migration](../../control-plane/src/ControlPlane/Data/Migrations): policies and grants. The rest of that file is generated.
5. [`Projects/ProjectEndpoints.cs`](../../control-plane/src/ControlPlane/Projects/ProjectEndpoints.cs): a simple feature. Tenants and members look the same.
6. [`Keys/KeyEndpoints.cs`](../../control-plane/src/ControlPlane/Keys/KeyEndpoints.cs): rotation, the only complex feature.
7. [`AccessTests.cs`](../../control-plane/tests/ControlPlane.Tests/AccessTests.cs): the access table of the design, as a test.

## Questions to check

- Can an endpoint be reached without a rule, or with a role from another tenant?
- Can a change be saved without its audit event?
- Can a secret or its hash reach an answer, a log, or the audit log?
- Can a revoked or expired key come back?

What was tested is in the [Phase 4a evidence](../evidence/phase-4a.md).
