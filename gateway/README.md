# Gateway (data plane)

Go service on the LLM request path. An alias can lead to several deployments at OpenAI, Anthropic, or the scripted fake provider. The gateway chooses one for each request, and another one if that fails before the first output.

## Run

Needs Go. The version in `go.mod` is downloaded automatically. Start the provider and the gateway in two terminals, from this directory:

```sh
go run ./cmd/fakeprovider
```

```sh
TOLLGATE_SNAPSHOT_FILE=../contracts/snapshot/examples/development.json \
TOLLGATE_PROVIDER_HOSTS=127.0.0.1:9090 \
TOLLGATE_ALLOW_INSECURE_FAKE=true \
go run ./cmd/gateway
```

Send a request. This development key is public on purpose and works only with the fake provider:

```sh
KEY="tgw_k_dev_$(printf 'de%.0s' $(seq 32))"
curl -N http://127.0.0.1:8080/v1/chat/completions \
  -H "Authorization: Bearer $KEY" \
  -d '{"model":"chat-default","stream":true,"messages":[{"role":"user","content":"hi"}]}'
```

## Trigger failures

A message that starts with `fake:` holds a script for the fake provider. This one disconnects after two events, so the stream ends with an error and no `[DONE]`:

```json
{"role": "user", "content": "fake:{\"text\":\"abc\",\"chunk_runes\":1,\"disconnect_after\":2}"}
```

A deployment whose upstream model is such a script always follows it. So one alias can have a deployment that fails, and one that answers.

All options are listed in [`internal/fakeprovider/provider.go`](internal/fakeprovider/provider.go).

## Configuration

