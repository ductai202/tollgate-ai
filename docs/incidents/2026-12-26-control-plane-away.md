# The control plane and PostgreSQL were away for 20 minutes

- Date: 2026-12-26, a simulation on the whole system
- Traffic: 10 requests a second over two gateways, half of them streams
- Fault: PostgreSQL stands still, and the control plane is stopped
- Repeat it: `python tests/e2e/incidents.py control-plane`

## Summary

For 15 minutes clients noticed nothing. Then the gateways refused every request, as designed: a policy that nobody has confirmed for 15 minutes may miss a revoked key. After 5 more minutes the control plane came back, and requests passed again within 3 seconds. **No charge was lost:** 8,957 usage events had waited in Redis, and were in the ledger 4 seconds later.

| | Result |
| --- | --- |
| Failed requests | 3,206 of 16,976, all with `policy_expired` |
| Before the policy expired | 0 failed |
| First alert | TelemetryMissing, 4 minutes after the fault. PolicyOld followed 45 seconds later |
| Time from PolicyOld until clients saw errors | 10 minutes |
| Provider calls and ledger entries | 13,772 and 13,772 |

Raw data: [control-plane.json](data/control-plane.json).

## Timeline

![Dashboard: requests go on for 15 minutes, are refused for 5, and then pass again](images/control-plane-away.png)

| Second | What happened |
| --- | --- |
| 0 | Traffic starts |
| 132 | PostgreSQL stands still, and the control plane is stopped |
| 148 | The gateways call their policy stale, and go on |
| 375 | TelemetryMissing fires |
| 420 | PolicyOld fires |
| 1019 | The policy is 15 minutes old. All requests are refused |
| 1325 | GatewayErrors fires |
| 1334 | PostgreSQL runs again, and the control plane is started |
| 1337 | Both gateways have a fresh policy, and answer |
| 1338 | All waiting usage events are in the ledger |

## What the alerts and the runbook missed

- **Two things were broken, and the runbook described one at a time.** With PostgreSQL paused, the control plane starts, but cannot answer.
- **`docker compose start control-plane` refused to start it**, in a first try of this incident. Compose still called PostgreSQL unhealthy for some seconds after the pause.
- The runbook named "connection refused or timeout" as the sign. The real text was `lookup control-plane ... server misbehaving`, because a stopped container has no name in the network.
- **Usage events waiting showed 5, while thousands waited.** The control plane reports this number, so the panel kept the last value for 5 minutes, and then had none. UsageWaiting cannot fire in this time.
- GatewayErrors came 5 minutes after the first refused request. That is late, but PolicyOld had warned 10 minutes before.

## What changed

[Policy is old](../runbooks/policy-old.md) now has the sign of a stopped container, the order in which to start things, the command that works, and what the other alerts do meanwhile.

## Still open

- Nobody can see how many usage events wait while the control plane is away. The gateways could report it, because they already ask Redis. This is an idea, not a plan.
- If the limit of 15 minutes is right is a decision about risk: longer keeps clients working, but a key that is revoked in this time is only stopped if Redis still has its marker.
