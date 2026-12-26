# 0013: Redis 8, with only the commands that Valkey has too

- Status: Accepted. The developer chose Redis 8 on 2026-12-25
- Date: 2026-12-26

## Context

Admission needs a fast shared store with atomic scripts. Redis changed its license in 2024. Since version 8 it is offered under three licenses, and the AGPLv3 is one of them. Valkey is a fork under the BSD license, made from Redis 7.2.

## Decision

Run Redis 8 under the AGPLv3, unmodified, as a separate server. Use only commands and script functions that Valkey also has.

## Alternatives considered

- **Valkey.** A permissive license, and the same commands.
- **An older Redis under the BSD license.** Version 7.2 is the last one.

## Advantages

- Redis is what most readers and operators of this project know.
- Moving to Valkey later should need a new image name and a test run, not new code.

## Trade-offs

| Alternative | What it does better | Why we did not choose it |
| --- | --- | --- |
| Valkey | No copyleft questions | Less known. It stays the fallback |
| Redis 7.2 | A permissive license from Redis itself | An old version, with an end of support |

We accept the AGPLv3 for a server that we do not change. Someone who offers a modified Redis over a network must publish the changes. This is a reading of the license, not legal advice.

## Implementation

- The scripts use strings, hashes, sorted sets, one stream, and `TIME`. They need no module and no Redis 8 command. The comparison with the ledger reads `entries-added` from `XINFO STREAM`, which needs Redis 7 or later.
- The gateway uses go-redis, and the control plane uses StackExchange.Redis. Features that only some servers have are switched off in both.
- Tests and the whole-system run use `redis:8-alpine`. **Valkey was not tested.**

## Consequences

- Before a change to Valkey, run the admission tests against it. `TOLLGATE_TEST_REDIS` selects the server.
