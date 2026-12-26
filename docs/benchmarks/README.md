# Benchmark Report

- Measured: 2026-12-27, from 03:25 to 05:45, on one laptop
- Code: commit `6dda301`. Limit, slow clients, and outage: `22f2005`. Revocation: `3dd22ac`. The later commits only change tests
- Raw data: every run is in [`data/`](data), with its settings and the CPU and memory of each container
- Repeat it: `python tests/load/run.py`, about 90 minutes

**These numbers hold for this laptop only.** The model provider is a fake that answers at once, so they show the cost of the gateway, and not how fast a model answers.

## Results against the targets

| Target | Result | Met |
| --- | --- | --- |
| NFR-01: at most 10 ms added at p99, 500 requests/s | 1.5 to 2.9 ms added, in six runs | Yes |
| NFR-02: 1,000 streams at the same time on one gateway, no error | 18,000 streams in three runs, no error | Yes |
| NFR-03: memory per slow stream stays bounded | 42 KiB of Go memory for each, the same with 100, 300, and 600 streams, and flat for a minute | Yes |
| NFR-04: a revoked key stops within 2 s at p99 | 0.53 s at p99, 0.56 s at most, with 200 keys | Yes |
| NFR-05: gateways serve for 15 minutes without the control plane | They did, in the [incident](../incidents/2026-12-26-control-plane-away.md) of Phase 7b | Yes |
| NFR-06: one limit holds over all gateways | 619 requests passed three gateways, 620 were allowed | Yes |
| NFR-07: no stream ends silently at a shutdown | None did, in the [fault tests](../evidence/phase-7b.md) of Phase 7b | Yes |
| NFR-08: no key or prompt in telemetry | The [search for canary strings](../evidence/phase-7a.md) of Phase 7a finds none | Yes |

