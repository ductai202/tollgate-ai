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

## Advantages

- The gateway controls each write and flush, so it can disconnect a client that stops reading.
- The decoder enforces the strict input rule of [ADR-0005](0005-strict-compatibility.md) without a second validation library.
- Resets, cut streams, and slow responses happen over real connections, and cost no provider money.
- A snapshot with limits or an unbuilt routing strategy fails at startup, where an operator sees it.

## Trade-offs

| Alternative | What it does better | Why we did not choose it |
| --- | --- | --- |
| Gin or Echo | Ready routing and middleware helpers | The few routes here do not need them |
| `httputil.ReverseProxy` | Less code and no decoding cost | It cannot tell whether a stream finished |
| In-memory mock provider | Faster and simpler tests | It cannot show network failures |

The price is that we write and maintain request handling and a fake provider ourselves.

## Implementation

Built today (Phase 2):

- `New` in [server.go](../../gateway/internal/server/server.go) uses `http.ServeMux`. `write` in [chat.go](../../gateway/internal/server/chat.go) sets a write deadline with `http.ResponseController`.
- `ParseRequest` in [request.go](../../gateway/internal/api/request.go) and `Parse` in [policy.go](../../gateway/internal/policy/policy.go) use `encoding/json/v2` and reject unknown members.
- The [fake provider](../../gateway/internal/fakeprovider/provider.go) runs from [cmd/fakeprovider](../../gateway/cmd/fakeprovider/main.go). `scriptFrom` reads the `fake:` script.
- `validate` in `policy.go` refuses limits and any strategy other than `static`.

## Consequences

- One goroutine per stream reads from the provider and hands over one event at a time, which gives backpressure without a queue.
- Decoding every chunk costs CPU. Phase 7 measures it.
- Go 1.27 is the minimum version.
