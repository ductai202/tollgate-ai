# API Contract

- Status: Approved on 2026-12-24
- Date: 2026-12-23

The [OpenAPI document](../../contracts/openapi/gateway.v1.yaml) is the source of truth for what the gateway accepts and returns today. Tests keep its field list and error codes identical to the code. This page explains the reasoning, and describes later phases too.

The surface is a **subset of OpenAI chat completions**. Compatibility is claimed only for behavior covered by conformance tests, which run the official OpenAI Python and TypeScript SDKs against the gateway.

## Public endpoints

| Method and path | Purpose |
| --- | --- |
| `POST /v1/chat/completions` | Chat completion, streaming or not |
| `GET /v1/models` | Aliases this key may use |
| `GET /livez`, `GET /readyz` | Probes, on a separate internal port |

Authentication is `Authorization: Bearer tgw_<key id>_<secret>`. The key ID finds the record. The secret holds 256 random bits, written as 64 hexadecimal characters.

## Request fields

**Rule: a field is honored, or the request is rejected. Nothing is dropped silently.** Unknown fields return `400 unknown_parameter`, naming the field.

| Field | v1 behavior |
| --- | --- |
| `model` | Required. Must be an alias the key may use |
| `messages` | Roles `system`, `developer`, `user`, `assistant`, `tool`. Content is a string or text parts |
| `stream`, `stream_options.include_usage` | Supported |
| `max_completion_tokens` | Supported. The alias default applies if absent, and the response headers show the value used. More than the context window of the model is refused with 400 |
| `max_tokens` | Accepted as the older name. Sending both is an error |
| `stop`, `tools` (functions), `tool_choice`, `parallel_tool_calls` | Supported, subject to capability |
| `temperature`, `top_p`, `seed`, `frequency_penalty`, `presence_penalty` | Subject to capability |
| `response_format`, `reasoning_effort`, function `strict` | Subject to capability |
| `n`, `store` | Only `n: 1` and `store: false` |
| Image, audio, and file content; `audio`, `modalities`, `prediction`, `logprobs`, `top_logprobs`, `logit_bias`, `service_tier`, `web_search_options`, `functions`, `function_call`, `metadata`, `user` | Rejected with `400 unsupported_parameter` |

**Subject to capability** means the field narrows routing to deployments that support it. If the alias has none, the request fails with `400 no_capable_deployment`, naming the field.

## Response headers

| Header | Meaning |
| --- | --- |
| `x-request-id` | Gateway request ID, always present |
| `x-tollgate-policy-version` | Snapshot version used |
| `x-tollgate-max-output-tokens` | Output limit sent upstream |
| `x-tollgate-warning` | Known degradation, for example `reasoning_not_preserved` |
| `retry-after` | Present when waiting can help. If all providers of a model are resting after failures, it is the time until the first one is tried again |
| `x-should-retry: false` | Present when an automatic retry cannot help |

A stream may fall back after its headers are sent, so the final deployment and attempt count are recorded in the log, trace, and ledger rather than in headers. Then `x-tollgate-warning` can also be missing, or belong to an earlier attempt.

`x-should-retry: false` is also sent if any attempt of the request has an unknown outcome, because the provider may have billed it.

## Errors

```json
{
  "error": {
    "message": "The monthly budget for this project is exhausted.",
    "type": "insufficient_quota",
    "code": "budget_exceeded",
    "param": null,
    "request_id": "req_01J..."
  }
}
```

