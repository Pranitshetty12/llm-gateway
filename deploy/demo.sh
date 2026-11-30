#!/usr/bin/env bash
# Vertical demo on the running Compose stack. Every step asserts what it shows.
#   docker compose up --build -d --wait && bash deploy/demo.sh
set -euo pipefail
export MSYS_NO_PATHCONV=1
U=http://localhost:8080
TMP=$(mktemp -d)
say() { printf '\n== %s\n' "$*"; }
die() { echo "DEMO FAILED: $*"; exit 1; }
ctl() { curl -sf -X PUT "localhost:$1/control" -d "$2"; }
gw() { docker compose exec -T "$1" /gwctl "$2"; }
admin() { curl -sf -X "$1" "$U$2" -H "Authorization: Bearer $ORG_ADMIN_KEY" -d "$3"; }
body='{"model":"demo-chat","max_tokens":100,"messages":[{"role":"user","content":"hi"}]}'
ask() { # ask OUTFILE [curl args] -> prints "status provider attempts"
  curl -s -m 60 -o "$1" -w '%{http_code} %header{x-gateway-provider} %header{x-gateway-attempts}\n' "$U/v1/chat/completions" \
    -H "Authorization: Bearer $MEMBER_KEY" -d "${2:-$body}"; }
balance() { admin GET /admin/teams '' | grep -oE '"(limit|spent|reserved|unknown)_micro":[0-9]+' | tr '\n' ' '; echo; }
cleanup() { ctl 9101 '{"mode":"ok","chunks":8}' || true; ctl 9102 '{"mode":"ok","chunks":8}' || true; docker compose start gateway-b >/dev/null 2>&1 || true; }
trap cleanup EXIT

eval "$(gw gateway-a demo-keys)"
ctl 9101 '{"mode":"ok","chunks":8}'; ctl 9102 '{"mode":"ok","chunks":8}'
admin PUT "/admin/teams/$TEAM_ID/budget" '{"limit_micro":100000000}' >/dev/null
sleep 11 # let any breaker from an earlier run reach half-open

say "1. Normal traffic through two gateways"
for i in 1 2 3 4; do r=$(ask "$TMP/o"); echo "   $r"; case "$r" in "200 mock-"*) ;; *) die "$r" ;; esac; done

say "2. A streaming response"
ask "$TMP/s" '{"model":"demo-chat","stream":true,"messages":[{"role":"user","content":"hi"}]}' >/dev/null
tail -n 3 "$TMP/s"; grep -q '\[DONE\]' "$TMP/s" || die "stream did not finish"

say "3. mock-a starts returning 500: requests fail over to mock-b"
ctl 9101 '{"mode":"status","status":500}'
for i in 1 2 3 4; do r=$(ask "$TMP/o"); echo "   $r"; case "$r" in "200 mock-b"*) ;; *) die "$r" ;; esac; done
echo "   money: $(balance)"
echo "   each failed attempt may have been billed, so it stays in unknown"
ctl 9101 '{"mode":"ok","chunks":8}'

say "4. Kill gateway-b while requests are in flight"
ctl 9101 '{"mode":"ok","chunks":8,"latency_ms":1500}'; ctl 9102 '{"mode":"ok","chunks":8,"latency_ms":1500}'
for i in $(seq 20); do ask /dev/null >>"$TMP/kill" & done
sleep 0.7; docker compose kill -s KILL gateway-b >/dev/null 2>&1
wait $(jobs -p) || true
echo "   statuses: $(cut -d' ' -f1 "$TMP/kill" | sort | uniq -c | tr '\n' ' ')"
r=$(ask "$TMP/o"); echo "   next request: $r"; case "$r" in 200*) ;; *) die "the surviving gateway did not answer" ;; esac
echo "   waiting for recovery of the dead gateway's attempts"
for i in $(seq 40); do case "$(balance)" in *'"reserved_micro":0'*) break ;; esac; [ "$i" = 40 ] && die "attempts not recovered"; sleep 1; done
echo "   money: $(balance)"
gw gateway-a verify
docker compose start gateway-b >/dev/null 2>&1

say "5. Exhaust the budget under load"
ctl 9101 '{"mode":"ok","chunks":8,"out_tokens":-1}'; ctl 9102 '{"mode":"ok","chunks":8,"out_tokens":-1}'
used=$(balance | grep -oE '(spent|unknown)_micro":[0-9]+' | cut -d: -f2 | paste -sd+ | bc)
admin PUT "/admin/teams/$TEAM_ID/budget" "{\"limit_micro\":$((used + 20000))}" >/dev/null
sleep 6
: >"$TMP/load"; export -f ask; export U MEMBER_KEY body
seq 200 | xargs -P 25 -I{} bash -c 'ask /dev/null' >>"$TMP/load" || true
echo "   statuses: $(cut -d' ' -f1 "$TMP/load" | sort | uniq -c | tr '\n' ' ')"
grep -q '^402' "$TMP/load" || die "budget never ran out"
echo "   money: $(balance)"

say "6. The ledger still balances"
gw gateway-a verify
echo; echo "DEMO PASSED"
