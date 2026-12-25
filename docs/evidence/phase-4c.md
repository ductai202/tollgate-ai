# Phase 4c Evidence

- Date: 2026-12-25
- Code: the commit that adds this file
- Environment: Windows 11 laptop. .NET SDK 10.0.405, Go 1.27.5, PostgreSQL 18 in Docker 24.0.6

These are local runs with the scripted fake provider. No real provider was called.

## Results

| Check | Command | Result |
| --- | --- | --- |
| Control-plane tests, with a real PostgreSQL | `dotnet test` in `control-plane/` | 212 of 212 pass |
| Gateway tests, Windows, without the race detector | `go test ./...` in `gateway/` | Pass |
| Gateway tests, Linux container, with the race detector | `go test -race ./...` | Pass, after one fix below |
| Go lint | `golangci-lint run`, v2.16.0 | 0 issues |
| Whole system in containers | `python tests/e2e/policy.py` | Pass |
| Deliberate breakage, new or changed cases only | `python tests/mutation/run.py <names>` | All caught |

The full list of breakages runs in CI.

## Acceptance criteria

| Criterion | Tests |
| --- | --- |
| Outage follows the freshness table (INV-09) | `TestFreshnessDuringAnOutage`, `TestTheExactLimits`, `TestServesOnlyWithCurrentPolicy`. The whole-system run stops the control plane until policy is stale |
| An invalid snapshot is refused (FS-18) | `TestKeepsThePolicyInForceWhenAnUpdateIsRefused`, `TestRefusedUpdatesLetThePolicyExpire` |
| A rollback takes effect | The whole-system run |
| One request uses one version (INV-13) | `TestOneRequestUsesOneSnapshot` |
| One broken model does not stop the rest | `TestOneBrokenModelIsSwitchedOffAlone`, and the whole-system run |

In the whole-system run, a new key worked after 3.1 s and a revoked key stopped after 3.1 s. These are single runs on a laptop, not a measured bound.

## Found along the way

- A review found no critical problem, but two important defects. With HTTP/2, one silent connection could block every poll until the policy expired. Time while a machine sleeps did not count towards the age of the policy. Both are fixed.
- The review also showed five safeguards that no test protected. Each now has a test and a deliberate breakage, except the sleeping machine.
- The first CI run failed: the race detector found that a test changed its fake control plane while the poller read it. Only the test was wrong. It now uses a lock.

## Limits of this evidence

- The 15-minute limit is tested with a fake clock, not in the whole-system run.
- Nobody put a real machine to sleep. The second clock is covered by reasoning only.
- The connection to providers also uses HTTP/2 without a health check. It may have the first defect too. This was not tested.
