# Phase 4a Evidence

- Date: 2026-12-25
- Code: the commit that adds this file
- Environment: Windows 11 laptop. .NET SDK 10.0.405, Go 1.27.5, PostgreSQL 18 in Docker 24.0.6

**These are local runs. CI has not run on this code.** Part 4a covers identity only. Nothing here shows that the gateway accepts a key from the control plane in a running system.

## Results

| Check | Command | Result |
| --- | --- | --- |
| Control-plane tests, with a real PostgreSQL | `dotnet test` in `control-plane/` | 139 of 139 pass |
| Gateway tests, Windows | `go test ./...` in `gateway/` | Pass |
| Known vulnerabilities in packages | `dotnet restore --locked-mode`, warnings are errors | None |
| Go lint of the changed package | `golangci-lint run`, v2.16.0 | 0 issues |
| Workflow files | `actionlint` | No problems |
| Deliberate breakage | One-time script, not in the repository | 46 of 46 caught |
| Real process with PostgreSQL | Manual, see below | Pass |

## Acceptance criteria

| Criterion | Tests |
| --- | --- |
| No access to another tenant through any endpoint (INV-01) | `Another_tenant_looks_like_nothing`, `Each_role_can_do_what_the_design_says`. `Every_endpoint_has_a_case` fails for a new endpoint without a case |
| No access to another tenant in the database (INV-01) | `DatabaseTests`, with direct SQL as the application's role |
| Every change has an audit event, in the same transaction (T-12) | `Every_change_is_recorded_newest_first`, `If_the_event_cannot_be_written_the_change_is_undone` |
| Secrets are shown once, and only the hash is stored (T-02, T-09) | `The_secret_is_shown_once_and_only_its_hash_is_stored`, `Secrets_and_tokens_never_reach_logs_or_audit` |
| Go and .NET hash a key in the same way | `Go_and_dotnet_hash_a_key_the_same_way`, `TestSharedKeyExample` |

## Manual run

The steps of the [control-plane README](../../control-plane/README.md), with the connection strings in environment variables in place of user secrets: migrate, create a token with `dotnet user-jwts`, create a tenant, a project, and a key. Then PostgreSQL was stopped: the API and `/readyz` gave 503, `/livez` gave 200, and both recovered when it started again. The log held no key and no password. A body of 70 kB gave 413.

## Found along the way

- A package that two others depend on, `Microsoft.Bcl.Cryptography` 10.0.2, has a known high-severity vulnerability. It is pinned to 10.0.16.
- PostgreSQL stores microseconds and .NET has more digits, so the first answer differed from later ones.
- A review found ten problems, and tests now cover nine. The most important: a key could be issued while its project was being disabled, a member's role could not be changed because the ETag was not visible, and a removed administrator could finish a request.
- The breakage runs showed four gaps in the tests, for example none that rotated a key while it was being revoked. All four are closed.

## Limits of this evidence

- **No real identity provider was used.** Tokens were signed locally with HS256. For production, only the settings are tested, not a login.
- If the identity provider is down when the control plane starts, valid tokens get 401. This is the tenth review finding, documented and not changed.
- The cost of row-level security and of one transaction per request was not measured.
- Without a database, the automated test uses a closed port. Stopping a running database was tried by hand only.
- The Linux race detector was not run again. The only change in Go is one test.
