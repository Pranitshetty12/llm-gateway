# Threat model

**Assets:** provider keys, team money, prompts and responses, tenant separation, the ledger.
**Trusted:** the operator, Postgres, the gateway host, TLS termination in front of the load balancer.
**Untrusted:** app clients, org admins towards other orgs, provider responses.

| Threat | Defense | Test |
|---|---|---|
| Claiming another tenant | Identity comes only from the key; unknown body fields are rejected | `TestAuthAndTenancy` |
| Org admin reaching another org | Every admin query is scoped; foreign objects look missing (404) | `TestAuthAndTenancy`, `TestMetricsAndOpsScoping` |
| Team freeing its own held money | Reconciliation is platform-admin only, with evidence and audit | `TestReconcileAPI` |
| Database leak exposes keys | Only SHA-256 of 256-bit random keys is stored, shown once | `TestSecretsAndPromptsAreNotStored` |
| Provider keys leak | Read from environment by variable name; never in database, logs, UI or errors | same test, with a key that is really used |
| Prompt or response retention | Not stored. Opted-in cache entries live in Redis until their TTL | same test |
| Cache leak across tenants | The team is part of the key, and the key covers every output-affecting field | `TestCache`, `TestKeyCoversEveryField` |
| SSRF through provider URLs | Platform admin only; https and port 443; every resolved address must be public and is the one dialed; no redirects, no proxy | `TestGuard` |
| Provider text in errors | Errors are built from status codes, never from provider bodies | `TestStatusClassification` |
| Request flooding | Body, header and time limits, in-flight cap, per-team limits that fail closed | `TestParameterErrors`, `TestRedisDownFailsClosed` |
| Slow client holding memory | Write deadline and one chunk in flight | `TestBackpressure` |
| Double spending by replay | Idempotency keys, database-enforced | `TestIdempotency` |
| Tampering with history | Triggers reject changes to ledger, audit and prices | `TestLedgerIsAppendOnly` |
| Script injection in the dashboard | React escaping and a strict Content-Security-Policy | not tested automatically |
| Demo controls abused | Exist only with `DEMO_CONTROLS=1`, platform admins only, mocks only | `TestMetricsAndOpsScoping` |

## Accepted limits

- **The bundled Compose file is for local use**: fixed database password, demo controls on, no TLS,
  Grafana readable without login. Every port binds to 127.0.0.1.
- The gateway's database role owns the tables, so someone with that password could disable triggers.
- The dashboard keeps the admin key in `sessionStorage`; a script running in that origin could read it.
- Denied admin requests are not written to the audit log.
- An idempotency row stores a team-salted SHA-256 of the body. Someone with the database could
  confirm a guess of a short prompt.
