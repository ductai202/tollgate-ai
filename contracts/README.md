# Contracts

| File | Purpose |
| --- | --- |
| [`openapi/gateway.v1.yaml`](openapi/gateway.v1.yaml) | Public API. Tests keep its fields and error codes in step with the gateway |
| [`openapi/admin.v1.json`](openapi/admin.v1.json) | Admin API, generated from the control plane. A test fails if they differ |
| [`api-key/example.json`](api-key/example.json) | One key and its hash. Go and .NET both test it |
| [`snapshot/examples/compiled.json`](snapshot/examples/compiled.json) | A snapshot that the control plane compiled. Go must accept it |
| [`snapshot/invalid-routing.json`](snapshot/invalid-routing.json) | Routing that Go and .NET must both refuse |
| [`snapshot/capabilities.json`](snapshot/capabilities.json) | What each provider's API can do. Both sides test it |
| [`usage/usage-event.schema.json`](usage/usage-event.schema.json) | One charged attempt, from the gateway to the ledger. Go and .NET both test the [example](usage/examples/settled.json) |
| [`snapshot/snapshot.schema.json`](snapshot/snapshot.schema.json) | Policy snapshot, the contract between the control plane and the gateway |
| [`snapshot/examples/development.json`](snapshot/examples/development.json) | Development policy. Its key is public and works only with the fake provider |
