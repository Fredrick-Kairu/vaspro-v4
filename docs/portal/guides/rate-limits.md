# Rate limits

| Limit | Applies to |
|---|---|
| 1,200 requests a minute | each caller address |
| 600 requests a minute | each API client |
| 10 live top-ups an hour | each account (live API clients) |
| 1,000 sandbox messages a day | each account |

Over a limit the answer is `429` with `RATE-4290` (or `LIM-4501` for the sandbox's daily messages) and a `Retry-After` header: the seconds to wait. Wait that long, then retry with the same Idempotency-Key.

Your own limits, which you set per account, API key, campaign or sender ID in the portal, are separate: see the reference's messaging limits. They answer `LIM-` codes and warn you with `messaging_limit.crossed` at 80%.
