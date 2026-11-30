# Architecture

```mermaid
flowchart LR
  C[Apps] --> LB[nginx]
  D[Dashboard] --> LB
  LB --> GA[gateway-a]
  LB --> GB[gateway-b]
  GA & GB --> PG[(Postgres: money, identity, audit)]
  GA & GB --> R[(Redis: rate limits, opt-in cache)]
  GA & GB --> P1[Provider 1]
  GA & GB --> P2[Provider 2]
  GA & GB -. metrics, traces .-> O[Prometheus, Tempo, Grafana]
```

Gateways are stateless apart from circuit breakers and latency averages. Any of them can serve any
request. Postgres is the only source of truth for money.

## One request

```mermaid
sequenceDiagram
  participant A as App
  participant G as Gateway
  participant DB as Postgres
  participant P as Provider
  A->>G: POST /v1/chat/completions
  G->>DB: resolve key, team, permitted models
  G->>G: validate, compute worst-case cost per route
  G->>G: rate limit (Redis)
  G->>DB: insert request (Idempotency-Key)
  loop at most MAX_ATTEMPTS, only before output reaches the client
    G->>DB: ledger_reserve (fails if it does not fit)
    G->>DB: ledger_send (SENT commits before network I/O)
    G->>P: send
    P-->>G: output and usage
    G->>DB: settle, release or mark unknown
  end
  G-->>A: response, or stream ending in [DONE] or an error event
```

## Packages

| Package | Job |
|---|---|
| `internal/ledger` | Price arithmetic, the only code that moves money, crash recovery, `Verify` |
| `internal/store/migrations` | Schema; `0002_ledger.sql` holds every money transition |
| `internal/httpapi` | Request path (`chat.go`, `stream.go`), admin API, dashboard reads |
| `internal/provider` | OpenAI and Anthropic adapters, outcome classification, SSRF guard |
| `internal/router` | Route catalog, policies, circuit breakers |
| `internal/limits`, `internal/cache` | Redis token buckets and exact-match cache |
| `internal/reconcile` | Resolves UNKNOWN attempts from evidence |
| `internal/naive` | Deliberately unsafe baseline, only for measurement |
| `internal/failpoint` | Crash injection, compiled in only with `-tags failpoint` |
| `web` | Dashboard |

## API subset

`POST /v1/chat/completions` accepts `model`, `messages` (string content; roles system, developer,
user, assistant), `max_tokens` or `max_completion_tokens`, `temperature`, `top_p`, `stop`, `seed`,
`n=1`, `stream` and `stream_options.include_usage`. Anything else is `400 unsupported_parameter`. A
route that cannot honor a parameter is skipped; if none can, the client gets the reason.

| Status and code | Meaning |
|---|---|
| 400 `unsupported_parameter`, `invalid_parameter`, `unbounded_cost` | Nothing was sent |
| 401, 403 | Bad key, wrong role, model not permitted |
| 402 `budget_exceeded` | The worst-case cost does not fit |
| 409 `idempotency_conflict` | Same key, different body |
| 409 `idempotency_in_progress` | The same request is still running |
| 409 `idempotency_finished` | It already ran. Responses are not stored, so it is not replayed |
| 429 `rate_limited`, `request_exceeds_token_limit` | With `Retry-After` where waiting helps |
| 502 `upstream_error`, 504 `timeout` | Every permitted attempt failed |
| 503 `database_unavailable`, `rate_limiter_unavailable`, `all_providers_unavailable`, `draining`, `overloaded` | Nothing new was sent |

**Streams.** After output starts, a failure ends the stream with `event: error` and a JSON error
(`upstream_stream_interrupted`, `gateway_shutdown` or `timeout`) and **no** `[DONE]`. A client must
treat a stream without `[DONE]` as incomplete.

**Idempotency.** A key belongs to a team. A request that certainly reached no provider may be
resumed with the same key, as the same logical request. Anything else is never run again.

## Failure behavior

| Failure | Behavior |
|---|---|
| Gateway dies | After 15 s without a heartbeat (database clock), its `RESERVED` attempts are released and its `SENT` attempts become `UNKNOWN` |
| Gateway pauses, then wakes | Its `ledger_send` fails for released attempts, and `ledger_reserve` refuses requests it no longer owns |
| Postgres down | New paid requests get 503. Answers in flight reach their clients, money stays held, settlement retries |
| Redis down | Rate-limited teams get 503. The cache is bypassed |
| Client disconnects | Upstream is cancelled. Without reported usage the money is held |
| Shutdown | New work refused, streams may finish until `DRAIN_TIMEOUT`, then end with an error event |
