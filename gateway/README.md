# Gateway (data plane)

Go service on the LLM request path. Phase 2 supports one route per alias, to the scripted fake provider.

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

All options are listed in [`internal/fakeprovider/provider.go`](internal/fakeprovider/provider.go).

## Configuration

| Variable | Default | Meaning |
| --- | --- | --- |
| `TOLLGATE_SNAPSHOT_FILE` | Required | Policy snapshot. An invalid one stops startup |
| `TOLLGATE_PROVIDER_HOSTS` | None | Hosts the gateway may call, separated by commas |
| `TOLLGATE_ALLOW_INSECURE_FAKE` | `false` | Allows HTTP to the fake provider |
| `TOLLGATE_LISTEN` | `:8080` | Public API |
| `TOLLGATE_OPS_LISTEN` | `:8081` | `/livez` and `/readyz`. Keep it internal |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | None | Turns on trace export over OTLP/HTTP |

## Test

```sh
go test ./...
python ../tests/mutation/run.py
```

The race detector needs a C compiler. Without one, use the Go image from the repository root:

```sh
docker run --rm -v "$PWD:/src:ro" -w /src/gateway golang:1.27.5 go test -race ./...
```

## Layout

New to Go? [Reading the gateway code as a C# developer](../docs/guides/go-for-csharp-developers.md) explains the techniques and patterns used here.

| Package | Responsibility |
| --- | --- |
| `internal/server` | Request lifecycle, streaming, cancellation, shutdown |
| `internal/api` | Public request, response, and error formats |
| `internal/policy` | Snapshot validation, authentication, alias resolution |
| `internal/sse` | Bounded event-stream reader |
| `internal/fakeprovider` | Scripted provider |
