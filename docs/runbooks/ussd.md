# USSD: charging and its alerts

A live USSD session is charged the network's per-session rate from the account's USSD token wallet:

- the rate is held when the session starts;
- the hold is captured once when it ends, however it ends.

The sandbox is never charged. The design is in data model §14 ("Charging") and §5 (wallet alerts, late captures, uncollected charges).

**Alerts:** log lines for now, as in messaging's runbook. Monitoring pages on them in Phase 16.

## `alert=ussd_charging_failed severity=page`

The ledger couldn't hold a session within `USSD_HOLD_SHARE` (1s by default), so the session ended `charging_failed` with the app's unavailable message. Every one is a client's outage: their callers saw the service as unavailable.

**What the client sees and doesn't:** the client isn't told their wallet is empty, and no `wallet.empty` is sent.

**What's counted:**
- `ussd.charging.failed` counts these sessions by network;
- `ussd.sessions.ended` counts them with reason `charging_failed`.

**Check:**
1. **The ledger's health:** `/readyz`, and its gRPC port (`USSD_LEDGER_GRPC_ADDR`).
2. **Its database:** lock waits on `ledger.balances`. Holds lock the wallet's balance row.
3. **Whether `USSD_HOLD_SHARE` is too tight** for the ledger's latency under load (`make test-perf`).

**No backlog to drain:** a failed session holds nothing and charges nothing.

**OQ-61:** a deferred charge for this case is open, to revisit if this alert pages in production.

## `alert=ledger_late_capture`

A token hold's capture came after its hold had expired, and the wallet still covered it, so it was captured late. For USSD, the session's capture was delayed past an hour, most likely because the ledger was down while the session ended. The sweep retries the capture for as long as the session is kept (an hour plus the grace).

`ledger.captures.late{outcome="captured_late"}` counts them. **Nothing to do** unless they're frequent; then look for what delayed the captures.

## `alert=ledger_uncollected_charge`

An expired hold's capture couldn't be covered: the wallet no longer had the tokens. The ledger recorded an uncollected charge rather than drop it.

`ledger.captures.late{outcome="uncollected"}` counts them.

**How it resolves:**
- **On its own:** it's collected, oldest first, when the wallet next covers it, either at the client's next manual purchase or after a settlement window.
- **By staff:** finance lists the open ones (`GET /v1/ledger/staff/uncollected-charges?status=open`). Staff may write a charge off:
  - one staff member requests it (`requestWriteOff`), with a fresh step-up and a reason;
  - another approves (`approveWriteOff`) or rejects (`rejectWriteOff`) it, also with a step-up.
- **Audit:** every change is kept in `ledger.uncollected_charge_changes`.

## `ussd: a session expired before it was recorded`

A held session's Redis key expired before its capture was recorded. This needs the ledger down for more than an hour, plus the grace.

The hold expires in the ledger and its tokens go back to the wallet, so the charge is lost. **Count these against the ledger's outage:** finance can raise them manually from the session's events in ClickHouse.

## Wallet alerts (`wallet.low_balance`, `wallet.empty`)

These go to the client, not to us. Billing emails them, live only, to the billing address and the account's Admins, and webhooks delivers them.

**When a client says they got none:**
- **Billing's dead letter:** `billing.dead_letter.wallet_alerts` holds an alert that couldn't be emailed after its retries.
- **The ledger's row:** `ledger.wallet_alerts` (its `state`, `low_armed`, `last_low_at`, `last_empty_at`). Each event goes at most once an hour, and `low_balance` only on the crossing below the level.
- **The level:** the USSD wallet's level is set once a day (`ussd.low_balance_levels`).
