#!/usr/bin/env bash
# One short saturated run with Postgres statement statistics and CPU per process.
set -euo pipefail
cd "$(dirname "$0")/.."; mkdir -p bin; go build -o bin/ ./cmd/...
Q() { docker exec -i pg psql -U gateway -At -F' | ' -c "$1"; }
MOCK_A_URL=http://127.0.0.1:9101/v1 MOCK_B_URL=http://127.0.0.1:9102/v1 bin/gwctl seed
eval "$(bin/gwctl demo-keys)"
Q 'create extension if not exists pg_stat_statements' >/dev/null
pids=(); trap 'kill "${pids[@]}" 2>/dev/null || true' EXIT
start() { "$@" >>/tmp/eval.log 2>&1 & pids+=($!); }
LISTEN_ADDR=127.0.0.1:9101 start bin/mock; LISTEN_ADDR=127.0.0.1:9102 start bin/mock
export ALLOW_PRIVATE_PROVIDER_HOSTS=127.0.0.1
GATEWAY_NAME=a LISTEN_ADDR=127.0.0.1:8081 start bin/gateway; GATEWAY_NAME=b LISTEN_ADDR=127.0.0.1:8082 start bin/gateway
sleep 3
A=http://127.0.0.1:8081
curl -sf -X PUT $A/admin/teams/$TEAM_ID/budget -H "Authorization: Bearer $ORG_ADMIN_KEY" -d '{"limit_micro":900000000000000}' >/dev/null
curl -sf -X PATCH $A/admin/teams/$TEAM_ID -H "Authorization: Bearer $ORG_ADMIN_KEY" -d '{"rpm_limit":100000000,"tpm_limit":1000000000000}' >/dev/null
curl -sf -X PUT localhost:9101/control -d '{"mode":"ok","chunks":8,"latency_ms":20}'
Q 'select pg_stat_statements_reset()' >/dev/null
for load in "VUS=64" "RATE=200"; do
  echo "=== $load"
  top -b -d 10 -n 2 | tail -n 25 >/tmp/top.txt &
  (sleep 12; Q "select wait_event_type, wait_event, state, count(*) from pg_stat_activity where backend_type='client backend' group by 1,2,3 order by 4 desc"; echo; Q "select query::varchar(60), wait_event from pg_stat_activity where wait_event_type='Lock' limit 5") &
  env $load WARMUP=5 DURATION=15 URLS=http://127.0.0.1:8081,http://127.0.0.1:8082 KEY=$MEMBER_KEY k6 run --quiet --no-usage-report eval/load.js 2>/dev/null | tail -1; echo; wait %- 2>/dev/null || true
  cat /tmp/top.txt | awk 'NR<26{print $9, $12}' | head -16
  Q "select calls, round(total_exec_time::numeric) ms, round(mean_exec_time::numeric,2) mean, round(max_exec_time::numeric) max, left(regexp_replace(query,'\s+',' ','g'),90) from pg_stat_statements order by total_exec_time desc limit 12"
  Q "select relname, n_live_tup, n_dead_tup, n_tup_upd, n_tup_hot_upd, pg_relation_size(relid) from pg_stat_user_tables where relname in ('budgets','gateways','attempts','requests','ledger_entries','teams','providers')"
  Q "select checkpoints_timed, checkpoints_req from pg_stat_bgwriter" 2>/dev/null || Q "select num_timed, num_requested, write_time, sync_time from pg_stat_checkpointer"
done
