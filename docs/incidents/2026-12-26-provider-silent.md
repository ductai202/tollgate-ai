# A provider went silent, and nobody was told

- Date: 2026-12-26, a simulation on the whole system
- Traffic: 10 requests a second over two gateways, half of them streams. Clients give up after 60 seconds
- Fault: the first provider accepts connections and never answers, for 8 minutes. A healthy fallback is there the whole time
- Repeat it: `python tests/e2e/incidents.py provider`

## Summary

The gateway should have moved to the fallback. **It did not.** For 7 minutes every new request failed, the circuit stayed closed, and no alert fired. The cause was a defect in the circuit. It is fixed, and the same incident was played again.

| | Before the fix | After the fix |
| --- | --- | --- |
| How long new requests failed | About 420 s. Those of the last 60 s waited until the provider was back | About 65 s |
| Failed requests | 4,213 of 8,418 | 658 of 9,267 |
| Fallback used | Never | From second 65 of the outage |
| Alert | None | CircuitOpen, after 375 s |
| Charged with an estimate for calls without an answer | 712,011 micro-USD | 111,090 micro-USD |

Raw data: [before](data/provider-before.json) and [after](data/provider-after.json).

## Before the fix

![Dashboard: failed requests for eight minutes, while all three circuits stay closed](images/provider-before.png)

| Second | What happened |
| --- | --- |
| 0 | Traffic starts |
| 120 | The provider goes silent |
| 180 | The first streams fail with `provider_outcome_unknown`. Other clients give up |
| 180 to 602 | 5 streams fail each second, and as many clients give up. The circuit stays closed |
| 602 | The provider answers again. The requests that still waited succeed, after up to 60 seconds |

## After the fix

![Dashboard: one minute of failures, then the circuit opens and the fallback serves all requests](images/provider-after.png)

| Second | What happened |
| --- | --- |
| 120 | The provider goes silent |
| 185 | On each gateway, 10 streams have failed. The circuit opens, and new requests go to the fallback |
| 185 to 601 | All requests succeed, except the probes: one at a time still goes to the silent provider |
| 495 | CircuitOpen fires |
| 601 | The provider answers again |
| 687 | After three good probes on each gateway, the circuits close, and traffic returns |

## Why it happened

A circuit opens when half of the calls in the last 30 seconds failed. A silent provider is noticed only after 60 seconds. So the last 30 seconds were always full of newer calls that still waited, and these counted as calls that did not fail. Requests without streaming made it worse, because they never report a failure before their deadline of 10 minutes.

The unit test did not find it. It used a timeout of 100 milliseconds, so failures arrived inside the window.

## What the alerts and the runbook missed

- **No alert covered clients that fail because of a provider.** GatewayErrors leaves out provider errors on purpose, and CircuitOpen needs an open circuit.
- The command in step 4 of [Circuit open](../runbooks/circuit-open.md) listed requests that avoided the deployment, not those that called it.
- For the first 60 seconds only the panel **Active requests** showed that something was wrong.

## What changed

1. A failure that took longer than the window is compared only with calls that ended in the window ([circuit.go](../../gateway/internal/server/circuit.go)). `TestASilentProviderOpensTheCircuit` repeats the incident with a fake clock, and failed before the fix. A review then found that one quick failure after such late ones could open a healthy circuit. That was corrected after the second run, and does not change what it shows.
2. New alert ProviderErrors: more than 10% of requests fail because of a provider, for 5 minutes. It did not fire in the second run, because the outage for clients was too short. Its rule tests cover it.
3. New runbook [Provider errors](../runbooks/provider-errors.md), and a corrected command in Circuit open.

## Still open

- **The first minute of failures remains.** It is the 60 seconds that the gateway waits for a silent stream. A shorter time finds silence earlier, but cuts models that think for long without sending anything. This needs a decision by the developer.
- **An alias that gets only requests without streaming never opens its circuit for a silent provider.** ProviderErrors fires after the deadline of 10 minutes. If all clients leave before that, as half of them did here, no alert fires at all.
- A provider that sends the first token of each stream and then goes silent can keep the circuit closed, if a few other calls work.
- The estimates of the 658 calls stay in the budget until a platform administrator corrects them.
