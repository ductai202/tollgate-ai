# 0014: Route by fixed rules, with hard rules first

- Status: Accepted on 2026-12-26
- Date: 2026-12-26

## Context

One model name can stand for several deployments that differ in region, price, speed, and abilities. A wrong choice can break a tenant's data rules, and a choice that nobody can explain is hard to operate.

## Decision

A pure function first removes what is not allowed, then ranks the rest by the strategy of the alias. Its inputs are the snapshot, one view of the health, and the features of the request. Attempts take their deployment only from its result. Every decision is written to the log and the trace.

Latency is measured by each gateway, and compared in coarse bands.

## Alternatives considered

- **One score for everything,** with weights for region, cost, and speed.
- **Share latency and health through Redis.**
- **Compare the exact latency.**
- **Weighted random choice.**
- **Let a language model choose.**

## Advantages

- No cost or speed can bring back a deployment that a tenant does not allow, because it is gone before the ranking.
- The same inputs give the same decision, so one can be repeated from the log, and tested with random inputs.
- Routing needs no network call, and still works when Redis is slow.
- Bands keep traffic from jumping between two deployments that are almost equal.

## Trade-offs

| Alternative | What it does better | Why we did not choose it |
| --- | --- | --- |
| One score | Finer balance between goals | A large enough weight can beat a data rule |
| Shared health | All gateways learn at once | One more write for each request, and one gateway's bad network would mislead all |
| Exact latency | Always the fastest | Traffic would switch with every small change |
| Weighted random | Spreads the load | Not repeatable, and nobody has needed it yet |
| Language model | May fit the task better | Costs time and money for each request, without a proven benefit |

We give up load balancing, and each gateway learns alone.

## Implementation

Built in Phase 6a.

- `Decide` in [`route.go`](../../gateway/internal/policy/route.go) is the pure function. It returns every deployment of the alias: first the usable ones in order, then the others with the rule that removed them.
- [`routing.go`](../../gateway/internal/server/routing.go) collects the health view before the decision, turns a refusal into the error for the client, and keeps the latency averages in memory.
- The control plane checks the same rules for an alias in [`RoutingRules.cs`](../../control-plane/src/ControlPlane/Routing/RoutingRules.cs). Both sides read the same file of [invalid examples](../../contracts/snapshot/invalid-routing.json).
- A test makes 20,000 random decisions and compares each with a second, simple version of the rules.

The [design](../architecture/routing-and-resilience.md#6a-choosing-a-deployment) has the details, and the [review guide](../guides/phase-6a-review.md) a reading order.

## Consequences

- Two gateways can choose differently at the same moment. The log says why.
- A deployment without a recent measurement is tried first, so `latency` sometimes sends requests to a slow one. If it gives no answer, it goes to the last place for 5 minutes.
- Cost is ranked by the output limit, not by the real output.
