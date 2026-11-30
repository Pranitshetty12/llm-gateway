# Budget-Safe LLM Gateway

**Work in progress.** One API between a company's apps and many AI models. It handles routing,
streaming, failover, rate limits and team budgets, and is designed to stay correct when thousands
of requests arrive at once or servers crash mid-request.

## Run it

```
docker compose up --build -d --wait
bash deploy/smoke.sh
```

No API key is needed: two mock providers are included.

## Works now / Planned

See [docs/PROGRESS.md](docs/PROGRESS.md).
