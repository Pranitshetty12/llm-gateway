#!/usr/bin/env bash
# Local development without Compose. Needs Go, Node, and DATABASE_URL / REDIS_URL
# pointing at running servers. Dashboard: http://localhost:5190
set -euo pipefail
cd "$(dirname "$0")/.."
mkdir -p bin && go build -o bin/ ./cmd/...
MOCK_A_URL=http://127.0.0.1:9101/v1 MOCK_B_URL=http://127.0.0.1:9102/v1 bin/gwctl seed
trap 'kill $(jobs -p) 2>/dev/null' EXIT
LISTEN_ADDR=127.0.0.1:9101 bin/mock & LISTEN_ADDR=127.0.0.1:9102 bin/mock &
export ALLOW_PRIVATE_PROVIDER_HOSTS=127.0.0.1 DEMO_CONTROLS=1 DB_CONNS=8
GATEWAY_NAME=gateway-a LISTEN_ADDR=127.0.0.1:8081 bin/gateway &
GATEWAY_NAME=gateway-b LISTEN_ADDR=127.0.0.1:8082 bin/gateway &
cd web && GATEWAY_URL=http://127.0.0.1:8081 npm run dev
