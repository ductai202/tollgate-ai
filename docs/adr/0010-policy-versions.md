# 0010: One routing document, explicit publishing, and one version sequence

- Status: Accepted. The developer chose explicit publishing on 2026-12-25. The rest follows from it and awaits review
- Date: 2026-12-25

## Context

A snapshot mixes two kinds of policy. Routing (deployments, prices, aliases) is edited in several places at once and needs a review. Keys and tenant rules are single changes, and a revocation must not wait for anyone.

The gateway accepts a snapshot only if its version is higher than the current one. A rollback must therefore get a new version, and must not bring back a revoked key.

## Decision

- **Routing is one document** with a single shared draft. Saving the draft validates it but changes nothing for the gateway. Publishing makes it a permanent version.
- **Keys, projects, and tenants take effect at once**, without publishing.
- **One counter numbers everything.** Each change that can alter a snapshot raises it, in the same transaction. A published routing version is stored under the number it got.
- **A snapshot is compiled when it is read**, from the newest routing version and the current keys and tenants, in one repeatable-read transaction.
- **Rollback publishes an old routing document under a new number.** It copies routing only.

## Alternatives considered

- **Tables for deployments, prices, aliases, and targets,** as the first data model had. Each row could be edited alone, but a draft would need a copy of every table, and a half-finished edit could be saved.
- **Publish on save.** Fewer steps, but related edits reach the gateway one by one.
- **Store every compiled snapshot.** Simple to look up later, but each new key would store another copy of all keys.
- **Separate version numbers for routing and snapshots.** Needs a table that joins them.

## Advantages

- A version is always complete and valid, because it was checked as a whole before it was saved.
- A rollback cannot revive a key, because it never contains keys.
- A snapshot version answers "which routing was in force?": the newest routing version that is not higher.
- A gateway that polls costs one small query while nothing has changed.
- The compiler is a function without a database, so it can be tested with plain values.

## Trade-offs

| Alternative | What it does better | Why we did not choose it |
| --- | --- | --- |
| Tables per item | Two administrators can edit different aliases at once. The database checks references | Drafts become complicated, and validation must run anyway |
| Publish on save | One step less | A gateway would see unfinished edits |
| Store every snapshot | Shows the exact keys of any past moment | It grows with every key change. The audit log has the same facts |

We accept that two people who edit the draft at the same time conflict, and the second gets 412. The counter also makes policy changes commit one after another. Both are fine for administration, which is rare compared with requests.

## Implementation

- `RoutingRules` checks a document with the same rules as `Parse` in [policy.go](../../gateway/internal/policy/policy.go). It adds a few stricter ones, such as for prices. Both test the shared cases in [invalid-routing.json](../../contracts/snapshot/invalid-routing.json).
- `PutInForceAsync` checks the document again when it is published or rolled back, because the rules may have changed since it was saved.
- `SnapshotCompiler` builds the snapshot, and `SnapshotReader` loads its input.
- `TenantTransaction` raises the counter as its last step before the commit, so the lock on it is short.
- A price carries the number of the version that introduced it. The ledger of Phase 5 refers to it.

## Consequences

- The migration cannot be undone once routing was used. Undoing it would delete audit events, so it stops with an error instead.
- Publishing and rolling back need the version that the administrator looked at. If someone published in between, they get 409.
- A rollback also restores old prices. The preview shows them, and the administrator must correct a price that has really changed.
- The draft keeps its content after a rollback. Its list of changes then shows the difference again.
