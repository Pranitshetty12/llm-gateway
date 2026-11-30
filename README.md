# LLM Gateway

One API between a company's apps and many AI models. It handles routing, streaming, failover, rate
limits and team budgets, and its budgets stay correct when thousands of requests arrive at once or
servers crash mid-request.

![Team budgets: solid is spent, hatched is reserved, dotted is held because the outcome is uncertain](docs/img/overview.png)

| Request timeline | Dark theme |
|---|---|
| ![Timeline of one request](docs/img/timeline.png) | ![Dark theme](docs/img/dark.png) |

## Results

All numbers come from raw data in `results/raw`; [docs/RESULTS.md](docs/RESULTS.md) has every table,
the machine and the ranges. Providers are mocks.

| Question | Measured |
|---|---|
| 1,000 simultaneous requests, two gateways, budget for exactly 100 | exactly 100 succeeded, 20 of 20 runs |
| Naive check-then-deduct under the same worst case | overspent 20 of 20 runs, 6.02 times the limit |
| Gateway killed at random under load | limit held and all mock billing covered, 20 of 20 runs |
| Seven critical rules broken on purpose | 7 of 7 caught by tests written for them |
| Latency added over calling the mock directly, 50 requests/s | 4.3 ms p50, 85.5 ms p95, 171.6 ms p99 |
| Throughput, 64 clients, one team | 274 requests/s (naive 502, direct 2942) |
| 1,000 concurrent streams on one gateway | all completed, 157 MB peak memory |
| Time until a killed gateway's money is resolved | 18.4 s (declared dead after 15 s) |

Measured on a shared 2-CPU GitHub runner with everything on one machine. Tail latency is poor and
varies a lot; the cause is the single locked budget row per team. See
[docs/EVALUATION.md](docs/EVALUATION.md).

## Limits

- **Never run against a real provider.** Mocks cannot prove how a provider bills a cut connection.
- The guarantee depends on assumptions, such as providers honoring the output limit. They are listed
  in [docs/MONEY_MODEL.md](docs/MONEY_MODEL.md). If one breaks, the overrun is recorded in full,
  alerted on, and the team is blocked.
- Conservative reservations reject some requests that would have fitted: 12 to 149 of 200 in the test,
  depending on concurrency.
- A provider may bill more than one attempt of a retried request. Uncertain money stays held until
  someone records evidence.
- Responses are not stored, so a finished idempotent request cannot be replayed.
- The Compose file is for local use: no TLS, a fixed database password and demo controls.

## Run it

```
docker compose up --build -d --wait
docker compose exec gateway-a /gwctl demo-keys
```

Dashboard: http://localhost:8080, sign in with `PLATFORM_KEY`. Grafana: http://localhost:3000. No
provider key is needed. `bash deploy/demo.sh` runs the whole story with assertions. With little
memory, `docker compose up --build -d --wait lb mock-a mock-b` leaves out the monitoring services.

```
curl localhost:8080/v1/chat/completions -H "Authorization: Bearer $MEMBER_KEY" \
  -d '{"model":"demo-chat","messages":[{"role":"user","content":"hi"}]}'
```

## Test it

Start empty Postgres and Redis servers, then:

```
export TEST_DATABASE_URL=postgres://user:password@localhost:5432/db?sslmode=disable
export TEST_REDIS_URL=redis://localhost:6379/0
go test ./...
(cd web && npm ci && npm test)
```

`go run ./eval/tables` regenerates the result tables. `bash eval/run.sh` measures again.

## How it works

Before every provider attempt the gateway reserves the worst-case cost with one conditional update in
Postgres, and commits SENT before any network traffic. Reported usage settles the attempt exactly
once. Anything uncertain, such as a crash, a timeout or a 500, stays held.

[Architecture](docs/ARCHITECTURE.md) | [Money model](docs/MONEY_MODEL.md) |
[Threat model](docs/THREAT_MODEL.md) | [Decisions](docs/DECISIONS.md) |
[Evaluation](docs/EVALUATION.md) | [Demo script](docs/DEMO_SCRIPT.md) |
[Interview questions](docs/INTERVIEW.md) | [Final report](docs/FINAL_REPORT.md)

Built with Go, Postgres, Redis, React, TypeScript, Tailwind, OpenTelemetry, Prometheus, Grafana, k6
and Docker Compose.
