# Threat Model

- Status: Approved on 2026-12-24
- Date: 2026-12-23

Method: STRIDE per trust boundary, cross-checked against the OWASP API Security Top 10 (2023) and the OWASP Top 10 for LLM Applications (2025). This is a design review. No control here has been implemented or tested yet.

## Assets

1. Provider credentials: direct financial loss if leaked.
2. Prompt and response content: may contain confidential data.
3. Tenant API keys.
4. Policy, budgets, and residency rules.
5. Usage ledger and audit trail.

## Trust boundaries

1. Client to gateway: untrusted input.
2. Gateway to provider: responses are untrusted too.
3. Administrator to control plane.
4. Gateway to control plane and Redis: internal, but authenticated.
5. Control plane to PostgreSQL.

## Threats and controls

| ID | Threat | Category | Control | Phase |
| --- | --- | --- | --- | --- |
| T-01 | Stolen or guessed API key | Spoofing | 256-bit secrets, expiry, rotation, scopes, revocation, limits per key | 2, 4, 5 |
| T-02 | Key database leak | Information disclosure | Only SHA-256 hashes are stored. A fast hash is suitable because secrets are random, not chosen by people | 4 |
| T-03 | Access to another tenant's objects by ID (API1) | Elevation of privilege | Tenant-scoped authorization, composite keys, row-level security | 4 |
| T-04 | Tenant administrator gains platform rights (API5) | Elevation of privilege | Separate role sets, deny by default, tests for every endpoint | 4 |
| T-05 | Gateway made to call an internal address (API7, SSRF) | Tampering | Tenants cannot supply URLs. Hosts must be on a gateway-local allowlist. Redirects are disabled. HTTPS only, except the fake provider in development | 2, 3 |
| T-06 | Forged or altered policy snapshot | Tampering | Authenticated TLS channel, validation, and the local host allowlist, which a snapshot cannot extend | 4 |
| T-07 | Runaway usage (API4, LLM10) | Denial of service | Size limits, enforced output limits, rate and concurrency limits, budgets, deadlines | 2, 5 |
| T-08 | Slow or oversized streams exhaust memory | Denial of service | Bounded buffers, write timeouts, header and body timeouts | 2 |
| T-09 | Secrets or prompts leak into telemetry (LLM02) | Information disclosure | Field allowlist for logs, redacted types for secrets, bounded labels for metrics, canary scan over logs, traces, and metrics in CI | 2, 7 |
| T-10 | Provider error text reveals account details | Information disclosure | Errors are mapped. The raw text goes only to restricted logs, after redaction | 3 |
| T-11 | Data sent to a disallowed region or retention class | Information disclosure | Hard routing filter. Property tests | 6 |
| T-12 | Administrator denies making a change | Repudiation | Audit event in the same transaction. The application role cannot update or delete it | 4 |
| T-13 | Direct write to Redis changes budgets or revocations | Tampering | Network policy, Redis ACLs per service, TLS, reconciliation against the ledger | 5, 9 |
| T-14 | Model output triggers harmful actions (LLM05, LLM06) | Elevation of privilege | The gateway never executes tools. Clients must validate tool calls, and the documentation says so | 3 |
| T-15 | Compromised dependency or image | Tampering | Pinned versions and actions, dependency and image scanning, minimal non-root images | 2, 9 |
| T-16 | Key probing through differing errors or timing | Information disclosure | One identical 401. Constant-time hash comparison | 2 |

## Accepted risks in v1

- **Prompt injection (LLM01) is not detected.** The gateway limits the damage through scopes, budgets, and not executing tools.
- **A revoked key's active streams are not cut off.** They end within the 10-minute request deadline.
- **A compromised gateway** can read the provider credentials mounted into it and the traffic it handles.
- **Administrators can see usage metadata**, including times, models, and token counts.
- **No PII detection.** If added in Phase 10, it will not be described as complete.

Residency control means choosing where a request is sent, based on the provider's documented regional endpoints. The gateway cannot verify what a provider does internally.
