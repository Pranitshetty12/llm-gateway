# Plan

One Go binary per role: `gateway` (API), `mock` (fake provider), `gwctl` (migrate, seed, verify).

- **Money lives in Postgres.** Each transition is one SQL function (`0002_ledger.sql`): one atomic
  statement, one round trip. The hard-budget check is a conditional `UPDATE` on the team's budget row.
- **SENT commits before network I/O.** `RESERVED` therefore proves nothing was sent.
- **Crash recovery.** Gateways heartbeat with the database clock. For a dead gateway, `RESERVED` is
  released and `SENT` becomes `UNKNOWN`. Nothing releases `UNKNOWN` except reconciliation evidence.
- **Redis** holds only rate limits and (M5) cache. Losing it fails closed; it never affects money.
- **Providers** sit behind one adapter interface. Output text is normalized, so joining streams
  from two models is structurally impossible after the first chunk.
- **Verification.** Property tests replay by seed, the gate test runs two real gateway processes,
  and `gwctl verify` checks every invariant from the database.

Session 1: M1-M4, tag v0.1. Session 2: M5-M8, tag v1.0.
