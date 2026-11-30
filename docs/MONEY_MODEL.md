# Money model

All amounts are integer micro-dollars. Prices are micro-dollars per million tokens in an append-only,
versioned table, and an attempt settles at the exact version it reserved with.

## Claim

> Within the assumptions below, concurrent requests, retries and gateway crashes cannot push a
> team's recorded or reserved spend above its hard budget: `spent + reserved + unknown <= limit`.

## States

```mermaid
stateDiagram-v2
  [*] --> RESERVED: worst case fits
  RESERVED --> SENT: committed before network I/O
  RESERVED --> RELEASED: never sent
  SENT --> SETTLED: usage reported, or a definitive refusal (charge 0)
  SENT --> RELEASED: transport proved no connection existed
  SENT --> UNKNOWN: crash, timeout, cut, 5xx, missing usage, cancel
  UNKNOWN --> SETTLED: evidence of usage
  UNKNOWN --> RELEASED: evidence of no billing
  RELEASED --> SETTLED: late usage after a wrong reconciliation (overrun)
```

| State | Counts against the budget as |
|---|---|
| RESERVED, SENT | reserved |
| UNKNOWN | unknown, indefinitely |
| SETTLED | spent |
| RELEASED | nothing |

## Why it holds

1. **One check, one statement.** `ledger_reserve` raises `reserved` with `UPDATE ... WHERE spent +
   reserved + unknown + amount <= limit`. Postgres locks the row and re-evaluates the condition on
   the latest committed version, so two gateways cannot both pass on the same money.
2. **SENT before I/O.** A `RESERVED` row therefore proves that nothing was sent.
3. **Each transition at most once.** Every transition checks the current state under a row lock, and
   `UNIQUE (attempt_id, kind)` in the ledger makes a second settlement impossible.
4. **Uncertain means held.** Nothing releases UNKNOWN except recorded evidence. No timer does.
5. **Each retry or failover is a separate, separately funded attempt.** A provider may bill more
   than one attempt of the same request.
6. **Verifiable.** Balances equal the sum of ledger deltas. `gwctl verify` replays the ledger and
   flags any reservation accepted above the limit of that moment.

## Worst-case cost

`ceil((input_bound * dearest input rate + max_output * output rate) / 1e6)`, at the long-context
rates when the bound crosses the threshold. `input_bound` is the UTF-8 byte count plus 16 per
message plus 256. `max_output` is always sent upstream, and both protocols count reasoning tokens
inside it. Models whose price is marked unbounded are rejected.

## Assumptions

| Assumption | If it is wrong |
|---|---|
| A provider never counts more input tokens than UTF-8 bytes plus the overhead. Unicode normalization inside a tokenizer could break this for exotic text | The charge exceeds the reservation |
| A provider honors the output limit, including reasoning tokens | Same |
| The price table is current. Seeded prices were read on 2026-11-30 | Recorded spend is wrong |
| Reported usage is what is billed | Recorded spend is wrong |
| HTTP 400, 401, 403, 404, 413, 422 and 429 are never billed | Real spend exceeds recorded spend |
| Reconciliation evidence is true | Late usage is recorded as an overrun |
| Postgres is durable (`fsync` on) and not edited by hand | All bets are off |

**When a charge exceeds its reservation** it is recorded in full, an alert row and a metric are
written, and new reservations fail while the team is over its limit. This breaks the claim, visibly.

## What tests cannot prove

Every test uses a mock. Killing a gateway and comparing with the mock's own billing record says
nothing about what a real provider bills for a cut connection. Real billing is **not tested**.

## Reconciliation

- `POST /admin/attempts/{id}/reconcile` (platform admins only): charge reported usage, or release
  with written evidence. Release is refused while the attempt is younger than `RECONCILE_MIN_AGE`.
  The ledger entry and the audit entry commit together.
- `gwctl reconcile PROVIDER EXPORT`: applies a usage export keyed by the client request id. An
  attempt missing from the export is released only when the export covers its time with a margin.
  The bundled mock produces such an export. Real providers do not offer an export in this exact
  format; converting theirs is left to the operator.