One result is not good: in a sudden outage, [90 of 100 clients get an error although a healthy provider is there](#outage-in-the-middle-of-100-requests).

## How it was measured

![k6, the gateways, Redis, and the fake providers each have their own CPUs](../architecture/images/phase-7c-bench.png)

- Intel laptop with 4 cores and 8 threads. Docker has all 8 threads, called CPUs here, and 7.6 GB. Two of these CPUs can share one core, so the parts still disturb each other a little.
- The gateway has 2 CPUs, the provider 2, k6 2, Redis 1, and everything else 1. Telemetry is on, with 1 of 10 traces, and so are limits, budgets, and the ledger.
- k6 starts requests at a fixed rate, also when the gateway gets slow.
- The CPU use of all other programs was recorded. One test was repeated because a cleanup program of Windows was running.

## Overhead

500 requests/s for 60 seconds, first to the provider alone, then through the gateway. All values are milliseconds.

| Telemetry | Run | Provider alone, p99 | Through the gateway, p99 | Added at p50 | Added at p95 | Added at p99 |
| --- | --- | --- | --- | --- | --- | --- |
| On | 1 | 0.66 | 2.17 | 0.59 | 0.89 | 1.52 |
| On | 2 | 0.58 | 2.35 | 0.59 | 1.05 | 1.77 |
| On | 3 | 0.62 | 2.32 | 0.60 | 0.99 | 1.69 |
| Off | 1 | 0.59 | 2.19 | 0.59 | 1.04 | 1.60 |
| Off | 2 | 0.62 | 3.48 | 0.60 | 1.15 | 2.86 |
| Off | 3 | 0.64 | 2.14 | 0.61 | 0.94 | 1.51 |

- The gateway's own metric says 0.3 ms at p50 and 1.0 ms at p99. It is lower because it does not see the network between k6 and the gateway.
- Telemetry on or off makes no difference that is larger than the difference between runs.
- The gateway used 35 to 37% of one CPU.

## Limit of one gateway

The load goes up in steps of 20 seconds, until the target misses more than 1% of the requests or p99 is above one second.

![p99 with rising load, for the provider alone and through the gateway](images/limit.svg)

| | Followed until | First step it could not follow | CPU of the gateway there |
| --- | --- | --- | --- |
| Provider alone | 5,000/s | 6,000/s | |
| Gateway, run 1 | 2,500/s | 3,000/s | 148% of 200% |
| Gateway, run 2 | 3,000/s | 4,000/s | 162% |
| Gateway, run 3 | 2,000/s | 2,500/s | 134% |

- **Up to 2,000 requests/s, p99 stayed below 70 ms.** Above that, it rises fast.
- No request failed. Those that are missing were never sent, because all 1,000 clients of k6 were still waiting.
- **What breaks first is not clear.** The gateway did not use its 2 CPUs fully, and Redis stayed below 70% of one. The CPUs share cores with each other, so the laptop itself is close to its limit. With only 1 CPU, the gateway is clearly the limit, see [below](#several-gateways).
- These steps use up to 1,000 connections, and the overhead test at most 200. That is why p99 at 500 requests/s is higher here, at 3.5 to 8 ms.

**Where the CPU time goes,** at 1,000 requests/s, from [this profile](data/cpu-profile.pb.gz):

| Part | Share |
| --- | --- |
| Two calls to Redis for each request | 27% |
| Log line and metrics of each request | 14% |
| Call to the provider | 15% |
| Copy the answer to the client | 11% |

The rest is mostly the HTTP server and the Go runtime. About a third of the whole is time in the operating system for network calls, spread over these parts. No single part is a cheap repair, and no target is missed, so nothing was changed.

## Streams

1,000 clients at the same time for 60 seconds. Each stream has 100 pieces, one every 100 ms.

| Run | Streams | Errors | First piece, p50 | First piece, p99 | CPU | Memory of the container |
| --- | --- | --- | --- | --- | --- | --- |
| 1 | 6,000 | 0 | 111 ms | 560 ms | 47% | 179 MiB |
| 2 | 6,000 | 0 | 121 ms | 228 ms | 49% | 208 MiB |
| 3 | 6,000 | 0 | 125 ms | 267 ms | 54% | 250 MiB |

The provider itself waits 100 ms before the first piece. The slow ones are from the start, when 1,000 clients arrive at once. The memory of the container grew from run to run. The live objects did not: 18.7 MB before run 2, and 18.3 MB before run 3. A test of several hours would show whether it stops growing. We did not run one.

## Slow clients

Each client asks for 20 MB and reads slowly, for one minute.

| Clients | Each reads | Go memory for each | Memory of the container | What happened |
| --- | --- | --- | --- | --- |
| 100 | 200 bytes/s | 57 KiB | 28 MiB | **The gateway ended them after about 30 seconds** |
| 100 | 2,000 bytes/s | 40 KiB | 41 MiB | All kept |
| 100 | 20,000 bytes/s | 40 KiB | 53 MiB | All kept |
| 300 | 20,000 bytes/s | 42 KiB | 106 MiB | All kept |
| 600 | 20,000 bytes/s | 42 KiB | 189 MiB | All kept |

- The container needs more than the Go memory: about 280 KiB for each client, with buffers of the operating system.
- **A client that reads, but very slowly, is cut too.** The rule is "no data accepted for 30 seconds". The operating system accepts new data only after a larger part of its buffer is free. At 200 bytes/s, that takes longer than 30 seconds. A model writes some hundred bytes in a second and a person's connection is much faster, so this should hurt nobody.
- The client did not notice the end within the minute, because it still had old data to read. We saw it in the memory of the gateway, which fell to the value from before.

## A provider that fails

50 streams start every second. The first deployment fails all the time.

| Fault | Second deployment | Clients with an answer | Clients with an error | Calls to the broken one |
| --- | --- | --- | --- | --- |
| 429 | No | 0 | 3,001 | 12 |
| 429 | Yes | 3,001 | 0 | 12 |
| No answer | No | 0 | 7,501 | 3,012 |
| No answer | Yes | 4,488 | 3,012 | 2,990 |

- With 429, the circuit opens after a few calls, and the fallback takes everything. No client notices.
- With no answer, the gateway learns nothing for 60 seconds. All 3,012 requests from that time get an error, which is not repeated because the model may have run. After that, the fallback takes everything. The first [incident](../incidents/2026-12-26-provider-silent.md) shows the same.

## Outage in the middle of 100 requests

100 requests are running when their provider begins to answer 503. A second, healthy deployment is there.

| Run | Answers | Errors | Repeated on the broken one | Moved to the healthy one |
| --- | --- | --- | --- | --- |
| 1 | 10 | 90 | 10 | 10 |
| 2 | 10 | 91 | 10 | 10 |
| 3 | 10 | 91 | 10 | 10 |

Each deployment accepts second and third attempts for at most 10% of its own requests in the last minute, and always at least 10. The healthy one had no requests of its own yet, so it accepted 10, and refused the rest. This protects it from a sudden wave, but here it had nothing else to do. [ADR-0015](../adr/0015-circuits-and-retry-budget.md) accepted this knowingly. Now there is a number for it.

It only concerns requests that are already running. Later ones go to the healthy deployment first, because the circuit of the broken one is open.

**Proposal, not done. The developer decides:** a deployment that had no failure in the last minute accepts more moves from others, for example 100 a minute. Repeats on the same deployment keep the minimum of 10. The price is a larger wave on a small second provider.

## Slow Redis

200 requests/s for 40 seconds. Every 3 seconds, Redis stands still.

| Redis stands still for | Answers | Refused with 503 | p50 | p99 |
| --- | --- | --- | --- | --- |
| Never | 8,001 | 0 | 1.1 ms | 3.5 ms |
| 0.1 s | 8,001 | 0 | 1.1 ms | 122 ms |
| 0.4 s | 8,001 | 0 | 1.1 ms | 422 ms |
| 1.5 s | 6,891 | 1,110 | 1.3 ms | 971 ms |

Short stops only cost time. After one second the gateway refuses, as designed, because it cannot check the limits.

## Several gateways

Each gateway has 1 CPU here, and the provider only 1.

![p99 with rising load, for 1, 2, and 3 gateways](images/several-gateways.svg)

| Gateways | Followed until | First step it could not follow |
| --- | --- | --- |
| 1 | 1,500/s | 2,000/s, with 89% CPU |
| 2 | 3,000/s | 4,000/s, with 85% CPU each |
| 3 | 2,500/s | 3,000/s, with 60% CPU each |

- Two gateways do twice the work of one.
- **Three were not better than two, and this test cannot say if they could be.** The gateways had CPU time left, but k6 used a whole CPU, and 8 CPUs are not enough for more load. That needs several machines.
- **One limit over three gateways:** 600 requests a minute with a burst of 20, for one minute at 100 requests/s. 619 passed, 5,382 were refused, and at most 620 were allowed.

## Revoked keys

200 keys are revoked one after the other, while 100 other requests/s go on. The time starts when the administrator sends the request.

| | p50 | p95 | p99 | Longest |
| --- | --- | --- | --- | --- |
| The Admin API has answered | 9 ms | 30 ms | 33 ms | 89 ms |
| The gateway refuses the key | 494 ms | 517 ms | 532 ms | 564 ms |

A background worker writes the marker of a revoked key into Redis, and looks for new ones about twice a second. The time hardly varies because each key was revoked right after the last one had stopped, so always just after the worker had looked. Half a second is therefore close to the longest wait, not the average.

## Size of a request

Median of p50 and p99 over three runs, in milliseconds.

| Prompt | Rate | Provider alone, p50 | Gateway, p50 | Provider alone, p99 | Gateway, p99 |
| --- | --- | --- | --- | --- | --- |
| 1 KB | 200/s | 0.45 | 1.01 | 0.72 | 1.97 |
| 100 KB | 100/s | 0.66 | 1.99 | 1.49 | 4.09 |
| 1 MB | 20/s | 2.24 | 7.87 | 5.95 | 15.03 |

A prompt of 1 MB costs about 6 ms more, because the gateway reads and checks all of it.

## Go and ASP.NET Core

Two proxies that do the same small work: check a token, change the model name, and pass the answer on. **They are not the gateway, and this does not compare the languages in general.** One developer wrote both in a short time, and neither was tuned.

![CPU use with rising load for both proxies](images/proxies.svg)

| Three runs each | Go | ASP.NET Core |
| --- | --- | --- |
| p50 at 500 requests/s | 0.51 to 0.53 ms | 0.51 to 0.53 ms |
| p99 at 500 requests/s | 1.1 to 1.4 ms | 1.4 to 1.6 ms |
| CPU at 500 requests/s | 18% | 24 to 26% |
| CPU at 2,000 requests/s | 50 to 56% | 75 to 80% |
| CPU with 500 streams | 27 to 32% | 32 to 33% |
| Most memory in the test at 500 requests/s | 16 to 107 MiB | 58 to 106 MiB |
| Followed until | 4,000 to 5,000/s | 4,000 to 5,000/s |

- **For a client, both are the same.** A real model needs hundreds of milliseconds, so half a millisecond does not matter.
- The Go proxy used less CPU at medium load, about a third less at 2,000 requests/s. Near the limit, both are equal, and there k6 is a limit too.
- Speed alone would not justify Go here. The reason is in [ADR-0001](../adr/0001-control-and-data-plane.md): learning Go is a goal of this project.

## What these numbers cannot say

- How a server, a cloud network, or a real provider behaves.
- What happens after hours. The longest single run took 150 seconds.
- How the limits behave with many tenants. All requests had one or two keys, which is the worst case for one counter in Redis, and the best case for memory.