| Variable | Default | Meaning |
| --- | --- | --- |
| `TOLLGATE_CONTROL_PLANE_URL` | None | Where to get policy, only scheme and host. Set this or `TOLLGATE_SNAPSHOT_FILE` |
| `TOLLGATE_CONTROL_PLANE_TOKEN_FILE` | None | File with the service token. Required with the URL. Read for each poll |
| `TOLLGATE_ALLOW_INSECURE_CONTROL_PLANE` | `false` | Allows HTTP to the control plane. Only for a private network |
| `TOLLGATE_SNAPSHOT_FILE` | None | Policy from one file, for development. An invalid one stops startup |
| `TOLLGATE_REDIS_URL` | None | Redis with the counters, as `rediss://host:port`. Required with a control plane. Without it, a snapshot file must not contain limits |
| `TOLLGATE_REDIS_PASSWORD_FILE` | None | File with the password. Read for each new connection |
| `TOLLGATE_ALLOW_INSECURE_REDIS` | `false` | Allows `redis://`, without TLS. Only for a private network |
| `TOLLGATE_PROVIDER_HOSTS` | None | Hosts the gateway may call, separated by commas |
| `TOLLGATE_ALLOW_INSECURE_FAKE` | `false` | Allows HTTP to the fake provider |
| `TOLLGATE_CREDENTIALS_DIR` | None | Directory with one file per `credential_ref`. Required for a real provider. Read for each call, so a secret can be added or replaced at any time |
| `TOLLGATE_LISTEN` | `:8080` | Public API |
| `TOLLGATE_OPS_LISTEN` | `:8081` | `/livez`, `/readyz`, and `/policy`. Keep it internal |
| `TOLLGATE_PPROF_LISTEN` | None | Serves memory and CPU profiles on this address, for load tests. **They can hold prompts and keys, so never open it where real traffic runs** |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | None | Sends traces and metrics over OTLP/HTTP to one address |
| `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` | None | Sends only traces, to exactly this address |
| `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT` | None | Sends only metrics, to exactly this address |
| `OTEL_TRACES_SAMPLER` | One trace in ten | A [standard sampler](https://opentelemetry.io/docs/languages/sdk-configuration/general/), such as `always_on` for development |
| `OTEL_METRIC_EXPORT_INTERVAL` | `15000` | Milliseconds between two exports of metrics |

If nobody receives the telemetry, requests go on, and the log says so at most once a minute.

## Which policy is in force?

`GET /policy` on the internal port shows the version, its age, why the last update failed, and each model that this gateway cannot call. The client of such a model only sees `503 no_healthy_deployment`. See the [review guide](../docs/guides/phase-4c-review.md) for the rules.

## Which deployment was used, and why?

The log line of each request has a `route`: the usable deployments in the order of the decision, then those left out, with the reason.

```json
{
  "strategy": "cost",
  "route": [
    { "deployment": "d_b", "estimated_cost_micro_usd": 1000 },
    { "deployment": "d_a", "estimated_cost_micro_usd": 3000 },
    { "deployment": "d_c", "refused": "region" }
  ],
  "deployment": "d_b",
  "attempts": [{ "deployment": "d_b", "outcome": "completed", "provider_status": 200 }]
}
```

`attempts` lists each call of a provider with its outcome. [When another one follows](../docs/architecture/routing-and-resilience.md#6b-more-than-one-attempt) depends on the failure.

`refused` is `region`, `retention`, `context`, `gateway` (host not allowed, or no credential), `request` (the provider's API cannot express it), `circuit` (it failed too often), `retry_budget` (no more retries this minute), or the name of a missing capability. `latency_band` is absent if this gateway has no measurement from the last 5 minutes, and 99 if the deployment was tried but did not answer. The rules are in the [design](../docs/architecture/routing-and-resilience.md#6a-choosing-a-deployment).

## Why is a deployment not used?

If half of at least 10 calls in 30 seconds fail, or 10 streams within 30 seconds give up after 60 seconds of silence, the gateway stops calling the deployment for a while. It stops at once if the account has no funds, or if the provider refuses the credential. The log says `circuit opened`, with the counts and the time, and later `circuit closed`. Each gateway decides for itself, and a restart forgets it. The numbers are in the [design](../docs/architecture/routing-and-resilience.md#6c-staying-away-from-what-is-broken).

After you repair an account or a credential, the gateway finds out by itself in 2 to 3 minutes at most.

## Stop or replace a gateway

On `SIGTERM` the gateway takes no new requests, and lets the running ones end for 25 seconds. A stream that is still open then gets the error `stream_interrupted`. Closing the last reservations can take a few seconds more. **Give it 40 seconds before it is killed.** Docker waits only 10 by default, and then clients see a stream that just stops. The Compose files here set `stop_grace_period: 40s`.

## Metrics

| Metric | Labels | Meaning |
| --- | --- | --- |
| `tollgate.requests` | `alias`, `stream`, `outcome`, `error_code` | Finished chat requests |
| `tollgate.requests.active` | `stream` | Chat requests that are running |
| `tollgate.request.duration` | `alias`, `stream` | Whole request, until its reservation is closed. The client has its answer before that |
| `tollgate.overhead` | `stream` | Time until the answer, or its first part, without the client's upload, the provider, and pauses before a retry |
| `tollgate.first_output` | `deployment` | From the call of the provider to the first output of a stream |
| `tollgate.provider.calls` | `deployment`, `outcome`, `kind` | Finished calls. `kind` is `first`, `retry`, or `fallback` |
| `tollgate.provider.duration` | `deployment`, `stream` | Whole call |
| `tollgate.circuit.state` | `deployment` | 0 closed, 1 probing, 2 open. Only for deployments that were called |
| `tollgate.tokens` | `alias`, `deployment`, `direction`, `basis` | Charged tokens |
| `tollgate.cost.micro_usd` | `alias`, `deployment`, `basis` | Charged money. The ledger is the exact source |
| `tollgate.cost.ratio` | `deployment` | Real cost divided by the estimate |
| `tollgate.admissions.refused` | `reason` | Attempts that a limit or a problem with Redis stopped |
| `tollgate.redis.duration` | `operation`, `result` | Questions to the counters |
| `tollgate.settlements.waiting` | None | Reservations that could not be closed yet |
| `tollgate.policy.age` | None | Seconds since the control plane confirmed the policy |

The metrics of the Go runtime are sent too. A tenant, a key, or a request is never a label. If the client asks for an unknown model, `alias` is `none`, so nobody can create new series from outside.

## Test

The limits are tested against a real Redis. Without it, those tests are skipped:

```sh
docker run --detach --name tollgate-test-redis --publish 127.0.0.1:16379:6379 redis:8-alpine
```

`TOLLGATE_TEST_REDIS` selects another server. Never use one with real data.

```sh
go test ./...
python ../tests/mutation/run.py
```

The race detector needs a C compiler. Without one, use the Go image from the repository root:

```sh
docker run --rm -v "$PWD:/src:ro" -w /src/gateway golang:1.27.5 go test -race ./...
```

`tests/sdk` drives the gateway with the official OpenAI Python and TypeScript SDKs. Start the fake provider and the gateway as in [Run](#run), then:

```sh
pip install -r ../tests/sdk/requirements.txt && python ../tests/sdk/check.py
npm ci --prefix ../tests/sdk && node ../tests/sdk/check.mjs
```

## Live test

`TestLive` sends a few small requests to a real provider: one completion, one stream, and one tool loop. It is skipped unless all four variables are set.

| Variable | Meaning |
| --- | --- |
| `TOLLGATE_LIVE_PROVIDER` | `openai` or `anthropic`, the API format to speak |
| `TOLLGATE_LIVE_URL` | HTTPS URL of the provider |
| `TOLLGATE_LIVE_MODEL` | The provider's model ID |
| `TOLLGATE_LIVE_KEY_FILE` | File that holds only the API key |

It costs money or quota, so set a spending cap at the provider first. Put the key only in a file, outside the repository.

```sh
TOLLGATE_LIVE_PROVIDER=openai \
TOLLGATE_LIVE_URL=https://api.openai.com \
TOLLGATE_LIVE_MODEL='<model id>' \
TOLLGATE_LIVE_KEY_FILE=/path/to/key-file \
go test ./internal/server -run '^TestLive$' -v -count=1
```

## Layout

New to Go? [Reading the gateway code as a C# developer](../docs/guides/go-for-csharp-developers.md) explains the techniques and patterns used here.

| Package | Responsibility |
| --- | --- |
| `internal/server` | Request lifecycle, streaming, cancellation, shutdown |
| `internal/api` | Public request, response, and error formats |
| `internal/policy` | Snapshot validation, authentication, routing decisions, freshness |
| `internal/admission` | Limits, budgets, and revocation, with the scripts that run in Redis |
| `internal/distribution` | Getting snapshots from the control plane |
| `internal/provider` | Translation to and from each provider's format |
| `internal/sse` | Bounded event-stream reader |
| `internal/fakeprovider` | Scripted provider |
