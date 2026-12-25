# Cross-service tests

`mutation/` breaks the gateway on purpose and checks that a test notices. `contract/` covers Go/.NET compatibility, `load/` holds k6 scripts, and `e2e/` covers full-system and smoke tests. Unit and integration tests live next to the code they cover.
