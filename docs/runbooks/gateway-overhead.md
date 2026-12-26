# Gateway overhead

For 10 minutes, the gateway added more than 50 ms to the slowest 1 percent of requests (provider time not included).

## What clients notice

Answers, or first tokens, arrive later. Requests still work.

## Check first

1. Panel **Gateway overhead**. See if only p99 rose, or p50 too, and since when.
2. Panel **Redis duration p99**. Overhead includes the questions to Redis. A rise here at the same time points to Redis.
3. Panel **Active requests** and panel **Requests per second**. A rise means more load.
4. Panel **Gateway memory** and panel **Gateway goroutines**. A steady rise without more load points to a leak.
5. `docker stats --no-stream`
   Shows CPU and memory of each container. Look for a busy host or another process that takes the CPU.

## Causes and what to do

| You see | Cause | Do |
| --- | --- | --- |
| Redis duration is high | Redis is slow, or its host is busy | Free the host. Check `docker stats`. See [Admission unavailable](admission-unavailable.md) if refusals start |
| Short Redis peaks about once a minute | The control plane compares the counters with the ledger. Redis answers nobody else meanwhile | Note the number of tenants and keys. Report it |
| Load rose | Not enough gateway capacity | Add a gateway, or reduce the load |
| Memory or goroutines rise without load | A leak | Save the graphs and logs. Restart the gateway as in [Gateway errors](gateway-errors.md#what-not-to-do). Report it |

## What not to do

- Do not restart Redis. The local one would lose all counters and all usage events that are not yet in the ledger.
- Do not restart a gateway while the control plane is away. It would start without any policy.

## Afterwards

- `histogram_quantile(0.99, sum by (le) (rate(tollgate_overhead_seconds_bucket[5m])))` is below `0.05`.
- No money needs a correction.
