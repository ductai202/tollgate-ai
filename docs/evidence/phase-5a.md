# Phase 5a Evidence

- Date: 2026-12-26
- Code: the commit that adds this file
- Environment: Windows 11 laptop. .NET SDK 10.0.405, Go 1.27.5, PostgreSQL 18 and Redis 8 in Docker 24.0.6

These are local runs with the scripted fake provider. No real provider was called.

## Results

| Check | Command | Result |
| --- | --- | --- |
| Control-plane tests, with a real PostgreSQL and Redis | `dotnet test` in `control-plane/` | 270 of 270 pass |
| Gateway tests, Windows, with a real Redis | `go test ./...` in `gateway/` | Pass |
| Gateway tests, Linux container, with the race detector | `go test -race ./...` | Pass. After the last fixes, only the three changed packages ran again |
| Go lint | `golangci-lint run`, v2.16.0 | 0 issues |
| Whole system in containers | `python tests/e2e/policy.py` | Pass |
| Deliberate breakage of the gateway, new or changed cases | `python tests/mutation/run.py <names>` | All caught |
| Deliberate breakage of the control plane, 16 cases by hand | One change at a time, then `dotnet test` | All caught |

The full list of gateway breakages runs in CI.

## Acceptance criteria

| Criterion | Tests |
| --- | --- |
| Several gateways never pass a limit together (INV-04) | `TestGatewaysTogetherNeverPassALimit`, `TestGatewaysShareOneConcurrencyLimit` |
| A refused request uses up nothing | `TestARefusedRequestConsumesNothing` |
| Closing twice closes once | `TestClosingReturnsTheLeaseAndTheUnusedTokens` |
| Without Redis, no new requests (FS-14) | `TestWithoutRedis`, and the whole-system run stops Redis |
| A tenant administrator cannot pass the tenant's limits | `LimitTests`, and the script checks all three scopes |
| A revoked key stops within 2 s | The whole-system run |

In the whole-system run, three revoked keys stopped after 0.3, 0.5, and 0.3 s, and a disabled tenant after 0.3 s. The time includes the poll interval of the test. These are single runs on a laptop, not a measured bound.

## Found along the way

An independent review of the finished code found one critical and two important defects. All are fixed, and each has a test and a deliberate breakage.

- **One tenant could stop policy for everyone.** The control plane accepted `rpm: 0` with a burst, but the gateway refused the whole snapshot because of it.
- **A lowered token limit did not hold at first.** Each request that had started under the old limit filled the new, smaller bucket again.
- **In an outage of Redis, failed admissions took the places** of finished requests that waited to be closed.

It also found that an admission could arrive after its own close, and that a very slow Redis could cost the relay its lock. Both are fixed. The second fix has no test.

## Limits of this evidence

- The connection to Redis with TLS was not tested.
- Valkey was not tested.
- Nobody measured how much delay admission adds.
- An emptied Redis is not handled yet. That is Phase 5c.
