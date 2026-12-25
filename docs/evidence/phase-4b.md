# Phase 4b Evidence

- Date: 2026-12-25
- Code: the commit that adds this file
- Environment: Windows 11 laptop. .NET SDK 10.0.405, Go 1.27.5, PostgreSQL 18 in Docker 24.0.6

These are local runs. Part 4b covers routing, versions, and the snapshot compiler. The gateway does not fetch snapshots yet, so nothing here shows a running gateway that uses one.

## Results

| Check | Command | Result |
| --- | --- | --- |
| Control-plane tests, with a real PostgreSQL | `dotnet test` in `control-plane/` | 202 of 202 pass |
| Gateway policy tests, Windows | `go test ./internal/policy` in `gateway/` | Pass |
| Go lint of the changed package | `golangci-lint run`, v2.16.0 | 0 issues |
| Deliberate breakage | One-time script, not in the repository | 32 of 32 caught |

## Acceptance criteria

| Criterion | Tests |
| --- | --- |
| Go accepts what .NET compiles | `The_shared_compiled_example_is_current` writes and checks the file, `TestAcceptsWhatTheControlPlaneCompiles` parses it |
| Go and .NET refuse the same routing | `The_shared_invalid_routing_is_refused`, `TestRefusesTheSharedInvalidRouting` |
| Go and .NET agree on what providers can do | `Go_and_dotnet_agree_on_capabilities`, `TestSharedCapabilities` |
| Rollback works, and revives no key (INV-03) | `A_rollback_restores_routing_but_no_key_and_no_tenant_rule` |
| A version belongs to exactly one content (INV-13) | `Every_change_of_content_raises_the_version`, `A_change_during_the_read_belongs_to_the_next_version`, `A_version_number_always_belongs_to_its_content` |
| Routing is hidden from tenants (INV-01) | `Each_role_can_do_what_the_design_says`, `Routing_and_other_tenants_stay_hidden_from_a_tenant` |
| The migration works on a database in use | `Data_from_phase_4a_survives_and_old_keys_can_use_no_model` |

## Found along the way

- A review found eight problems, none critical. All are fixed. The most important: the migration could not be undone once routing was used and failed with an unclear error, and two tests that the design promised were missing or depended on luck.
- A draft that was valid when it was saved could be published after the rules became stricter. The gateway would then have refused every later snapshot, including revocations. It is now checked again when it is published.
- The first breakage run showed that no test noticed when a publisher read the current version before it waited for the lock. A test now covers it.

## Limits of this evidence

- The limit of 1 MiB for the routing document is set but has no automated test, because the test server does not enforce body limits.
- The speed of the compiler with many keys was not measured.
