# Admin Console Design

- Status: Draft
- Date: 2026-12-24

**These are design mockups, not screenshots of running software.** The console is planned for [Phase 8](../../ROADMAP.md). All names and numbers are sample data.

The visual idea is a toll road. A budget is a gate at the end of a lane, and each provider deployment is a lane with its own sign. Tenant administrators see green signs and platform administrators see blue ones, so the current level of access is always visible.

## Tenant administrator

### Projects

Each project is a lane. Spending runs toward the budget gate, which closes when nothing is left.

![Projects mockup](screens/Main.png)

### Project and keys

Budget, limits, and API keys of one project.

![Project and keys mockup](screens/Project.png)

### Issue a key

Every key has a name, allowed models, and an expiry date.

![Issue a key mockup](screens/IssueKey.png)

### Key shown once

The only time the secret is visible.

![Key shown once mockup](screens/KeyIssued.png)

### Revoke a key

States what stops, and when.

![Revoke a key mockup](screens/RevokeKey.png)

### Limits and budget

Moving the gate shows the effect before saving.

![Limits and budget mockup](screens/Limits.png)

### Edit conflict

Someone else saved first. The API returns `412`.

![Edit conflict mockup](screens/LimitsConflict.png)

### Usage

Cost per day, and how sure each figure is.

![Usage mockup](screens/Usage.png)

### First use

No projects yet.

![First use mockup](screens/ProjectsEmpty.png)

## Platform administrator

### Tenants

Data rules and spending of every tenant.

![Tenants mockup](screens/Tenants.png)

### Models and routing

Which tenants can use which deployment, and why not.

![Models and routing mockup](screens/Routing.png)

### Policy versions

The version in force, and earlier ones.

![Policy versions mockup](screens/PolicyVersions.png)

### Roll back

What changes, and who loses access.

![Roll back mockup](screens/RollBack.png)

### Request lookup

Why a request was refused or rerouted.

![Request lookup mockup](screens/RequestLookup.png)

### Audit log

Every administrative change.

![Audit log mockup](screens/AuditLog.png)

## Open questions

Drawing the screens raised four points that the [approved architecture](../../architecture/README.md) does not settle. They need a decision before Phase 4.

1. **Rollback and revoked keys.** A snapshot contains the key list, so republishing an old one could restore a revoked key after its Redis marker expires. The mockup assumes that rollback never changes keys.
2. **Key names.** `api_keys` has no name column, but administrators need one to know what a key is for.
3. **Source of routing decisions.** Request lookup needs the reasons for each routing decision. Today they exist only in traces.
4. **When policy is published.** The mockups assume that every saved change creates a new version.

All four are decided except the third. Rollback copies routing only, and keys have names. Routing changes go into a draft and are published on request ([ADR-0010](../../adr/0010-policy-versions.md)), so the screens for routing need a draft and a publish step before Phase 8.

## Files

`source/` holds the editable screens in the format of the Claude design canvas. They need its runtime to work, so use `screens/` for viewing.
