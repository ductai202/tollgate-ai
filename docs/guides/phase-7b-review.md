# Phase 7b Review Guide

This part breaks the system on purpose. It found one serious defect, which is fixed. The [design](../architecture/observability-and-load.md#7b-faults) says what was planned.

## Workflow

![Each incident: normal traffic, a fault, detection, runbook, recovery, and a written report](../architecture/images/phase-7b-incident.png)

## Reading order

1. The three [incident reports](../incidents/README.md). Start with [the silent provider](../incidents/2026-12-26-provider-silent.md), which was played before and after the fix.
2. `good`, `late`, and `bad` in [`circuit.go`](../../gateway/internal/server/circuit.go), and `TestASilentProviderOpensTheCircuit` in [`circuit_test.go`](../../gateway/internal/server/circuit_test.go). The only other change of product code: the counters of refusals begin at 0, in [`metrics.go`](../../gateway/internal/server/metrics.go).
3. ProviderErrors in [`alerts.yml`](../../deploy/observability/alerts.yml), with its four cases in [`alerts_test.yml`](../../deploy/observability/alerts_test.yml).
4. [`faults.py`](../../tests/e2e/faults.py): the three faults that CI repeats. `rolling` replaces gateways, `slow` stops Redis for moments, `failover` lets a copy take over that is behind.
5. [Failure tests](../architecture/failure-tests.md): all 22 scenarios, each with its test.
6. One [runbook](../runbooks/README.md) of your choice. Could you follow it at night?

The [Go guide](go-for-csharp-developers.md#a-permit-that-must-be-returned) explains the test clock.

## Try it

With Docker running, from the root of the repository. The first takes 3 minutes, the second 16:

```sh
python tests/e2e/faults.py
python tests/e2e/incidents.py provider --keep
```

While the second runs, watch the dashboard at <http://127.0.0.1:13000>, and follow the runbook of the alert that fires.

## Questions to check

- A provider goes silent. Why did the old circuit never open, although every call failed?
- 100 streams run through a gateway that is replaced. What does each client see?
- Redis fails over, and the copy is 30 seconds behind. Which money is lost for good, and which only for a moment?
- The control plane is away for 20 minutes. When do clients notice, and who should not be restarted?
- An alias gets no streams at all, and its provider goes silent. What happens? Is that good enough?

## For you to decide

- The gateway waits 60 seconds for a silent stream. Less finds an outage earlier, and cuts models that think for long. The first incident shows what it costs.
- Requests without streaming wait 10 minutes for a silent provider, and never open the circuit. If clients leave earlier, no alert fires. A shorter limit for them, or an alert on clients that leave, would close this gap.

What was tested is in the [Phase 7b evidence](../evidence/phase-7b.md).
