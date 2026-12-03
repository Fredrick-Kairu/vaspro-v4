# The sandbox

The sandbox runs the real gateway and services against simulators. Your code, the error codes, the webhooks and the ledger postings behave as they will live. A sandbox credential can never reach the SMS engine or M-Pesa, and never touches live money.

Use a **sandbox API client** (see [Authentication](authentication.md)) and a **sandbox webhook endpoint**. Sandbox events go only to sandbox endpoints, and live events only to live ones.

## Sandbox money

- Sandbox wallets hold **sandbox money**, the currency code `XTS`, which the portal shows as "KES (test)". It's priced like KES: a sandbox SMS token costs what a live one does.
- **Every month your sandbox main wallet is topped up to KES (test) 1,000.00**, on its first sandbox operation that month (your account's time zone). The balance's `sandbox_credit_resets_at` says when.
- **Tokens buy themselves:** every sandbox SMS wallet starts with an auto-buy rule (1,000 tokens when fewer than 100 are left). A message whose hold bought tokens shows the purchase in `auto_buy`. Turn the rule off to test what happens when tokens run out (`BAL-4002`).
- Sandbox money can't be transferred, converted, withdrawn or carried over to live, and isn't taxed.

## Test numbers

Sandbox messages go only to Kenya's reserved test numbers, each scripting its outcome. Any other number is `VAL-4029`.

| Number | Outcome | Reason |
|---|---|---|
| `+254700000001`–`049` | delivered within seconds | |
| `+254700000050`–`059` | failed | `DLR-7003` absent subscriber |
| `+254700000060`–`069` | failed | `DLR-7001` unknown number |
| `+254700000070`–`079` | refused by the operator, retried 4 times over about an hour, then failed | `DLR-7099` |
| `+254700000080`–`089` | delivered after 60 seconds | |
| `+254700000090`–`099` | no report; expired after 48 hours | `DLR-7010` |

Write them any way you like: `+254700000001`, `254700000001` or `0700000001`. An account may send **1,000 sandbox messages a day**; the 1,001st is `LIM-4501` until midnight in your time zone. Sandbox messages don't count against your live limits.

## Top-ups and checkout links

A sandbox client with `payments:topup` can top up its sandbox wallet by STK push, and one with `payments:checkout` can make checkout links. The simulator answers by **the amount's last whole digit**:

| Amount ends in | Outcome |
|---|---|
| 0, 6, 7, 8, 9 | paid; the sandbox wallet is credited |
| 1 | failed, `PAY-6505` insufficient funds |
| 2 | no answer; expired after about ten minutes, `PAY-6508` |
| 3 | cancelled by the payer, `PAY-6503` |
| 4 | failed, `PAY-6506` wrong PIN |
| 5 | failed, `PAY-6504` the payer didn't respond |

So KES (test) 100.00 succeeds and 101.00 fails for insufficient funds. Amounts are whole shillings. The payer must be a reserved test number.

## Going live

When your integration works, [go live](going-live.md): you swap the sandbox client for a live one. Nothing else in your code changes.
