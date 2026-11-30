# Progress

Session 1 (M1-M4) is done and tagged v0.1. Session 2 is M5-M8.

| Milestone | State |
|---|---|
| M1 Repo, Compose, schema, auth, mock provider, CI | done |
| M2 Ledger and budget gate | done, gate passed |
| M3 Streaming, idempotency, cancellation, adapters | done |
| M4 Rate limits, routing, failover, breakers, demo, review | done |
| M5 Cache, tracing, metrics, reconciliation | not started |
| M6 Dashboard and failure controls | not started |
| M7 Load tests, mutation check, evaluation | not started |
| M8 Final review, docs, v1.0 | not started |

## Measured so far (GitHub Actions, 2 CPUs; raw data in `results/raw/m2-m4-ci-*`)

- Gate: 1,000 simultaneous requests, two gateways, budget for 100: exactly 100 succeeded in 20 of 20.
- Naive check-then-deduct baseline under the same worst-case barrier: overspent in 20 of 20.
- Random gateway kill under load: invariant held in 20 of 20.
- Latency, throughput, memory: Not measured yet.

## Works now

Chat completions with streaming, OpenAI and Anthropic adapters (tested only against the mock and
recorded-format fixtures), API keys, roles, model permissions, hard budgets, idempotency, rate limits,
routing, failover, breakers, drain, crash recovery. `gwctl verify` checks every invariant.

## Known gaps

- No way to resolve UNKNOWN money except SQL functions: reconciliation is M5. Until then repeated
  provider 5xx keeps money held and shrinks the usable budget.
- `cache_enabled` exists on teams but there is no cache yet (M5).
- Responses are not stored, so a finished Idempotency-Key returns 409 rather than a replay.
- Drain cannot be tested on Windows (no SIGTERM); CI covers it on Linux.
- Real provider billing: not tested. Mocks cannot prove it.
- Review items left as they are: denied admin actions are not audited; background ledger retries
  during a Postgres outage are bounded only by MAX_IN_FLIGHT.

## Notes for session 2

- Laptop has 8 GB RAM, shared with another project's `aie-*` containers: never stop them without
  asking. Run heavy load on GitHub Actions. Evaluation numbers must name the machine used.
- Tests: start Postgres and Redis, set `TEST_DATABASE_URL` and `TEST_REDIS_URL`, `go test ./...`.
  `GATE_REPEATS`, `CRASH_RUNS`, `LEDGER_STEPS`, `LEDGER_SEED`, `CRASH_SEED` control size and replay.
- Shell commands above roughly 8 KB fail on this machine. Write files in smaller pieces.
- Commit with the repo-local noreply email. Run gitleaks before every push.
- The repo was renamed from `budget-safe-llm-gateway` to `llm-gateway` at the owner's request. The
  local folder keeps the old name.
