# Decisions

**Conditional UPDATE on one budget row.** Compared with 16 shards in `docs/RESULTS.md`. A single row
is exact: it first rejected with 99.5% of the budget used (median), shards with 95.5%. The price is
throughput: at 8 to 64 workers the shards made 2.3 to 2.8 times as many reservations per second, and
the row is the measured bottleneck of the whole gateway. I chose exactness because a hard budget is
the product, one team rarely needs hundreds of requests per second, and different teams use different
rows. A team that does need it would justify shards. Serializable transactions were not measured.

**SQL functions instead of multi-statement transactions.** One round trip holds the hot row lock for
the shortest time, and the rules live next to the constraints that back them.

**5xx is UNKNOWN.** Most 500s are probably not billed. "Probably" is not evidence, so the money is
held. Cost: a failing provider consumes usable budget until reconciliation.

**RESERVED may be released by recovery, SENT may not.** This is not a timer refund: `ledger_send`
can no longer succeed after the release, so nothing was or will be sent.

**Database clock for liveness, Redis clock for limits.** Gateway clock skew then changes nothing.

**Circuit breakers are per gateway.** Sharing them would add a dependency to the hot path. Two
gateways may disagree for a few seconds. Outcomes carry a ticket, so late results from before the
breaker changed are ignored.

**Responses are not stored for idempotent replay.** It keeps prompts and answers out of the
database. A client that loses a response must use a new key and pay again.

**No HTTP/2 and no `GetBody` upstream.** Go's transport can silently resend requests in some cases.
Removing both means one ledger attempt is at most one send.

**Output starts at the first real text.** Role-only chunks are not output, so failover stays possible
until a word exists.

**Byte count as the input bound.** Simple, tokenizer-independent and conservative. Cost: false budget
rejections near the limit, measured in `docs/RESULTS.md`.

**No load balancer in the measurements**, and no LiteLLM comparison: a fair, fully documented
configuration was cut first, as the requirements allow.
