# 0015: One circuit and one retry budget per deployment, in each gateway

- Status: Accepted on 2026-12-26
- Date: 2026-12-26

## Context

Retries help with a short failure and hurt in a long one: three attempts for each request triple the load on a provider that is already in trouble. Each attempt can also cost money.

## Decision

Each gateway keeps, for each deployment, a circuit and a retry budget. The circuit opens when half of at least 10 calls in 30 seconds failed, and at once if the account has no funds or the credential is refused. It closes after 3 successful probes, sent one at a time. Second and third attempts may be at most 10% of the requests of a deployment, with a minimum of 10 a minute.

## Alternatives considered

- **Only a maximum number of attempts.**
- **Only a circuit.**
- **Share the state through Redis.**
- **Use a library.**

## Advantages

- In an outage, load grows by about 10%, not by 200%.
- After about 10 failed calls, requests go directly to the next deployment, without a failed attempt first.
- An account without funds is left at the first answer, because time does not repair it.
- A provider that recovers gets one request at a time first.

## Trade-offs

| Alternative | What it does better | Why we did not choose it |
| --- | --- | --- |
| Only a maximum | Simple | Triples the load in an outage |
| Only a circuit | No budget to explain | Does not limit retries when less than half of the calls fail |
| Shared state | All gateways react together | Redis would decide about the health of providers, and one gateway with a bad network would close a provider for all |
| Library | Less code to write | The rules for what counts, funds, and `retry-after` are our own. What is left is small |

We accept that some clients see an error although another deployment would have worked: in a partial outage, and in the first moment of a full one, when more requests are running than the budget allows to repeat.

## Implementation

Built in Phase 6c:

- `circuits` in [circuit.go](../../gateway/internal/server/circuit.go) holds the state in memory, behind one lock. Calls and failures are counted in slots of 5 seconds. Each call needs a permit, which counts as a call at once, and a permit from before the last change of the circuit no longer counts.
- A failure that took longer than the window of 30 seconds is compared with the answers and failures that arrived in the window, not with the calls that started in it. The first version did not do this, and the [provider incident](../incidents/2026-12-26-provider-silent.md) showed that a silent provider then never opens the circuit. Calls that still wait do not count here. So if old streams break while many new calls have not answered yet, a healthy deployment can be left alone for about 15 seconds.
- `Decide` in [route.go](../../gateway/internal/policy/route.go) leaves out a deployment with an open circuit, as its last hard rule.
- `isFailure` in [attempts.go](../../gateway/internal/server/attempts.go) decides what counts. A stream counts as a success at its first output, and can still fail later.
- A probe that hangs keeps others out for 30 seconds at most.
- Each opening and closing is one line in the log.
- The rules are listed in [Routing and Resilience](../architecture/routing-and-resilience.md#6c-staying-away-from-what-is-broken).

The numbers are first values, chosen without a measurement. Phase 7 tests them with [incidents](../incidents/README.md) and under load.

## Consequences

- A gateway with little traffic may never open a circuit, and relies on the retry budget.
- A restarted gateway forgets what it knew, and learns it again.
