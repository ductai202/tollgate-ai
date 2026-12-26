# Reading the Gateway Code as a C# Developer

This guide explains the Go techniques and design patterns used in `gateway/`, by comparing them with C# and ASP.NET Core. It covers only what this code uses.

Go snippets are copied from the source, sometimes shortened with `// ...`. C# snippets show the nearest equivalent and are not part of the project.

**Where to start:** read [the path of one request](#1-the-path-of-one-request), then [Go basics](#2-go-basics-you-need-first). Leave [streaming](#4-concurrency-and-streaming) for last, because it is the hardest part.

## 1. The path of one request

```mermaid
sequenceDiagram
    participant C as Client
    participant H as handle
    participant X as chat
    participant R as receive (second goroutine)
    participant P as Provider
    C->>H: POST /v1/chat/completions
    H->>X: create exchange, start trace
    X->>X: authenticate, read body, parse, route, reserve
    X->>R: start (again if this attempt fails)
    R->>P: send request
    loop each event
        P-->>R: event
        R-->>X: one item over a channel
        X-->>C: checked and rewritten event
    end
    X-->>C: [DONE], or an explicit error
    X->>H: return
    H->>H: write one log line, close the trace
```

| Read in this order | What it does | ASP.NET Core equivalent |
| --- | --- | --- |
| [`cmd/gateway/main.go`](../../gateway/cmd/gateway/main.go) | Reads settings, creates objects, starts and stops | `Program.cs` |
| [`server/server.go`](../../gateway/internal/server/server.go) | Routes, server limits, shutdown | Endpoint mapping and Kestrel options |
| [`server/exchange.go`](../../gateway/internal/server/exchange.go) | State of one request, log line, error response | Middleware with a custom `HttpContext` |
| [`api/request.go`](../../gateway/internal/api/request.go) | Parses and validates the body | DTOs, `System.Text.Json`, a validator |
| [`policy/policy.go`](../../gateway/internal/policy/policy.go) | Keys, tenants, and the checks of a snapshot | A domain service over immutable data |
| [`policy/route.go`](../../gateway/internal/policy/route.go) | Chooses the deployment | A pure static method with LINQ-like filters and sorting |
| [`server/routing.go`](../../gateway/internal/server/routing.go) | Collects health, measures speed, maps refusals to errors | The caller of that method, plus a small singleton cache |
| [`policy/store.go`](../../gateway/internal/policy/store.go) | Holds the snapshot in force and its age | A singleton with a `volatile` field |
| [`distribution/poller.go`](../../gateway/internal/distribution/poller.go) | Fetches new snapshots | A `BackgroundService` |
| [`admission/admission.go`](../../gateway/internal/admission/admission.go) | Asks Redis whether a request may start | A client for a Lua script, with StackExchange.Redis |
| [`server/reserve.go`](../../gateway/internal/server/reserve.go) | Reserves before the call, settles after it | A `try`/`finally` around the call |
| [`provider/provider.go`](../../gateway/internal/provider/provider.go) | Translates to and from each provider's format | Strategy behind an interface |
| [`server/upstream.go`](../../gateway/internal/server/upstream.go) | Calls the provider | A typed `HttpClient` |
| [`server/attempts.go`](../../gateway/internal/server/attempts.go) | Tries again, or moves to the next provider | A Polly pipeline with retry and fallback |
| [`server/circuit.go`](../../gateway/internal/server/circuit.go) | Keeps requests away from what fails | A Polly circuit breaker |
| [`server/chat.go`](../../gateway/internal/server/chat.go) | Streaming and cancellation | A streaming endpoint |
| [`server/metrics.go`](../../gateway/internal/server/metrics.go) | Counts and measures | A class around `Meter`, from `System.Diagnostics.Metrics` |
| [`cmd/gateway/telemetry.go`](../../gateway/cmd/gateway/telemetry.go) | Decides where metrics and traces are sent | `AddOpenTelemetry()` in `Program.cs` |
| [`sse/reader.go`](../../gateway/internal/sse/reader.go) | Splits bytes into events | A parser over `PipeReader` |

## 2. Go basics you need first

### Quick translation

| Go | C# |
| --- | --- |
| Package (one folder) | Namespace, and also the unit of visibility |
| `Name` with a capital letter | `public` |
| `name` with a small letter | Visible in the whole package, close to `internal` |
| `internal/` folder | Importable only from inside the parent folder. The compiler enforces it |
| `struct` | `struct`: assignment copies it |
| `*T` | Reference to a `T`, which may be `nil` |
| `func (s *Server) chat(...)` | Instance method. `s` is `this`, with a name you choose |
| `[]T` (slice) | Like `List<T>`, but really a view over an array |
| `map[K]V` | `Dictionary<K,V>`. Reading a missing key returns the zero value and does not throw |
| `x := 1` | `var x = 1;` |
| `any` | `object` |
| `const` group with a shared prefix | Often used where C# has an `enum` |
| `defer f()` | `finally`, or `using` |
| `panic` | An exception for programming errors only |
| `go f()` | Close to `_ = Task.Run(f)` |
| `chan T` | `Channel<T>` |
| `context.Context` | `CancellationToken` plus deadline plus `Activity.Current` |

There are no classes, no inheritance, no constructors, no overloads, and no `async`/`await`. A function named `New...` plays the role of a constructor.

### Zero values instead of null

Every type has a default: `0`, `""`, `false`, or `nil`. A plain `int64` therefore cannot tell "not sent" from "sent as 0". The request type uses pointers where that difference matters, as C# would use `int?`:

```go
MaxCompletionTokens *int64          `json:"max_completion_tokens,omitzero"`
// ...
Temperature         *float64        `json:"temperature,omitzero"`
```

The text in backticks is a **struct tag**. It does the job of `[JsonPropertyName]` and `[JsonIgnore(Condition = WhenWritingDefault)]`.

### Value or pointer

Assigning a struct copies it. `Upstream` uses that to build a changed request without touching the original, like `with` on a C# record:

```go
upstream := *r
upstream.Model = model
```

The copy is shallow. `Messages` in both still point to the same data, so the code never edits that data afterwards.

A `range` loop also copies each element. When the code needs a pointer to the real element, it uses the index, as in `index` in `policy.go`:

```go
for i := range items {
	id := name(&items[i])
```

### Errors are return values

Go has no `try`/`catch` for normal failures. A function returns the error as its last result, and the caller handles it at once:

```go
snapshot, err := policy.Parse(raw, options)
if err != nil {
	return err
}
```

This looks repetitive, but every exit is visible. In C#, any line may throw, and the reader cannot see it.

| Go | C# |
| --- | --- |
| `fmt.Errorf("policy: decode snapshot: %w", err)` | `new Exception("...", inner)` |
| `errors.Is(err, admission.ErrNotAsked)` | `catch` for one known error, looking through inner exceptions |
| `errors.AsType[*http.MaxBytesError](err)` | `ex is MaxBytesException e`, looking through inner exceptions |
| `_ = resp.Body.Close()` | Deliberately ignoring a result |

This project has two kinds of error on purpose. `error` is for internal details, and `*api.Error` is safe to show to clients. Code must convert one into the other explicitly, so internal text cannot leak by accident.

> **Trap.** An interface holding a nil pointer is not equal to `nil`. If a function returned a nil `*api.Error` through the type `error`, then `err != nil` would be true. That is why functions such as `ParseRequest` return `*api.Error` itself.

### `defer`

`defer` runs a call when the function returns, whatever the exit path. Several of them run in reverse order.

```go
b.mu.Lock()
defer b.mu.Unlock()
```

This is C#'s `lock (_mu) { ... }`. Unlike a C# lock, a Go `sync.Mutex` cannot be locked twice by the same goroutine. That would deadlock.

One line in `chat` is easy to misread:

```go
defer context.AfterFunc(s.life, func() { cancel(errShutdown) })()
```

`AfterFunc` runs **now** and registers a callback for shutdown. It returns a function that removes the callback, and only that last call, the final `()`, is deferred. In C#:

```csharp
using var registration = life.Register(() => Cancel(Reason.Shutdown));
```

### Interfaces are satisfied automatically

A type never says `: IReader`. Having the right methods is enough. `io.Reader` needs one method, so this small type can be passed anywhere a stream is expected:

```go
func (r watchedReader) Read(p []byte) (int, error) {
	r.dog.start()
	defer r.dog.stop()
	return r.source.Read(p)
}
```

Go style is to keep interfaces small, and to add one only when there are two real implementations. That is why this code has no `IPolicyService` or `IGatewayServer`.

`provider.Adapter` was added when there were two real implementations, `openAI` and `anthropic`. Neither type names the interface. `For` returns one of them:

```go
// For returns the adapter for a provider name that policy has accepted.
func For(name string) Adapter {
	if name == "anthropic" {
		return anthropic{}
	}
	return openAI{} // the fake provider speaks this format too
}
```

### Generics

They work as in C#, with square brackets. `index` builds a dictionary for four different types and rejects empty or duplicate names:

```go
func index[T any](kind string, items []T, name func(*T) string) (map[string]*T, error) {
```

```csharp
static Dictionary<string, T> Index<T>(string kind, IList<T> items, Func<T, string> name)
```

## 3. Design patterns in this code

| Pattern | Where | Why |
| --- | --- | --- |
| Composition root | `run` in `main.go` | One place creates and connects everything |
| Constructor injection | `server.New` | Dependencies are visible, with no container |
| Middleware | `Server.handle` | Every request gets an ID, a trace, and one log line |
| Context object | `exchange` | Holds the state of one request |
| Adapter | `provider.Adapter` | Keeps each provider's format out of the server |
| Background worker | `distribution.Poller` | Policy is updated beside the requests, never during one |
| Immutable snapshot | `policy.Snapshot` | Safe to read from many requests without locks |
| Parse once, then trust | `policy.Parse`, `api.ParseRequest` | Bad data stops at the edge |
| Pure decision | `Snapshot.Decide` | Easy to test with random inputs, and repeatable from a log |
| Decorator | `watchedReader` | Adds a timeout to any stream |
| Producer and consumer | `receive` and `relayStream` | Reads and writes at the same time, without a queue |
| Functional options | OpenTelemetry's `sdktrace.With...`, `json.RejectUnknownMembers(true)` | Optional settings without overloads |

### Composition root and injection

```go
func run(ctx context.Context, getenv func(string) string, output io.Writer) error {
```

`main` only calls `run` with the real environment. Tests call `run` with a fake `getenv` and an in-memory output. **Passing a function is the simplest form of dependency injection**: in C# you might define `IEnvironment`, while here a `Func<string, string>` is enough.

There is no DI container. `server.New(config, store, credentials, gate, logger, tracers)` is an ordinary call, so a missing dependency is a compile error and not a runtime one.

### Middleware

`handle` takes a function and returns a new one that adds behavior around it:

```go
func (s *Server) handle(name string, next func(*exchange)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// ...
		defer ex.record(name, started)
		next(ex)
	}
}
```

`defer` guarantees the log line even if `next` panics. The outcome starts as `"panic"` and is replaced on every normal path, so a crash is never logged as a success.

### Context object

`exchange` keeps the request, the response writer, and the fields that will be logged. Handlers set fields as they learn them, and `record` writes them once at the end. One request makes one log line, which is easier to search than many small ones.

It also remembers whether the headers were sent, in `committed`. After that point the status code cannot change, so `fail` sends the error inside the stream instead.

### Immutable snapshot, parsed once

`policy.Parse` either returns a snapshot that is fully valid, or an error. After that nothing changes it, so all requests read it without locks. The C# equivalent is a singleton built from `ImmutableDictionary`, validated in its factory.

`Parse` also **fails fast**: if the policy contains something this version cannot enforce, such as limits, the gateway refuses the whole snapshot. Ignoring it would let an administrator believe that a limit is active.

New policy does not change the snapshot. It replaces it:

```go
type Store struct {
	current atomic.Pointer[confirmed]
}
```

`atomic.Pointer[T]` is a reference that one goroutine can replace while others read it, like `Volatile.Read` and `Volatile.Write` on a field in C#. The snapshot and the time it was confirmed are in one small struct, `confirmed`, so a reader never sees a new snapshot with an old time. With two separate fields, it could.

`handle` calls `s.policies.Current()` once and keeps the result in the `exchange`. A request that started with version 7 ends with version 7, even if version 8 arrives in between. It is the same idea as `IOptionsSnapshot<T>`, which stays the same during one request.

### Pure decision

`Decide` in `policy/route.go` chooses the deployment for a request. It reads no clock, no network, and no shared state. Everything that changes, such as speed, is collected before the call and passed in as `View`:

```go
func (s *Snapshot) Decide(key *Key, model string, view View, need Features) (Decision, error)
```

In C# it would be a static method without injected services. That is why one test can check 20,000 random cases in about a second.

Three techniques in it:

- **A closure for a repeated step.** `remaining` is a local function that applies one rule and says whether anything is left. It captures `candidates`, like a local function in C# that captures a variable.
- **Sorting by several keys.** `cmp.Or` returns its first value that is not zero, so this line means `OrderBy(first).ThenBy(priority).ThenBy(id)`:

  ```go
  return cmp.Or(first, cmp.Compare(a.priority, b.priority), cmp.Compare(a.Deployment.ID, b.Deployment.ID))
  ```

  Then `slices.SortStableFunc` moves the excluded ones to the end and keeps the order of the others. LINQ's `OrderBy` is always stable, `slices.SortFunc` is not.
- **An error with data.** `Refusal` is a struct with an `Error()` method, so it is an error. The caller gets it back with its fields:

  ```go
  refusal, _ := errors.AsType[*policy.Refusal](err)
  ```

  ```csharp
  var refusal = err as RefusalException; // null if it is something else
  ```

  Unlike an exception, the function returns the error **and** the decision. The log needs both.

### A loop that returns its failures

In C#, retry is often a Polly pipeline around a call that throws. Here it is a plain loop in `run`, because the rules need facts that a generic library does not have: whether the client has output, whether the provider may have billed, and which reservation is open.

`try` does not throw, and does not answer the client. It returns `nil`, or a value that describes the failure:

```go
type failure struct {
	outcome   string
	err       *api.Error // for the client, or nil if nobody is left to tell
	again     scope
	uncertain bool // the provider may have done the work. Only the alias can allow a repeat
}
```

So one place decides what happens next, and the client hears of a failure only when nothing follows.

`scope` is Go's form of an enum. `iota` counts up from 0 in a `const` block, so `nowhere` is the zero value: a failure that says nothing is not repeated.

```go
type scope int

const (
	nowhere scope = iota
	elsewhere
	anywhere
)
```

`exchange` belongs to the whole request, and `attempt` to one call. What differs between two calls, such as the credential, the usage, or the reservation, is only in `attempt`. Nothing of a failed call can leak into the next one, because the next one is a new object.

**A channel that never fires.** `pause` waits for a timer, a keep-alive, or cancellation. For a request without a stream, `quiet` returns a `nil` channel. In a `select`, a `nil` channel is never ready, so that case is simply off. In C#, you would pass a `Task` that never completes to `Task.WhenAny`.

### A permit that must be returned

`circuits.enter` returns a `*permit`, or `nil` if the call is not allowed. In C#, the permit would be an `IDisposable` in a `using` block. In Go, a deferred call does the same:

```go
defer func() { ex.permit.leave() }()
```

Why the extra function? `defer ex.permit.leave()` would look up `ex.permit` **now**, when it is still `nil`. The function looks it up at the end, when it is the permit of the last attempt.

`leave` starts with `if p == nil { return }`. In C#, a method call on `null` throws. In Go, a method with a pointer receiver runs, and can check for `nil` itself.

`circuits` has one `sync.Mutex` for all deployments, like one `lock` object. Each method holds it for a few additions and never during a call, so requests do not wait for each other in practice.

A permit also carries a `generation`, a number that grows when the circuit opens or closes. This is the idea of a `rowversion` column: a result that belongs to an older version is ignored.

**A test clock for hours of silence.** `TestASilentProviderOpensTheCircuit` plays five minutes of traffic in a few milliseconds. `synctest.Test` gives the test its own clock, like `FakeTimeProvider` in .NET, but the code under test does not need to know about it: `time.Now` and `time.Sleep` simply use the fake clock. `time.AfterFunc(time.Minute, ...)` is a `Timer` that fires once. The test found what a test with a short timeout had hidden: a failure that arrives later than the window looks at the wrong calls.

### Measuring what happens

`metrics.go` holds all instruments of the gateway. The ideas are the same as in `System.Diagnostics.Metrics`:

| C# | Go with OpenTelemetry |
| --- | --- |
| `meter.CreateCounter<long>(...)`, `counter.Add(1, tags)` | `meter.Int64Counter(...)`, `counter.Add(ctx, 1, metric.WithAttributes(...))` |
| `meter.CreateHistogram<double>(...)` | `meter.Float64Histogram(...)` |
| `meter.CreateObservableGauge(...)` with a callback | `meter.Int64ObservableGauge(...)` with a callback |
| `activitySource.StartActivity("routing")` and `using` | `ctx, span := tracer.Start(ctx, "routing")` and `defer span.End()` |
| `Activity.Current`, found by itself | The span travels in `ctx`. Without the right `ctx`, a span has no parent |

Three techniques in this file:

**`must`** turns "a value or an error" into a value, and panics on an error. It is only for errors that the programmer made, such as a wrong name. `regexp.MustCompile` works the same way. Never use it for something that a user or the network can cause.

**A callback reads the state when it is needed.** Nobody updates the gauge of the circuits. Each time that metrics are sent, `states()` looks at the circuits. So the gauge cannot disagree with them.

**`defer` evaluates its arguments at once**, and this can be useful:

```go
defer ex.waitedSince(time.Now())
```

`time.Now()` runs now, and `waitedSince` runs when the function ends. One line measures the whole function. This is the opposite of the trap in `defer ex.permit.leave()` above.

`telemetry.go` in `cmd/gateway` decides where everything goes. The rest of the code gets two interfaces, `trace.TracerProvider` and `metric.MeterProvider`, so the tests can read metrics from memory instead.

### Finding out where the time goes

The load tests ask the running gateway for a profile. In .NET you would use `dotnet-counters` and `dotnet-trace`. Go has this built in: the package `net/http/pprof` serves profiles over HTTP.

| .NET | Go |
| --- | --- |
| `dotnet-trace collect` | `GET /debug/pprof/profile?seconds=15` |
| `dotnet-gcdump collect` | `GET /debug/pprof/heap` |
| `dotnet-stack report` | `GET /debug/pprof/goroutine?debug=1` |
| PerfView, or the profiler of Visual Studio | `go tool pprof -top file`, or `-http=:8000` for a view in the browser |

Try it with the profile of the benchmark, from `gateway/`:

```sh
go tool pprof -top -cum ../docs/benchmarks/data/cpu-profile.pb.gz
```

**flat** is the time in the function itself, and **cum** also counts what it called. In Visual Studio they are "Self CPU" and "Total CPU".

`serveProfiles` in `main.go` has one trap to know. Importing `net/http/pprof` also adds its pages to `http.DefaultServeMux`, a global object. A server that uses it would show them to everybody. All our servers have their own `ServeMux`, so nothing leaks. A profile can contain prompts and keys, so the address is off by default.

The function gives back another function, `closeProfiles`, and the caller writes `defer closeProfiles()`. That is the short form of returning an `IDisposable` and putting it into a `using`.

### Background worker

`Poller.Run` is what `ExecuteAsync` of a `BackgroundService` is in C#:

```go
select {
case <-ctx.Done():
	return
case <-time.After(wait):
}
```

This waits like `await Task.Delay(wait, stoppingToken)`. There is no exception when the program stops: the `ctx.Done()` case is chosen and the function returns. `run` in `main.go` starts it with `go poller.Run(polling)`.

The fields under "Used only by the goroutine that runs the poller" have no lock. This is a rule for the reader. `go test -race` in CI reports a race if a test triggers one. `problem` is different: the ops page reads it from another goroutine, so it is an `atomic.Pointer`.

With a snapshot file there is no poller, so the variable is `nil`. `poller.Problem` still works, because **a method can be called on a nil pointer** and `Problem` checks for it first. In C#, the call itself would throw a `NullReferenceException`.

### Per-stream state object

A stream arrives in pieces, so one event can depend on earlier ones. `NewStream` returns a new object for each response:

```go
type anthropicStream struct {
	created   int64
	open      map[int]*openBlock // by the provider's block index
	toolCalls int
	held      []api.Chunk // arguments the gateway fills in, kept until the stop reason is known
	stop      string
	usage     anthropicUsage
}
```

```go
func (s *anthropicStream) Translate(event sse.Event) ([]api.Chunk, bool, error) {
```

This is a C# class that holds parser state. `Translate` returns the chunks for one event, `done` when the whole answer has finished, and `err` where C# would throw. Only `relayStream` calls it, so it needs no lock.

The object is needed because the two formats end differently. For the answer "Hi", the events map like this:

| Event from Anthropic | What the object remembers | Sent to the client |
| --- | --- | --- |
| `message_start` | Input tokens | The role `assistant` |
| `content_block_start`, type `text` | Block 0 is text | Nothing |
| `content_block_delta`, "Hi" | Nothing | "Hi" |
| `message_delta`, `end_turn` | The stop reason and output tokens | Nothing yet |
| `message_stop` | Nothing | `finish_reason: "stop"`, then `[DONE]` |

If the connection breaks after `message_delta`, the client has not seen a finish reason, so it cannot mistake the cut answer for a complete one. The [Phase 3 review guide](phase-3-review.md) shows every case in a diagram.

### Calling a script in Redis

[`admission.go`](../../gateway/internal/admission/admission.go) keeps the scripts in their own `.lua` files:

```go
//go:embed admit.lua
admitSource string
```

`//go:embed` looks like a comment, but it tells the compiler to put the file into the program. It is Go's `EmbeddedResource`, checked at compile time: a missing file does not build.

`redis.NewScript(...).Run` sends only the hash of the script, and the whole text only if Redis does not know it yet. StackExchange.Redis does the same in `ScriptEvaluate`.

The scripts share a function in `month.lua`. Go joins the texts with `monthSource + admitSource`, because Redis runs one text at a time.

**Large numbers for money.** `Price.Cost` in [`policy.go`](../../gateway/internal/policy/policy.go) multiplies with `big.Int`, Go's `BigInteger`, because tokens times price can pass 64 bits. Go has no operators for it: `new(big.Int).Mul(a, b)` is `a * b`, and the method changes its receiver and returns it, so calls can be chained.

**A nullable number is a pointer.** Go has no `long?`. In `policy.Limit`, `RPM *int64` is `nil` for "no limit" and points to `0` for "blocked". Read it with `*l.RPM`, after a check for `nil`. The tests write `new(int64(7))`, which gives a pointer to 7.

**An interface at the place of use.** `server` defines `Gate` with the two methods it needs. `admission.Redis` never mentions it, and still fits. The tests put a `scriptedGate` there. In C#, `RedisGate` would have to say `: IGate`.

There is a trap: a `nil` pointer inside an interface is not equal to `nil`. An interface value holds a type and a pointer, and it is `nil` only if both are missing. That is why `run` in `main.go` first checks `limits != nil`, and only then puts it into `gate`:

```go
var gate server.Gate
if limits != nil {
    gate = limits
}
```

With `var gate server.Gate = limits`, the check `gate != nil` would be true without Redis, and the first request would crash. C# has no such case.

### A background worker

`KeepSweeping` in [`admission.go`](../../gateway/internal/admission/admission.go) is what a `BackgroundService` is in C#: a loop with a pause, until it is told to stop.

```go
select {
case <-ctx.Done():
    return
case <-time.After(pause):
}
```

This is `await Task.Delay(pause, stoppingToken)`. Go has no host that starts and stops workers, so `run` does it: `go func()` starts the loop, `stopSweeping()` cancels its context, and `<-swept` waits until the goroutine closed that channel. `defer` runs these steps in the reverse order of their lines in the file, so the connection to Redis closes only after everything that uses it has ended.

### Work that outlives the request

`settle` in [`reserve.go`](../../gateway/internal/server/reserve.go) shows three techniques:

```go
ctx, cancel := context.WithTimeout(context.WithoutCancel(ex.r.Context()), ex.server.config.AdmissionTimeout)
```

- `context.WithoutCancel` keeps the values of the request, such as the trace, but ignores that the client has left. In C#, you would pass `CancellationToken.None` instead of `HttpContext.RequestAborted`.
- `s.unsettled.Go(func() { ... })` starts a goroutine and counts it. `Shutdown` calls `s.unsettled.Wait()`. In C#, you would keep the tasks in a list and call `Task.WhenAll`.
- `settling` is a channel with 1,000 places, used as a semaphore. `select` with `default` tries to take a place without waiting, like `SemaphoreSlim.Wait(0)`.

### Patterns left out on purpose

- **Repository, mediator, and service layers.** There is no database here, and one call path does not need indirection.

## 4. Concurrency and streaming

### Goroutines instead of `async`/`await`

A goroutine is a very cheap thread managed by Go. The code looks blocking, but a waiting goroutine does not hold an operating system thread. The result is similar to `await`, without marking every method as `async`.

`net/http` already runs each connection in its own goroutine, so handlers can simply wait.

### Context: cancellation that carries a reason

`context.Context` is passed as the first argument, like a `CancellationToken`. A child context is cancelled when its parent is, like a linked token source.

```go
ctx, cancel := context.WithCancelCause(ex.r.Context())
defer cancel(nil)
ctx, release := context.WithTimeoutCause(ctx, s.config.RequestTimeout, errDeadline)
defer release()
```

Four things can stop a request here, and each must be reported differently:

| What happened | How it reaches the context | Logged outcome |
| --- | --- | --- |
| The client left | `net/http` cancels the request's context | `client_cancelled` |
| The request took too long | Timeout with `errDeadline` | `deadline` |
| The provider went silent | The watchdog calls `cancel(errProviderIdle)` | `provider_error`, or `partial` after output was sent |
| The gateway is stopping | `s.life` triggers `cancel(errShutdown)` | `shutdown` |

`context.Cause(ctx)` returns the first reason, and `abort` turns it into the right error. A C# `CancellationToken` has no built-in reason, so you would check several token sources one by one.

### Channels: one goroutine reads, the other writes

A stream has two slow sides. The gateway must notice a silent provider and still send a keep-alive to the client. One loop that waits for the provider cannot do both, so the work is split:

- `receive` reads from the provider and puts events on a channel.
- `relayStream` takes events from the channel and writes to the client. It is the only one that writes a response.

```go
items := make(chan received)
go ex.receive(ctx, cancel, at, &unexecuted, items)
```

This channel has **no buffer**: a send waits until the other side takes the item. If the client is slow, `relayStream` is slow, `receive` stops reading, and TCP slows the provider down. This is **backpressure**, and it keeps memory small however long the answer is. The nearest C# code is `Channel.CreateBounded<Received>(1)`, which can hold one item.

### `select`: wait for whichever comes first

```go
select {
case item, open = <-items:
case <-ex.quiet():
	if err := ex.sendEvent(keepAlive); err != nil {
		// ... the client is gone
	}
	continue
}
```

This is close to `await Task.WhenAny(nextItem, silenceTimer)`. The difference is that `select` takes only the winner, so no unfinished read is left behind.

`open` is false when the channel is closed and empty, as when `ReadAllAsync` ends.

### Never leave a goroutine behind

A goroutine that waits forever is a leak. Two safeguards prevent it here. Either one is enough today, so a later change to one of them does not cause a leak at once.

**Every send can be abandoned.** `give` in `receive` waits for the reader or for cancellation, never for the reader alone:

```go
select {
case out <- item:
	return true
case <-ctx.Done():
	return false
}
```

**The parent waits for the child.** On every exit, `relayStream` cancels and then reads until the channel closes:

```go
defer func() {
	cancel(nil)
	for range items { //nolint:revive // wait for the receiver to exit
	}
}()
```

In `receive`, `defer close(out)` is registered first, so it runs **last**, after the provider connection is closed. When the loop above ends, everything has been cleaned up. In C# this would be `cts.Cancel(); await receiverTask;`.

> **Trap.** `net/http` recovers a panic in the handler's own goroutine. A panic in a goroutine you start yourself, such as `receive`, **stops the whole process**. In C#, an exception in a forgotten `Task` does not. Keep such goroutines small, and return errors instead of panicking.

### The watchdog: a timeout for one wait

`HttpClient.Timeout` in C# covers a whole call. A stream may correctly last minutes, so the useful question is "how long has the provider been silent?".

`watchdog` starts a timer before each read and stops it afterwards. Time spent waiting for a slow *client* is not counted, so the provider is not blamed for it. `watchedReader` adds this around any `io.Reader`, as a decorator over `Stream` would.

### Give up on a read without cancelling the request

When a provider answers 429, `refusal` reads the body to learn whether the account is out of money. The provider may stall in the middle of that body. The status is already known, so the gateway should stop reading and still answer:

```go
impatience := time.AfterFunc(patient, func() { _ = resp.Body.Close() })
body, _ = io.ReadAll(io.LimitReader(resp.Body, enough)) // the status alone still gives a safe answer
impatience.Stop()
```

`time.AfterFunc` runs a function later, in its own goroutine, like a one-shot `System.Threading.Timer`. Closing the body makes the blocked read return with an error, and the code continues with what it has.

**Why not cancel the context?** `give` waits in a `select` for the reader or for cancellation. If both are ready, Go picks one **at random**. With a cancelled context, the same refusal was sometimes reported as "outcome unknown". The first version had this bug, and `TestConformanceRefusalWithStalledBody` now guards it.

### Sharing data safely

| Data | Protection |
| --- | --- |
| `Snapshot` | Never changes after `Parse` |
| `Store` | `atomic.Pointer`, with one writer |
| `Server.ready` | `atomic.Bool`, like `Volatile` or `Interlocked` |
| `exchange` | Changed by one goroutine only. `receive` just reads fields that were set before it started |
| `syncBuffer` in tests | `sync.Mutex` |

The race detector (`go test -race`) reports unsafe access while tests run. .NET has no built-in equivalent.

### Graceful shutdown

`Shutdown` in `server.go` works in steps, like `IHostApplicationLifetime` with a shutdown timeout:

1. Readiness turns false, so a load balancer stops sending traffic.
2. The server takes no new connections and lets active requests finish.
3. When the drain time ends, `s.endLife()` cancels the rest. Clients receive an explicit error and not a cut connection.
4. If some connections still do not close, they are closed by force and logged.

## 5. Smaller techniques worth knowing

**Unknown outcome.** `send` uses `httptrace` to learn whether the request headers were written. If they were not, the provider certainly did not run the request. If they were, it may have run and been billed, so the client is told not to retry automatically.

**Reading with a limit.** `io.LimitReader(resp.Body, limit+1)` reads one byte more than allowed. If that byte arrives, the response is too large. Without the extra byte, "exactly at the limit" and "too large" would look the same.

**Read the type first, then the rest.** An Anthropic event can be of a type that does not exist yet, with fields of any shape. `Translate` first decodes only `type`:

```go
var kind struct {
	Type string `json:"type"`
}
if err := json.Unmarshal(event.Data, &kind); err != nil {
	return nil, false, err
}
if !slices.Contains(knownEvents, kind.Type) {
	return nil, false, nil // ping, and event types added later in any shape
}
```

The struct has no name because it is used once, like an anonymous type that you can deserialize into. In C#, you would read `type` from a `JsonDocument` before calling `Deserialize<T>`.

**JSON that is kept as it is.** `jsontext.Value` holds a piece of JSON without decoding it, like `JsonElement` or `JsonRawValue`. The adapter uses it for tool schemas, which it passes on and does not need to understand. A JSON `null` is a value too, not an absent field, so the code checks `Kind() == 'n'` as well as `nil`.

**A pointer for "not set".** `Strict *bool` is C#'s `bool?`. It has three states: absent, `false`, and `true`. The adapter refuses an explicit `false`, and accepts an absent value.

**Constant-time comparison.** `subtle.ConstantTimeCompare` is C#'s `CryptographicOperations.FixedTimeEquals`. An unknown key is also compared, with zeros, so its response time does not reveal that it is unknown.

**A local type to avoid recursion.** In `request.go`, `type plain Part` creates a type with the same fields but none of the methods. Decoding into it does not call the custom decoder again. A C# `JsonConverter` has the same problem when it calls the serializer for its own type.

**Sorted map keys.** Go changes map iteration order on purpose. `slices.Sorted(maps.Keys(fields))` makes the error for a bad request the same every time.

## 6. How the tests work

| Go | C# with xUnit |
| --- | --- |
| `func TestName(t *testing.T)` | `[Fact]` |
| A table of cases with `t.Run(name, ...)` | `[Theory]` with `[InlineData]` |
| `t.Errorf` | Records a failure and continues |
| `t.Fatal` | Records a failure and stops this test |
| `t.Cleanup(f)` | `Dispose` |
| `t.Helper()` | Reports the caller's line, not the helper's |

There is no assertion library. Tests use plain `if`.

`start` in [`harness_test.go`](../../gateway/internal/server/harness_test.go) runs the real gateway against a real fake provider over local TCP, like `WebApplicationFactory` with a real port. Nothing is mocked, because broken connections and slow clients are exactly what has to be tested.

`expect` in [`metrics_test.go`](../../gateway/internal/server/metrics_test.go) asks again and again until a metric has the expected series, and fails after 5 seconds. A request is counted just after its client has the answer, so one look could come too early. It always compares **all** series of the metric. An extra label then fails the test.

`TestFreshnessDuringAnOutage` in [`poller_test.go`](../../gateway/internal/distribution/poller_test.go) checks a limit of 15 minutes in a few milliseconds. `synctest.Test` runs the test in a bubble with its own clock. When every goroutine in it is waiting, the clock jumps to the next timer. .NET has `FakeTimeProvider` for this, but there the code must accept a `TimeProvider` and the test moves the clock. In Go, `time.Now` and `time.Sleep` just work. The price: a real network connection does not count as waiting, so the test gives the client a fake `RoundTripper`, which is Go's `HttpMessageHandler`.

`forEachProvider` in [`conformance_test.go`](../../gateway/internal/server/conformance_test.go) runs one check against the fake, OpenAI, and Anthropic formats, with prepared replies for the last two. In xUnit you might write an abstract test class, with one subclass per provider. Here a `dialect` value holds what differs, so no inheritance is needed.

`TestSharedKeyExample` in [`contract_test.go`](../../gateway/internal/policy/contract_test.go) reads the same file as `KeyTests` in the control plane, to prove that Go and C# hash a key the same way. Two details differ from C#:

- The path is relative (`../../../contracts/…`), because `go test` always runs in the folder of the package. A .NET test runs in `bin`.
- `map[string]any` is like `Dictionary<string, object>`. In `policy["keys"].([]any)`, the `.([]any)` is a type assertion, like the cast `(List<object>)policy["keys"]`. A wrong type panics, which is fine in a test.

The same file has three more shared tests. `TestAcceptsWhatTheControlPlaneCompiles` reads a snapshot that the C# compiler wrote. `TestRefusesTheSharedInvalidRouting` and `TestSharedCapabilities` read files that `RoutingTests` in C# reads too. Three details in them:

- `type object = map[string]any` with `=` gives a type a second name, like `using Object = Dictionary<string, object>` in C#. Without `=` it would be a new type.
- `slices.DeleteFunc` changes the slice it gets, unlike LINQ's `Where`. That is why the test clones the list first.
- `reflect.DeepEqual` compares maps and slices by content. `==` does not compile for them.

## 7. Learn by trying

Run these from `gateway/`. Predict the result first.

1. Watch one behavior at a time:

   ```sh
   go test ./internal/server -run TestAcceptance04 -v
   ```

2. In `receive`, replace the body of `give` with `out <- item; return true`, and run `go test ./internal/server`. The tests still pass. Which other safeguard helps? If you also delete the `for range items` loop in `relayStream`, a goroutine leaks when a write to the client fails. No test catches that today. How would you write one?
3. In `Translate` in `internal/provider/openai.go`, change `if !s.finished {` to `if false {`. Which test fails, and what would a client wrongly believe?
4. In `chat`, remove the `context.AfterFunc` line and run `go test ./internal/server -run TestAcceptance08`. Which of its two tests fails?
5. Start the gateway as described in its [README](../../gateway/README.md), and stop it with Ctrl+C during a stream.

Undo each change with `git restore internal/server/chat.go`, or `git restore internal/provider/openai.go` for exercise 3. That discards all uncommitted edits in the file.

## 8. Further reading

- [A Tour of Go](https://go.dev/tour/): basics, in the browser
- [Effective Go](https://go.dev/doc/effective_go): style and idioms
- [Pipelines and cancellation](https://go.dev/blog/pipelines): the pattern behind `receive` and `relayStream`
- [ADR-0006](../adr/0006-gateway-foundations.md): why this gateway uses the standard library