| Status | Codes | Client should |
| --- | --- | --- |
| 400 | `invalid_request`, `unknown_parameter`, `unsupported_parameter`, `no_capable_deployment`, `context_length_exceeded` | Fix the request |
| 401 | `invalid_api_key` | Use a valid key. Missing, unknown, expired, and revoked keys look the same |
| 403 | `model_not_allowed`, `region_not_allowed` | Ask an administrator |
| 404 | `not_found` | Check the method and path |
| 408 | `request_timeout` | Send the body faster |
| 413 | `request_too_large` (default limit 2 MiB) | Send less |
| 429 | `rate_limited`, `concurrency_limited`, `token_rate_limited` | Wait for `retry-after`. If it is missing, the request can never pass this limit |
| 429 | `budget_exceeded`, with `x-should-retry: false` | Not retry automatically |
| 502 | `provider_error`, `provider_outcome_unknown` | Decide. The call may have been billed |
| In stream | `stream_interrupted`, or another 5xx code | Treat the output as incomplete |
| 503 | `policy_expired`, `admission_unavailable`, `no_healthy_deployment` | Retry later |
| 504 | `deadline_exceeded` | Decide. The call may have been billed |

OpenAI SDKs retry 408, 409, 429, and 5xx by themselves and honor `x-should-retry` (confirmed in the Python SDK source). The gateway sends `x-should-retry: false` with `budget_exceeded`, `provider_outcome_unknown`, and `deadline_exceeded`, so that an SDK does not silently repeat a call that may already have been billed. It also sends it with the three limit codes when the limit is 0, or when the request needs more tokens than one minute allows, and with `no_healthy_deployment` when waiting cannot help: the model is not set up on this gateway, or the provider account is out of funds.

Provider error text is not passed through verbatim, because it can reveal account details.

## Streaming

Success is a sequence of `chat.completion.chunk` objects, a chunk with `finish_reason`, an optional usage chunk, then `data: [DONE]`.

Failure after the headers are sent:

```text
data: {"error":{"message":"The provider disconnected before finishing.","type":"provider_error","code":"stream_interrupted","param":null,"request_id":"req_01J..."}}

```

The connection then closes **without** `[DONE]`. The error has no `event:` name. The OpenAI Python SDK raises an exception for a data object containing `error`, but it treats a stream that merely ends early as finished, so the explicit error matters. Clients without an SDK must treat a missing `[DONE]` as incomplete.

The gateway always requests usage from the provider for accounting, and forwards the usage chunk only if the client asked for it.

## Provider differences

| Topic | OpenAI | Anthropic | Gateway handling |
| --- | --- | --- | --- |
| Authentication | Bearer token | `x-api-key` and `anthropic-version` | In the adapter |
| Output limit | Optional | `max_tokens` required | Always sent |
| System messages | Anywhere | Top-level `system` field | Leading ones are mapped. Later ones need a capability, because moving them changes meaning |
| Tool results | `tool` role | `tool_result` blocks in a `user` message | Mapped, preserving IDs and order |
| Tool calls after another stop reason | May be cut off | Must not be run | Left out of a whole answer. In a stream, clients must check that `finish_reason` is `tool_calls` |
| Tool-call streaming | Argument fragments | `input_json_delta` fragments | Mapped. Fragments are not parsed as complete JSON |
| Streaming usage | Final chunk, only if requested. May be missing if interrupted | Cumulative counts in `message_delta` | Last cumulative value is used, never a sum |
| Mid-stream errors | Error object | `error` event after a 200 | Mapped to `stream_interrupted` |
| Overload | 429 `slow_down`, 503 `server_is_overloaded` | 429 or 529 | Mapped to one retryable class |
| Account spend limit | 429 with a code such as `credit_balance_exhausted`, or type `insufficient_quota` | 429 with `error_code: enforced_spend_limit_reached`, or a plain 400 that cannot be told apart from a bad request | 503 with `x-should-retry: false`. A plain 400 is handled as a bad request. Opening the circuit is Phase 6 |
| Sampling parameters | Model-dependent | `temperature` and `top_p` refused by every model from API version `2026-10-21` | Capability per deployment. Policy refuses to declare them for Anthropic |
| Forced tool choice | Supported | Rejected by several current models | Capability per deployment |
| Stop reasons | `finish_reason` | `stop_reason` | `end_turn` and `stop_sequence` to `stop`, `max_tokens` and `model_context_window_exceeded` to `length`, `tool_use` to `tool_calls`, `refusal` to `content_filter`. Anything else is an error |
| Late system messages | Anywhere | Only between a user turn and the answer | Refused elsewhere for Anthropic |
| Conversation ending with an assistant message | Sent as is | Would continue that text, or refuse | Refused for Anthropic |
| JSON schema output | Strict only if asked | Always enforced | For Anthropic, `strict: false` is refused. If `strict` is absent, the schema is enforced, and the provider may refuse a schema that uses unsupported keywords |
| JSON mode | `json_object` | No equivalent for `json_object` | Policy refuses to declare it for Anthropic |

