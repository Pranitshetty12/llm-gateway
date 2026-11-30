# Budget-Safe LLM Gateway

**Work in progress.** One API between a company's apps and many AI models. It handles routing,
streaming, failover, rate limits and team budgets, and is designed to stay correct when thousands
of requests arrive at once or servers crash mid-request.

## Run it

```
docker compose up --build -d --wait
bash deploy/demo.sh
```

No API key is needed: two mock providers are included. The demo sends traffic, fails a provider,
kills a gateway, exhausts a budget under load and checks that the ledger still balances.

## Works now

- OpenAI-compatible chat completions subset with streaming; unsupported parameters are rejected
- OpenAI and Anthropic adapters (tested against mocks and fixtures, not real providers)
- Hard team budgets in an append-only Postgres ledger, safe across gateways and crashes
- Idempotency keys, rate limits, routing, retries, failover, circuit breakers, graceful drain

## Planned

- Cache, tracing, metrics, reconciliation (M5)
- Admin dashboard (M6)
- Load tests, mutation check and evaluation (M7). Performance: not measured yet.

Details and known gaps: [docs/PROGRESS.md](docs/PROGRESS.md).
