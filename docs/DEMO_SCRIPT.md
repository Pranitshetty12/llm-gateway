# Two-minute demo

Before: `docker compose up --build -d --wait`, then `docker compose exec gateway-a /gwctl demo-keys`.
Open http://localhost:8080 and sign in with `PLATFORM_KEY`. No provider key is needed.

| Time | Do | Say |
|---|---|---|
| 0:00 | Overview | "One API in front of several models. Solid is spent, hatched is reserved, dotted is uncertain. The mark is a hard limit." |
| 0:15 | **Send 50 requests** on acme | "Every attempt reserves its worst case first, then charges actual usage and releases the rest." |
| 0:30 | Providers: mock-a, simulate **Return 500**. Back to Overview, **Send 50 requests** | "Requests fail over to mock-b. A 500 might still have been billed, so that money turns dotted. No timer refunds it." |
| 0:50 | Providers: failover events and the open circuit. Open one request's timeline | "Two attempts, separately funded. SENT was committed before any network traffic." |
| 1:05 | Set mock-a to **Slow**, **Send 50 requests**, then **Crash a gateway** | "That is a real process kill. The other gateway keeps serving." |
| 1:20 | Wait for the hatched part to turn dotted | "Unsent money came back. Sent money is held, because nobody can know what happened." |
| 1:35 | Set mock-a to **Healthy**. Change the limit to just above current use, **Send 50 requests** | "Budget runs out under load: some succeed, the rest get 402, and the bar never crosses the mark." |
| 1:50 | Point at **Books balance** | "The server replays the whole ledger. Every invariant still holds." |

The same story without a browser, with assertions: `bash deploy/demo.sh`.
