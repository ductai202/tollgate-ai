# Phase 6a Evidence

- Date: 2026-12-26
- Code: the commit that adds this file
- Environment: Windows 11 laptop. .NET SDK 10.0.405, Go 1.27.5, PostgreSQL 18 and Redis 8 in Docker 24.0.6

These are local runs with the scripted fake provider and prepared answers.

## Results

| Check | Command | Result |
| --- | --- | --- |
| Control-plane tests, with a real PostgreSQL and Redis | `dotnet test` in `control-plane/` | 371 of 371 pass |
| Gateway tests, Windows, with a real Redis | `go test ./...` in `gateway/` | Pass |
| Gateway tests, Linux container, with the race detector | `go test -race ./...` | Pass |
| Go lint | `golangci-lint run`, v2.16.0 | 0 issues |
| Whole system in containers | `python tests/e2e/policy.py` | Pass |
| Deliberate breakage of the new or moved code | `python tests/mutation/run.py <names>` | 27 of 27 caught |

The full list of 144 gateway breakages runs in CI.

## Acceptance criteria

| Criterion | Tests |
| --- | --- |
| Random policies and health never lead to a forbidden deployment (INV-02) | `TestNoDecisionBreaksAHardRule`: 20,000 random cases against a second version of the rules |
| The same snapshot, health, and request give the same decision | The same test decides twice, the second time with another order in the document |
| Each strategy orders as designed | `TestStrategiesOrderTheAllowedDeployments`, `TestTheAliasChoosesItsDeployment` |
| The client hears which rule left nothing | `TestTheErrorNamesTheRuleThatLeftNothing`, `TestErrorsWhenNoDeploymentIsLeft` |
| The decision can be read afterwards | `TestTheDecisionCanBeReadInLogAndTrace` |
| Go and C# accept the same aliases | `TestRefusesTheSharedInvalidRouting`, `TestAcceptsWhatTheControlPlaneCompiles`, `RoutingTests` |

In the whole-system run, an alias had three deployments. The cheapest was in a region that the tenant does not allow. The second cheapest was used, and the log named the reason.

## Found along the way

An independent review found two important defects. Both are fixed, with tests that fail when a fix is taken out.

- **A deployment that never answers kept all requests of a `latency` alias.** Without a measurement it ranked first, to get one, and it never got one. A failed call now sends it to the last place for 5 minutes.
- **A temporary problem was reported as a wrong request.** If the only deployment that could express a request had no credential, the client got a 400, and would not have tried again. It now gets a 503.

The review also showed four broken versions of the code that no test noticed. Three have a test now. The fourth is which error the client sees when two adapters refuse the same request.

One older test depended on the speed of the machine, and failed under load. It now waits for the event and not for a time.

## Limits of this evidence

- No call was made to OpenAI or Anthropic.
- Latency was tested with artificial delays, not with real traffic.
- The time that a decision takes was not measured. That is Phase 7.
