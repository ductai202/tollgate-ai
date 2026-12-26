# Tests

Unit and integration tests live next to the code they cover, as is usual in Go and .NET. This folder only holds the checks that need more than one service.

| Kind | Where | Written in | Command |
| --- | --- | --- | --- |
| Unit and integration, gateway | `gateway/**/*_test.go` | Go | `go test ./...` in `gateway/` |
| Unit and integration, control plane | `control-plane/tests/ControlPlane.Tests` | C# (xUnit) | `dotnet test` in `control-plane/` |
| Contract between both services | The tests above, which read the same files in `contracts/` | Go, C# | As above |
| Whole system (end to end) | `tests/e2e` | Python, shell | `python tests/e2e/policy.py`, `python tests/e2e/telemetry.py`, `sh tests/e2e/smoke.sh` |
| Official client libraries | `tests/sdk` | Python, JavaScript | See `.github/workflows/gateway.yml` |
| Tests of the tests | `tests/mutation` | Python | `python tests/mutation/run.py` |
| Alert rules | `deploy/observability/alerts_test.yml` | Prometheus rules | See `deploy/README.md` |
| Load | `tests/load` | Python, k6 | `python tests/load/run.py`, see the [benchmark report](../docs/benchmarks/README.md) |

- Integration tests use a real PostgreSQL and a real Redis. The gateway tests also use a real HTTP server that plays the provider.
- Tests of the tests break the Go code on purpose, one change at a time, and check that a Go test fails. They are Python because they only start `go test` again and again.
- All of them run in CI for each pull request, except the load tests.
