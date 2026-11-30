#!/usr/bin/env bash
# Runs the whole evaluation and writes raw data to results/raw/eval.
# Needs Linux, Go, k6, and DATABASE_URL / REDIS_URL of empty servers.
set -euo pipefail
cd "$(dirname "$0")/.."
OUT=results/raw/eval; mkdir -p "$OUT" bin
REPS=${REPS:-5} WARMUP=${WARMUP:-5} DURATION=${DURATION:-20}
export WARMUP DURATION
go build -o bin/ ./cmd/... && go build -o bin/bench ./eval/bench
MOCK_A_URL=http://127.0.0.1:9101/v1 MOCK_B_URL=http://127.0.0.1:9102/v1 bin/gwctl seed
eval "$(bin/gwctl demo-keys)"
cat >"$OUT/env.json" <<J
{"time":"$(date -u +%FT%TZ)","commit":"$(git rev-parse HEAD)","cpu":"$(grep -m1 'model name' /proc/cpuinfo | cut -d: -f2 | xargs)","cpus":$(nproc),"mem_mb":$(free -m | awk '/Mem:/{print $2}'),"kernel":"$(uname -r)","go":"$(go version | cut -d' ' -f3)","k6":"$(k6 version | head -1 | cut -d' ' -f2)","postgres":"$(bin/bench -version)","reps":$REPS,"warmup_s":$WARMUP,"duration_s":$DURATION,"note":"mock, gateways, Postgres, Redis and k6 share this machine"}
J
pids=()
trap 'kill "${pids[@]}" 2>/dev/null || true' EXIT
start() { "$@" >>/tmp/eval.log 2>&1 & pids+=($!); }
LISTEN_ADDR=127.0.0.1:9101 start bin/mock
LISTEN_ADDR=127.0.0.1:9102 start bin/mock
export ALLOW_PRIVATE_PROVIDER_HOSTS=127.0.0.1
GATEWAY_NAME=full-a LISTEN_ADDR=127.0.0.1:8081 start bin/gateway; FULL_A=${pids[-1]}
GATEWAY_NAME=full-b LISTEN_ADDR=127.0.0.1:8082 start bin/gateway
UNSAFE_NAIVE_BUDGET_BASELINE=1 GATEWAY_NAME=naive-a LISTEN_ADDR=127.0.0.1:8083 start bin/gateway
UNSAFE_NAIVE_BUDGET_BASELINE=1 GATEWAY_NAME=naive-b LISTEN_ADDR=127.0.0.1:8084 start bin/gateway
for p in 8081 8082 8083 8084; do for i in $(seq 50); do curl -sf localhost:$p/readyz >/dev/null && break; sleep .2; done; curl -sf localhost:$p/readyz >/dev/null || { echo "gateway $p is not ready"; exit 1; }; done
A="http://127.0.0.1:8081"
adm() { curl -sf -X "$1" "$A$2" -H "Authorization: Bearer $ORG_ADMIN_KEY" -d "$3" >/dev/null; }
adm PUT "/admin/teams/$TEAM_ID/budget" '{"limit_micro":900000000000000}'
adm PATCH "/admin/teams/$TEAM_ID" '{"rpm_limit":100000000,"tpm_limit":1000000000000}'
curl -sf -X PUT localhost:9101/control -d '{"mode":"ok","chunks":8,"latency_ms":20}'
url() { case $1 in direct) echo http://127.0.0.1:9101 ;; naive) echo http://127.0.0.1:8083,http://127.0.0.1:8084 ;; full) echo http://127.0.0.1:8081,http://127.0.0.1:8082 ;; esac; }

: >"$OUT/load.jsonl"
for rep in $(seq "$REPS"); do
  for cfg in $(for t in direct naive full; do echo "$t:rate:50"; echo "$t:rate:200"; echo "$t:vus:64"; done | shuf); do
    IFS=: read -r t kind n <<<"$cfg"
    if [ "$kind" = rate ]; then export RATE=$n; unset VUS || true; else export VUS=$n; unset RATE || true; fi
    s=$(URLS=$(url "$t") KEY=$MEMBER_KEY k6 run --quiet --no-usage-report eval/load.js 2>>/tmp/eval.log | tail -1)
    jq -e .p50_ms >/dev/null <<<"$s" || { echo "k6 failed for $cfg"; exit 1; }
    echo "{\"rep\":$rep,\"target\":\"$t\",\"kind\":\"$kind\",\"n\":$n,\"result\":$s}" | tee -a "$OUT/load.jsonl"
  done
done

: >"$OUT/bench.jsonl"
for mode in streams recovery rejections designs; do
  bin/bench -mode "$mode" -reps "$REPS" -gateway "$A" -gateway-pid "$FULL_A" -key "$MEMBER_KEY" -admin "$ORG_ADMIN_KEY" -team "$TEAM_ID" -org "$ORG_ID" -mock http://127.0.0.1:9101 >>"$OUT/bench.jsonl"
done
bin/gwctl verify | tee "$OUT/verify.txt"
go run ./eval/tables
