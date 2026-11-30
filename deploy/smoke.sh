#!/usr/bin/env bash
# Checks the running Compose stack end to end.
set -euo pipefail
eval "$(MSYS_NO_PATHCONV=1 docker compose exec -T gateway-a /gwctl demo-keys)"
code=$(curl -s -o /tmp/bsg-smoke.json -w '%{http_code}' localhost:8080/v1/chat/completions \
  -H "Authorization: Bearer $MEMBER_KEY" -d '{"model":"demo-chat","messages":[{"role":"user","content":"hi"}]}')
[ "$code" = 200 ] || { echo "expected 200, got $code"; cat /tmp/bsg-smoke.json; exit 1; }
MSYS_NO_PATHCONV=1 docker compose exec -T gateway-a /gwctl verify
