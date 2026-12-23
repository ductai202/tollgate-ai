#!/bin/sh
# Smoke test against a running Compose environment. Uses only curl and grep.
set -eu
url=${1:-http://127.0.0.1:8080}
ops=${2:-http://127.0.0.1:8081}
key="tgw_k_dev_$(printf 'de%.0s' $(seq 32))" # development key, valid only for the fake provider

fail() { echo "FAIL: $1"; exit 1; }
chat() { curl -sS --max-time 10 "$url/v1/chat/completions" -H "Authorization: Bearer $key" -d "$1"; }

curl -sS --retry 30 --retry-delay 1 --retry-all-errors -o /dev/null -f "$ops/readyz" || fail "gateway is not ready"

chat '{"model":"chat-default","messages":[{"role":"user","content":"hi"}]}' \
  | grep -q 'This is a fake response.' || fail "non-streaming"

stream=$(chat '{"model":"chat-default","stream":true,"messages":[{"role":"user","content":"hi"}]}')
echo "$stream" | grep -q '^data: \[DONE\]' || fail "streaming"

broken=$(chat '{"model":"chat-default","stream":true,"messages":[{"role":"user","content":"fake:{\"text\":\"abc\",\"chunk_runes\":1,\"disconnect_after\":2}"}]}')
echo "$broken" | grep -q 'stream_interrupted' || fail "an interrupted stream reports no error"
if echo "$broken" | grep -q 'DONE'; then fail "an interrupted stream looks complete"; fi

status=$(curl -sS -o /dev/null -w '%{http_code}' "$url/v1/models" -H "Authorization: Bearer wrong")
[ "$status" = 401 ] || fail "invalid key got $status"

echo "smoke test passed"
