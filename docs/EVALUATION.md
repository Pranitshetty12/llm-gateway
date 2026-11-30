# Evaluation

Numbers live in [RESULTS.md](RESULTS.md), which `go run ./eval/tables` regenerates from
`results/raw`. Nothing there is typed by hand.

## How it was measured

- **Where:** GitHub Actions `ubuntu-latest` runners. These are shared virtual machines. The mock, two
  gateways per variant, Postgres, Redis and k6 all ran on the same machine and competed for the same
  CPUs, so absolute numbers are pessimistic and noisy. Treat them as comparisons. Exact hardware and
  versions are in `results/raw/eval/env.json`.
- **Variants:** `direct` calls the mock; `naive` is this gateway with an unsafe check-then-deduct
  budget; `full` is this gateway. The same binary runs both gateways.
- **Load:** fixed arrival rates (50 and 200 per second) for latency, and 64 clients without pauses
  for throughput. The mock answers after 20 ms. Configurations run in random order in every
  repetition, with a discarded warmup. Tables show the median and the range.
- **Not in the path:** nginx, TLS, tracing export, the cache.
- **Budget designs:** a locked row against 16 shards, isolated in SQL with the same insert. The
  second table asks how much budget a design can use before it first rejects a request.
- **False rejections:** 200 requests whose actual cost fits exactly. Because reservations are
  released when a request settles, the count depends on how much is in flight.

Reproduce on Linux: `bash eval/run.sh` with empty Postgres and Redis. On GitHub: run the `eval`
workflow, or push a branch whose name starts with `eval`.

## Correctness evidence

| Evidence | Where |
|---|---|
| Barrier gate, naive baseline, random kills | `tests/m2_gate_test.go` |
| Crash before and after every transition | `tests/m2_crashpoints_test.go` |
| Seeded state machine against a model; races sampled throughout | `tests/ledger_property_test.go`. Replay with `LEDGER_SEED`. The state machine replays exactly; races do not, because scheduling is not controlled |
| Provider, Redis, Postgres and shutdown faults | `tests/m3_test.go`, `tests/m4_test.go` |
| Rules broken on purpose | `eval/mutate.py`. A catch counts only if a test written for that rule failed |

## Problems found on the way

- The breaker never opened for a provider that always died mid-stream.
- A failed attempt's text could be joined to the next attempt's answer.
- A live gateway could be declared dead: its heartbeat waited behind request traffic for a database
  connection. The budget held, but requests failed. CI caught it once; `TestHeartbeatSurvivesABusyPool`
  now reproduces it every time.
- Reconciliation moved money outside the transaction that wrote its audit entry.
- The first crash test killed gateways before they had work, so it proved little.

## Bottleneck

`results/raw/eval/diag.txt` is one separate 15 s run with `pg_stat_statements` (`eval/diag.sh`). With
64 clients on one team, about 530 s of 544 s of reserve and settle time was spent in the two
`UPDATE budgets` statements, and sessions were waiting on that row's lock. The lock is held until the
commit reaches disk. This caps one team at a few hundred requests per second on that machine; the
1,000-stream start shows the same queue as a slow first chunk. Teams use different rows, but a run
with many teams was not measured.

**Unexplained:** in that run 200 requests per second gave p95 29 ms and p99 39 ms, far better than the
main evaluation on another runner (see RESULTS.md, with its wide ranges). The main evaluation kept
four gateways running, had larger tables and ran longer. Which of these matters was not isolated, so
the worse numbers are the ones reported.

**Not done:** updating the budget row last inside the function would shorten the lock, and fewer round
trips would help. Both change the money path and would need the evidence gathered again.

## Not tested

Real providers and real billing. Real clock skew (no decision uses a gateway's clock, but no test
shifts one). Multi-machine networks and partitions. Runs longer than minutes. Postgres failover.
LiteLLM comparison (cut first, as allowed).
