# Final report

## Works

Every feature of the requirements: the chat completions subset with streaming, OpenAI and Anthropic
adapters, organizations, teams, keys and roles, three routing policies, retries, failover and
breakers, distributed rate limits, hard budgets, idempotency, opt-in cache, tracing, metrics,
reconciliation, the dashboard with failure controls, crash recovery and draining.

CI runs on every push: unit, integration, crash and property tests, the dashboard build, and a fresh
Compose start followed by the smoke test and the full demo.

## Failed or fell short

- **Tail latency is poor under load on one team.** The locked budget row is the bottleneck. Part of
  the difference between two measurement runs is unexplained.
- **False rejections are common near the limit** when many requests are in flight.
- Bugs found and fixed on the way are listed in EVALUATION.md. The worst two: text from a failed
  attempt could reach the client, and a busy gateway could be declared dead.

## Not tested

Real providers and real billing; real clock skew; network partitions and several machines; long runs;
many teams at once; Postgres failover; the dashboard in an automated browser test (it was checked by
hand with screenshots in light, dark and phone sizes). LiteLLM was not compared.

## Resume bullets

Measured numbers only; say "mock providers" if asked.

- Built an LLM gateway in Go and Postgres whose team budgets stay exact under concurrency: with 1,000
  simultaneous requests on two instances and money for 100, exactly 100 succeeded in 20 of 20 runs,
  while a check-then-deduct baseline overspent 6 times the limit in all 20.
- Designed a crash-safe money state machine on an append-only ledger. The limit held in 20 of 20
  random process kills under load and at every injected crash point.
- Verified the test suite with mutation checks (7 of 7 broken rules caught) and seeded state-machine
  tests; measured 1,000 concurrent streams on one instance at 157 MB peak memory.
- Profiled the system to a single hot row and compared it with a sharded design, choosing 99.5% budget
  use over 2.3 to 2.8 times the reservation throughput.
