# Progress

All milestones are done.

| Milestone | State |
|---|---|
| M1 Repo, Compose, schema, auth, mock provider, CI | done |
| M2 Ledger and budget gate | done, gate passed |
| M3 Streaming, idempotency, cancellation, adapters | done |
| M4 Rate limits, routing, failover, breakers, demo, review | done, v0.1 |
| M5 Cache, tracing, metrics, reconciliation | done |
| M6 Dashboard and failure controls | done |
| M7 Load tests, mutation check, evaluation | done |
| M8 Final review, docs, demo | done, v1.0 |

Known gaps and what was not tested: [FINAL_REPORT.md](FINAL_REPORT.md).

The repo was renamed from `budget-safe-llm-gateway` to `llm-gateway` at the owner's request. The local
folder keeps the old name. Session 2 ran in the same session as session 1, at the owner's request.

Notes for later work: the laptop has 8 GB RAM and is shared with another project's `aie-*` containers;
never stop them without asking. Heavy load runs on GitHub Actions: push a branch named `eval-...`.
