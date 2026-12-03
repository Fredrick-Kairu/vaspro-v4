# Errors

Every error is `application/problem+json` (RFC 9457) with a VASPRO `code`:

```json
{
  "type": "https://docs.vaspro.io/errors/VAL-4020",
  "title": "Phone number not valid",
  "status": 422,
  "code": "VAL-4020",
  "detail": "the number isn't a Kenyan mobile",
  "retryable": false,
  "request_id": "…"
}
```

Handle errors by `code`, never by `title` or `detail`, which may be reworded. Quote `request_id` when you contact support.

## Families

| Family | Means | Usually |
|---|---|---|
| `AUTH` | credentials, scopes, step-up, permissions | fix the credential or ask for the scope |
| `KYC` | the account's verification tier | verify the account in the portal |
| `VAL` | the request isn't valid, or something it names doesn't exist | fix the request |
| `BAL` | not enough money or tokens, or no price | top up, buy tokens, or turn on auto-buy |
| `CMP` | compliance: consent, send windows | check the number's consent or send later |
| `RTE` | the message can't be routed or handed to the operator | try another number or later |
| `DLR` | a delivery report's reason, in events and timelines | nothing to retry: the operator said so |
| `RATE` | too many requests | wait for `Retry-After`, then retry |
| `LIM` | one of your limits, or your tier's cap | raise the limit, or wait for the period |
| `PAY` | the payment rail's answer | depends on the code |
| `SYS` | VASPRO's fault | retry with the same Idempotency-Key |

## Retrying

Each problem's `retryable` says whether retrying the same request can succeed. When it can (`SYS-9000`, `RATE-4290`, `PAY-6502`…), retry with **the same Idempotency-Key** and back off: VASPRO never does the work twice. When it can't, change something first.

## Every code

The table below is generated from VASPRO's error catalogue, so it's always complete.