### Reasoning across tool calls

Anthropic returns signed `thinking` blocks and asks for them back, unmodified, with the tool result. The OpenAI chat format has no field for them. Its documentation says that dropping *some* blocks causes an error, while dropping *all* of them loses that reasoning.

v1 is stateless, so the adapter drops all of them and sets `x-tollgate-warning: reasoning_not_preserved`. This can lower quality in multi-step tool use. [ADR-0005](../adr/0005-strict-compatibility.md) covers the alternatives.

Sources, read on 2026-12-23: [Claude API errors](https://platform.claude.com/docs/en/api/errors), [thinking with tool use](https://platform.claude.com/docs/en/build-with-claude/thinking/reference/tool-use), [thinking configuration](https://platform.claude.com/docs/en/build-with-claude/thinking/reference/configuration), [OpenAI API specification](https://github.com/openai/openai-openapi), [OpenAI Python SDK](https://github.com/openai/openai-python). Read on 2026-12-25: [OpenAI error codes](https://developers.openai.com/api/docs/guides/error-codes), [Claude API versioning](https://platform.claude.com/docs/en/api/versioning).

## Internal contract: policy snapshot

`GET /internal/v1/snapshot`, with a service token as `Authorization: Bearer`, returns `200` with an `ETag`, or `304`. It gives `401` for a wrong token and `503` without a database. No administrator can use it, and the token opens no other endpoint.

```json
{
  "schema_version": 1,
  "version": 1842,
  "issued_at": "2026-12-23T10:00:00Z",
  "keys": [
    {
      "id": "k_7f3a", "secret_sha256": "…", "tenant_id": "t_acme",
      "project_id": "p_support", "expires_at": null, "aliases": ["chat-default"]
    }
  ],
  "limits": [
    {
      "scope": "project", "id": "p_support", "rpm": 600, "burst": 100,
      "tpm": 200000, "concurrency": 50, "monthly_budget_micro_usd": 500000000
    }
  ],
  "tenants": [
    { "id": "t_acme", "allowed_regions": ["eu"], "allowed_retention": ["zero", "30d"] }
  ],
  "aliases": [
    {
      "name": "chat-default", "strategy": "priority",
      "default_max_output_tokens": 1024, "retry_uncertain": false,
      "deployments": [ { "id": "d_openai_eu", "priority": 1 } ]
    }
  ],
  "deployments": [
    {
      "id": "d_openai_eu", "provider": "openai", "region": "eu",
      "base_url": "https://<allowlisted host>", "upstream_model": "<model id>",
      "credential_ref": "openai-eu", "retention": "30d", "context_tokens": 128000,
      "capabilities": ["tools", "tool_choice_forced", "temperature"],
      "price": {
        "version": 7, "input_micro_usd_per_mtok": 1000000,
        "output_micro_usd_per_mtok": 4000000
      }
    }
  ]
}
```

Values are illustrative. The snapshot contains key hashes and policy, but never provider credentials. `credential_ref` names a secret mounted into the gateway.

## Admin API

Versioned under `/admin/v1`, described in [`admin.v1.json`](../../contracts/openapi/admin.v1.json). Today it covers tenants, members, projects, keys, limits, usage, routing, policy versions, and audit events.

Updates require `If-Match` to prevent lost changes. A repeated create gives 409, because names are unique. The [Phase 4 design](control-plane.md) has the rules.
