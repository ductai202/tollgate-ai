# 0009: Sign administrators in with OIDC, and keep roles in the control plane

- Status: Accepted on 2026-12-25, as part of the [Phase 4 design](../architecture/control-plane.md)
- Date: 2026-12-25

## Context

The Admin API issues keys and changes policy. It needs to know who the caller is and what they may do in each tenant. The console, and its login page, come in Phase 8.

## Decision

- Validate access tokens from one trusted OIDC issuer. Store no passwords.
- Keep tenant roles in the `memberships` table, not in the token: `tenant_admin` and `tenant_viewer`.
- List platform administrators in the configuration.
- Use locally signed tokens for development and tests.

## Alternatives considered

- **Local accounts with passwords.**
- **Roles as claims in the token.**
- **Keycloak in Compose from Phase 4.**
- **Platform administrators in the database.**

## Advantages

- There are no passwords to store, reset, or lose.
- Removing a member takes effect on the next request. A role in a token would last until the token expires.
- Any OIDC provider works, because the code uses only the issuer and the subject.
- No API call can create a platform administrator, so a tenant administrator cannot become one.
- Development needs no extra container.

## Trade-offs

| Alternative | What it does better | Why we did not choose it |
| --- | --- | --- |
| Local accounts | Works without an identity provider | Security code that Phase 8 would throw away |
| Roles in the token | No database read for each request | A removed member keeps access until the token expires |
| Keycloak now | Proves a real provider | About 1 GB of memory and more setup, before there is a login page |
| Platform administrators in the database | A change is audited and needs no restart | Something outside still has to create the first one |

Costs that we accept:

- **A real identity provider has not been tested.** That is part of Phase 8.
- Changing a platform administrator needs a restart and leaves no audit event.
- A tenant administrator can appoint others, so a stolen account can add an accomplice. The audit log shows it.

## Implementation

Built in Phase 4a:

- [Program.cs](../../control-plane/src/ControlPlane/Program.cs) turns on every token check in code, because the framework skips the issuer or audience check when its setting is missing.
- [StartupChecks.cs](../../control-plane/src/ControlPlane/StartupChecks.cs) refuses local signing keys, and an authority without `https`, outside Development.
- [AccessRule.cs](../../control-plane/src/ControlPlane/Access/AccessRule.cs) names the lowest role for each endpoint. An endpoint without a rule is closed.

## Consequences

- A person is an issuer and a subject. Changing the identity provider means adding all members again.
- The access table in the design is also a test. A new endpoint without a row fails it.
