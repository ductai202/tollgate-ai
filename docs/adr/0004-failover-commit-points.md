# 0004: Allow failover only before content commit

- Status: Accepted on 2026-12-24
- Date: 2026-12-23

## Context

A failed request may still have been processed and billed. Joining two models' partial outputs produces a response that neither model wrote. Reasoning models can also stay silent for a long time, and intermediaries may close an idle connection.

## Decision

Track HTTP commit and content commit separately. Another attempt is allowed only before content commit. Keep-alive comments may commit HTTP earlier without ending the chance to fall back.

Attempts with an uncertain outcome are retried only when the alias opts in, except for an explicit 5xx, which is retried within the normal bounds.

## Alternatives considered

- **Never fall back once headers are sent.** Simpler, but it loses failover exactly for slow reasoning models.
- **Buffer the whole response.** Allows late failover but defeats streaming and makes memory unbounded.
- **Continue from the partial output on another provider.** Changes the meaning of the response and hides the failure.
- **Always retry timeouts.** Higher success rate, but silently doubles cost.

## Consequences

- After HTTP commit, errors arrive inside the stream, so clients must handle both forms.
- A default alias will not recover from a first-token timeout. Operators opt in, knowing the cost.
- Provider events with no visible text, such as reasoning, count as progress but not as content.
