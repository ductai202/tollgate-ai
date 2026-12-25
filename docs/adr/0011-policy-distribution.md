# 0011: How a gateway takes over policy, and what it does with a broken part

- Status: Accepted. The developer chose on 2026-12-25 that one broken model does not hold back the rest. The other details are the author's defaults and await review
- Date: 2026-12-25

## Context

[ADR-0001](0001-control-and-data-plane.md) decided that gateways poll complete snapshots. It left open what happens when only one part of a snapshot cannot work on a gateway: a provider host that is not on its allowlist, or a credential that is not mounted.

The approved rule refused the whole snapshot. That is dangerous: the refused snapshot may also contain a revocation, and one mistake with one model would stop all policy updates for 15 minutes and then all traffic.

## Decision

- **A snapshot that breaks the contract is refused as a whole.** The old one stays, and its age keeps growing.
- **A model that only this gateway cannot call is switched off alone.** Its callers get 503. Everything else in the snapshot takes effect.
- **A refused update does not renew the old policy.** If updates stay broken, the gateway stops after 15 minutes.
- **The gateway signs in with a shared secret in a file.** The control plane accepts several at once, so one can be replaced without a gap.
- **Plain HTTP to the control plane must be allowed explicitly,** because snapshots hold all key hashes.
- **Provider credentials are read when they are used,** not at startup.

## Alternatives considered

- **Refuse the whole snapshot,** as first approved. One rule and no half-working state, but a wrong host would block revocations.
- **Mutual TLS or signed service tokens** in place of a shared secret. Stronger, and each gateway has its own identity, but they need a certificate authority or an identity provider that the project does not have yet.
- **The control plane checks the hosts.** It would find the mistake before publishing, but it would have to know the settings of every gateway. The allowlist would also no longer be an independent safeguard.

## Advantages

- A mistake with one model stays small, and revocations always get through.
- A gateway with the wrong allowlist still cannot send data to an unknown host.
- Credentials and the service token can be replaced without a restart.
- Requests read one pointer in memory. They never wait for a poll.

## Trade-offs

| Alternative | What it does better | Why we did not choose it |
| --- | --- | --- |
| Refuse the whole snapshot | A mistake cannot be overlooked | It blocks revocations. We log an error and show the model at `/policy` instead |
| Mutual TLS | A stolen secret is not enough, and each gateway can be blocked alone | It needs certificate management. Reconsider when gateways run outside one private network |
| Read credentials at startup | No file read during a request | A new model would need a restart of every gateway |

We accept that an administrator sees a published version, while one gateway cannot serve one of its models. Only the operator of that gateway can see why.

## Implementation

- [`poller.go`](../../gateway/internal/distribution/poller.go) polls every 4 to 6 seconds, so that replicas do not ask at the same moment. It does not follow redirects and ignores proxy settings. It uses HTTP/1, because one silent HTTP/2 connection would be used again by every later poll.
- [`store.go`](../../gateway/internal/policy/store.go) holds the snapshot and the time when it was last confirmed. The time counts from the question, not from the answer, so a slow answer never looks fresher than it is. Two clocks are compared and the larger age counts, because one stops while a machine sleeps.
- `Parse` in [`policy.go`](../../gateway/internal/policy/policy.go) sets `Blocked` on a deployment that this gateway may not call.
- [`SnapshotEndpoint.cs`](../../control-plane/src/ControlPlane/Snapshots/SnapshotEndpoint.cs) answers most polls with 304 after one small query.
- The `ETag` and `issued_at` hold the time of the last change. A database restored from a backup can use a version number a second time, and the gateway then refuses it.

## Consequences

- After a restore from a backup, the version may be lower than what gateways have. They refuse it, and stop after 15 minutes. The operator must raise `policy_counter` or restart the gateways.
- With a snapshot file, the old strict rule stays: a model that cannot work stops startup, because nobody can correct a file while the gateway runs.
- "Alert" means an error in the log and the page `/policy` today. Metrics and real alerts come in Phase 7.
