#!/usr/bin/env bash
# Checks the running Compose stack end to end.
set -euo pipefail
eval "$(MSYS_NO_PATHCONV=1 docker compose exec -T gateway-a /gwctl demo-keys)"
code=$(curl -s -o /tmp/bsg-smoke.json -w '%{http_code}' localhost:8080/v1/chat/completions \
  -H "Authorization: Bearer $MEMBER_KEY" -d '{"model":"demo-chat","messages":[{"role":"user","content":"hi"}]}')
[ "$code" = 200 ] || { echo "expected 200, got $code"; cat /tmp/bsg-smoke.json; exit 1; }
MSYS_NO_PATHCONV=1 docker compose exec -T gateway-a /gwctl verify
curl -s localhost:8080/ | grep -q '<title>LLM Gateway</title>' || { echo "dashboard is not served"; exit 1; }
curl -sI localhost:8080/ | grep -qi "content-security-policy: default-src 'none'" || { echo "no CSP"; exit 1; }
# Metrics and traces arrive (retry: scrapes and batches are periodic).
for i in $(seq 30); do
  up=$(curl -s 'localhost:9091/api/v1/query?query=sum(up)' | grep -c '"2"' || true)
  tr=$(MSYS_NO_PATHCONV=1 docker compose exec -T lb wget -qO- 'http://tempo:3200/api/search?limit=1' 2>/dev/null | grep -c traceID || true)
  [ "$up" = 1 ] && [ "$tr" -ge 1 ] && { echo "metrics and traces OK"; exit 0; }
  sleep 2
done
echo "observability not ready: up=$up traces=$tr"; exit 1
