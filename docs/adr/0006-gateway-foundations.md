# 0006: Standard library gateway, and a separate fake provider

- Status: Proposed
- Date: 2026-12-24

## Context

The gateway's hard problems are streaming, cancellation, and strict input handling. Failures must be tested as they happen on a network, without paying a real provider.

## Decision

- Use `net/http` with no web framework. Routing needs are small, and `http.ResponseController` gives the per-write deadlines that slow clients require.
- Use `encoding/json/v2`. It matches names exactly, rejects duplicate names, and reports the path of an unknown field. The older package silently accepts the first two, which would break the rule in ADR-0005.
- Run the fake provider as its own HTTP server. A message starting with `fake:` carries a script, so any client can trigger a failure through the gateway.
- Refuse a snapshot that contains policy this version cannot enforce, such as limits, instead of ignoring it.

## Alternatives considered

- **A framework such as Gin or Echo.** Convenient, but adds a layer over the parts that need the most control.
- **`httputil.ReverseProxy`.** Good for forwarding bytes. This gateway must parse and check every event to know whether a stream finished.
- **An in-memory mock provider.** Faster, but cannot show connection resets, buffering, or half-open connections.

## Consequences

- One goroutine per stream reads from the provider and hands over one event at a time, which gives backpressure without a queue.
- Decoding every chunk costs CPU. Phase 7 measures it.
- Go 1.27 is the minimum version.
