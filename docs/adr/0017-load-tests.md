# 0017: Measure on one machine, with a steady arrival rate and a small reference in ASP.NET Core

- Status: Accepted on 2026-12-26
- Date: 2026-12-26

## Context

The [quality targets](../PRD.md#quality-targets) are guesses until they are measured. Load tests are easy to get wrong: the generator can be the limit, or a slow system gets less load and looks good. The project also uses Go for the data plane, and must not claim that Go is faster without a measurement.

## Decision

Use k6 with a fixed arrival rate, on the developer's laptop, with fixed CPUs for each part. Measure the overhead twice, inside and outside of the gateway. Publish every run with its raw data. Compare two equally small proxies, in Go and in ASP.NET Core.

## Alternatives considered

- **A fixed number of clients that wait for each answer.**
- **Machines of GitHub Actions, or rented servers.**
- **Compare the whole gateway with a small ASP.NET Core proxy.**
- **Compare with YARP, the proxy library of Microsoft.**
- **No comparison.**

## Advantages

- A slow answer cannot hide behind less load.
- Two measurements of the same number show an error in one of them.
- Anybody with Docker can repeat the tests.
- The comparison is fair, because both sides do the same work.

## Trade-offs

| Alternative | What it does better | Why we did not choose it |
| --- | --- | --- |
| Fixed number of clients | Simple, cannot overload the system | Hides the slowest answers. Used only for streams, where the number at the same time is the question |
| GitHub machines | Same machine type for everybody | Shared, with fewer CPUs, so results change between runs |
| Rented servers | Closest to production | Costs money, and is not needed for the first numbers |
| Whole gateway against a small proxy | Less code | The gateway does more work, so the result would mean nothing |
| YARP | A real product | It is a finished library with its own features, so it does not do the same work |

A laptop has other programs and gets warm. We accept less exact numbers, repeat each run three times, and show how far the runs are apart.

## Implementation

Only designed, for Phase 7c. The tests are in [Observability, Faults, and Load](../architecture/observability-and-load.md#7c-load).

## Consequences

- The numbers hold for this machine only.
- The two small proxies exist only for the comparison, and are not part of the product.
