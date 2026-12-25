# Contracts

| File | Purpose |
| --- | --- |
| [`openapi/gateway.v1.yaml`](openapi/gateway.v1.yaml) | Public API. Tests keep its fields and error codes in step with the gateway |
| [`openapi/admin.v1.json`](openapi/admin.v1.json) | Admin API, generated from the control plane. A test fails if they differ |
| [`api-key/example.json`](api-key/example.json) | One key and its hash. Go and .NET both test it |
| [`snapshot/snapshot.schema.json`](snapshot/snapshot.schema.json) | Policy snapshot, the contract between the control plane and the gateway |
| [`snapshot/examples/development.json`](snapshot/examples/development.json) | Development policy. Its key is public and works only with the fake provider |
