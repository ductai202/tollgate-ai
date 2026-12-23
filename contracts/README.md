# Contracts

| File | Purpose |
| --- | --- |
| [`openapi/gateway.v1.yaml`](openapi/gateway.v1.yaml) | Public API. Tests keep its fields and error codes in step with the gateway |
| [`snapshot/snapshot.schema.json`](snapshot/snapshot.schema.json) | Policy snapshot, the contract between the control plane and the gateway |
| [`snapshot/examples/development.json`](snapshot/examples/development.json) | Development policy. Its key is public and works only with the fake provider |
