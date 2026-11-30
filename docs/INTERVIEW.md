# Twenty hard questions

**1. Why can't two gateways both spend the last dollar?**
`ledger_reserve` in `0002_ledger.sql` checks and raises `reserved` in one `UPDATE`. The second one
waits for the row lock, then Postgres re-evaluates its condition on the committed row and it fails.
`TestGate` forces 1,000 overlapping requests.

**2. Isn't READ COMMITTED too weak?**
Not for a single conditional `UPDATE` on one row: it locks the latest version and re-checks. It would
be too weak for `SELECT` then `UPDATE`, which is exactly the naive baseline (`internal/naive`).

**3. What if the gateway dies right after the provider answered?**
The attempt is `SENT`. After 15 s without a heartbeat, `Ledger.Recover` makes it `UNKNOWN` and the
money stays held. `TestCrashAtEveryTransition`, point `after_response`.

**4. Why release `RESERVED` on a timeout but not `SENT`?**
`ledger_send` must commit before any I/O and only works from `RESERVED`. Once released, the slow
gateway can never send. `TestStaleGatewayCannotSendAfterTakeover`.

**5. And a gateway that pauses between `ledger_send` and the actual send?**
Its attempt may become `UNKNOWN` while it wakes up and sends. The money is held, and a late settle
from `UNKNOWN` works. Releasing by reconciliation is refused below `RECONCILE_MIN_AGE`. A pause
longer than that, plus a wrong release, ends as a recorded overrun with an alert.

**6. How do you know nothing was sent?**
`httptrace.GotConn` in `provider.go`: if no connection was ever obtained, no byte left. A connection
that was obtained and then failed is uncertain.

**7. Doesn't Go's HTTP client retry by itself?**
Sometimes, on reused connections. `req.GetBody = nil`, no idempotency header upstream and no HTTP/2
keep it from replaying. `TestNotSentOnlyWhenNoConnection` counts hits.

**8. Why not refund a 500?**
Because a 500 does not prove that nothing was billed. It costs usable budget; that is the honest price
of a hard limit (`refusals` in `provider.go`).

**9. Where can the guarantee break?**
`docs/MONEY_MODEL.md`, assumptions. A provider that bills above its bound, or more input tokens than
bytes. Then `ledger_settle` records everything, alerts, and blocks. `TestOverrunIsRecordedAndBlocks`.

**10. How is double settlement prevented?**
State check under `FOR UPDATE`, plus `UNIQUE (attempt_id, kind)`. Settling again with the same amount
is a no-op; a different amount is refused. `TestLedgerStateMachine`.

**11. What if the commit's answer is lost?**
After an ambiguous reserve the gateway releases now and again after the server's statement timeout
(`twice` in `chat.go`). If it dies, recovery does it.

**12. What does an idempotency key guarantee?**
At most one logical request per team and key, enforced by a unique constraint. Retries resume only if
no attempt can have reached a provider (`begin` in `stream.go`). Finished requests are not replayed,
because responses are not stored.

**13. Why can't you fail over mid-stream?**
The client already has text from another model. `run` in `chat.go` stops once `c.stream` is true, and
the stream ends with an error event. The mutation check removes that condition and a test fails.

**14. How is memory bounded with slow clients?**
`relay` reads the next chunk only after the last write was flushed, with a write deadline. TCP then
slows the provider. `TestBackpressure`.

**15. What was your worst bug?**
A busy pool starved heartbeats, so a live gateway lost its requests. Money stayed correct because
takeover is fenced, but users got 409s. Fixed with a separate control pool in `cmd/gateway/main.go`.

**16. Why one row per team and not shards?**
Measured in `docs/RESULTS.md`. Shards reject while money is left. One team's reservations are
serialized; different teams do not contend.

**17. What is the bottleneck?**
The team's budget row. `pg_stat_statements` shows almost all reserve and settle time waiting for its
lock, which is held through the commit (`docs/EVALUATION.md`, Bottleneck). Updating it last in the
function would shorten that; it was not done because it changes the money path.

**18. What happens when Redis or Postgres fails?**
Redis: limits fail closed, the cache is bypassed. Postgres: no new paid request, in-flight answers are
delivered, settlement retries while money stays held. `TestRedisDownFailsClosed`, `TestPostgresOutage`.

**19. How do tenants stay apart?**
Identity comes from the key. Composite foreign keys tie attempts to their request's team. Foreign
objects return 404. The cache key contains the team. `TestAuthAndTenancy`, `TestCache`.

**20. How do you know your tests test anything?**
`eval/mutate.py` breaks seven rules one at a time and counts a catch only when a test written for that
rule fails. `gwctl verify` replays the ledger after every test.
