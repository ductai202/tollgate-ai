# Phase 7c Review Guide

This part measures. All targets are met on one laptop, and one weak place in a sudden outage now has a number. The [design](../architecture/observability-and-load.md#7c-load) says what was planned.

## Workflow

![k6, the gateways, Redis, and the fake providers each have their own CPUs](../architecture/images/phase-7c-bench.png)

`run.py` starts the system, warms it up, lets k6 send load, and writes every run to a file. `charts.py` draws the charts from these files.

## Reading order

1. The [benchmark report](../benchmarks/README.md). Start with the table of targets, then "What these numbers cannot say".
2. [`chat.js`](../../tests/load/chat.js): one k6 script for all tests. Look at how it decides that a stream is complete.
3. [`run.py`](../../tests/load/run.py): each test is one method of `Bench`.
4. `serveProfiles` in [`main.go`](../../gateway/cmd/gateway/main.go), with `TestProfilesOnlyOnTheirOwnAddress`. This is the only change of product code.
5. The two small proxies, [Go](../../tests/load/proxies/go/main.go) and [C#](../../tests/load/proxies/dotnet/Program.cs). Is the comparison fair?

The [Go guide](go-for-csharp-developers.md#finding-out-where-the-time-goes) explains profiles.

## Try it

With Docker running, from the root of the repository. This only tries the script for a few minutes, and its numbers mean nothing:

```sh
python tests/load/run.py --quick overhead outage
```

## Questions to check

- Why does k6 start requests at a fixed rate, and does not wait for answers?
- The gateway says 1.0 ms at p99, and k6 finds 1.5 ms or more. Why are both right?
- Three gateways were not faster than two. Why is that no result about the gateway?
- Which clients does the 30-second rule for slow readers hit?

## For you to decide

**The first moment of an outage.** When a provider fails with 100 requests running, 10 of them reach the healthy provider, and 90 get an error. The [proposal](../benchmarks/README.md#outage-in-the-middle-of-100-requests) lets a healthy deployment accept more. The price is a larger wave on a small second provider.

The two questions of [Phase 7b](phase-7b-review.md#for-you-to-decide) are still open.

What was tested is in the [Phase 7c evidence](../evidence/phase-7c.md).
