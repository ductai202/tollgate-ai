# Phase 4b Review Guide

How routing is edited, published, and rolled back, and how a snapshot is made. The [design](../architecture/control-plane.md#part-4b-in-detail) gives the rules, and [ADR-0010](../adr/0010-policy-versions.md) gives the reasons.

## Where a snapshot comes from

Blue boxes are safeguards.

![Published routing and the current keys are read at one moment and compiled into a numbered snapshot](../architecture/images/phase-4b-compiler.png)

Two kinds of policy meet here. Routing waits for an administrator to publish it. Keys and tenants do not wait, because a revocation must not depend on someone's review.

## Publishing

![The steps from saving a draft to a published version](../architecture/images/phase-4b-publish-workflow.png)

The administrator sends back both versions they looked at. Without the version in force, a publish could silently undo a rollback that someone made a minute earlier.

## Reading order

1. [`RoutingDocument.cs`](../../control-plane/src/ControlPlane/Routing/RoutingDocument.cs): what is edited.
2. [`RoutingRules.cs`](../../control-plane/src/ControlPlane/Routing/RoutingRules.cs): the rules of the gateway, written again in C#. Shared files keep both sides equal.
3. [`RoutingEndpoints.cs`](../../control-plane/src/ControlPlane/Routing/RoutingEndpoints.cs): `PutInForceAsync` is the important method. Publish and rollback both use it.
4. `AdvancePolicyAsync` in [`ControlPlaneDb.cs`](../../control-plane/src/ControlPlane/Data/ControlPlaneDb.cs), and its call in [`TenantTransaction.cs`](../../control-plane/src/ControlPlane/Access/TenantTransaction.cs).
5. [`SnapshotReader.cs`](../../control-plane/src/ControlPlane/Snapshots/SnapshotReader.cs) and [`SnapshotCompiler.cs`](../../control-plane/src/ControlPlane/Snapshots/SnapshotCompiler.cs).
6. [`RoutingTests.cs`](../../control-plane/tests/ControlPlane.Tests/RoutingTests.cs) and [`contract_test.go`](../../gateway/internal/policy/contract_test.go).

## Questions to check

- Can .NET publish a document that Go refuses?
- Can a rollback bring back a revoked key?
- Can a change reach a snapshot without a new version number?
- Can a tenant see the routing, or another tenant's data?

What was tested is in the [Phase 4b evidence](../evidence/phase-4b.md).
