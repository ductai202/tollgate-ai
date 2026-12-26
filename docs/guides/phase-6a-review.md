# Phase 6a Review Guide

A model name can now lead to several deployments. For each request, the gateway removes those that are not allowed, and takes the best of the rest. If the call fails, [Phase 6b](phase-6b-review.md) decides what follows. The [design](../architecture/routing-and-resilience.md#6a-choosing-a-deployment) gives the rules.

## Workflow

![Hard rules filter, health removes, the strategy ranks](../architecture/images/phase-6a-routing.png)

The step "Health" with open circuits came in [Phase 6c](phase-6c-review.md).

## Reading order

1. [`route.go`](../../gateway/internal/policy/route.go): `Decide` is the whole decision. `exclude` applies the hard rules, `compare` is the strategy.
2. [`route_test.go`](../../gateway/internal/policy/route_test.go): read the table tests first. `TestNoDecisionBreaksAHardRule` compares 20,000 random cases with a second, simple version of the rules.
3. [`routing.go`](../../gateway/internal/server/routing.go): `choose` connects the decision to a request. `speeds` measures the latency.
4. `validateAlias` in [`policy.go`](../../gateway/internal/policy/policy.go), and `CheckAlias` in [`RoutingRules.cs`](../../control-plane/src/ControlPlane/Routing/RoutingRules.cs): the same rules in Go and C#. Both are tested with [`invalid-routing.json`](../../contracts/snapshot/invalid-routing.json).

The [Go guide](go-for-csharp-developers.md#pure-decision) explains the techniques with C# next to them.

## Try it

[Which deployment was used, and why?](../../gateway/README.md#which-deployment-was-used-and-why) in the gateway README shows the log line to look for.

## Questions to check

- The cheapest deployment is in a region that the tenant does not allow. Where is it removed, and could a price of zero bring it back?
- One deployment supports `seed`, another supports tools. A request needs both. What does the client see?
- Why are the time to the first output and the total time not mixed?
- Why does a deployment without a measurement come first, and what does that cost?
- Two gateways choose differently for the same request. How would you explain it from the logs?

What was tested is in the [Phase 6a evidence](../evidence/phase-6a.md).
