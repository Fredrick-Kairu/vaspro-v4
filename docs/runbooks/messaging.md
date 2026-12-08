# Messaging: load and resilience

Phase 7's exit gate needs the load and resilience results recorded here. They come from integration tests that run in `make check`, so every change re-checks them. This page records what was measured and what to watch in operation.

The shadow run has its own page: `messaging-shadow.md`.

## Reference machine

The development machine is the reference machine (Phase 3's exit gate):

- Apple M4, 10 cores, 16 GB;
- Docker Desktop 28.0.4 with a VM of 10 CPUs and about 8 GB;
- PostgreSQL 16, Redis and RabbitMQ 3.12 in testcontainers.

Measure again on production hardware in Phase 17.

## Load: a campaign of 1,000,000 recipients

**Test:** `TestCampaign_MillionRecipients` (`internal/messaging/app/campaigns_load_perf_test.go`, build tags `integration` and `perf`: it runs in `make test-perf`, not `make check`).

```
go test -tags=integration,perf -count=1 -timeout 25m -v -run TestCampaign_MillionRecipients ./internal/messaging/app/
```

What runs:

- **The audience:** a contacts group of 1,000,000 recipients (made-up numbers from +254700000000 upwards). The contacts fake generates them as they're read, so they cost the test no memory.
- **The settings:** expanded in pages of 500 at the highest pace (6,000 batches a minute).
- **What runs it:** the campaign runner and the batch hand-off run together, as `Run`'s loops do. They use the real adapter and a real RabbitMQ, which the fake engine consumes and counts.
- **The checks:** every recipient arrives exactly once, in 2,000 `VASPRO_OUTBOX_API` messages. All 1,000,000 messages are `sent`, with 2,000 batch holds. Peak heap growth is sampled every 20 ms.

**Targets (OQ-30):** under 10 minutes, with peak heap growth under 64 MB.

| Date | Code | Handed off in | Peak heap growth | Notes |
| --- | --- | --- | --- | --- |
| 2026-11-26 | 7.11 | 1m49s | 7.9 MB | no events yet |
| 2026-11-30 | 7.12 | 5m8s | 10.8 MB | with events: about 2,000,000 written to the outbox (accepted and sent) in the pages' and batches' transactions |
| 2026-11-30 | 7.13 | 6m53s | 10.7 MB | load average about 10 from other work on the machine (earlier runs about 3.5 to 7) |

**What the numbers say:**

- **Memory stays flat.** It doesn't grow with the campaign: the runner holds one page of 500 at a time.
- **Time is mostly writing to PostgreSQL:** the messages, their events and the batches.
- **The margin under 10 minutes has narrowed since events.** If it nears the target, start with the outbox writes, which double the rows each page writes.

## Resilience

| Test | What it shows |
| --- | --- |
| `TestHandOff_BrokerDown` (`internal/messaging/app`) | With RabbitMQ cut, three hand-off passes leave three messages `accepted`, with no attempt counted and nothing logged. One alert is logged (`alert=sms_engine_unreachable`). Once the broker is back, each message is delivered once, the recovery is logged, and none of the 3 holds is settled or released twice. |
| `TestBatchHandOff_RetriesAndFailures` (`internal/messaging/app`) | A campaign batch with the broker down counts no attempt and alerts. A batch retried after an unconfirmed and an unrouted publish goes on its third attempt, logged in order. After 5 nacks its messages fail RTE-6002 and its hold is released. |
| `TestHandOff_BrokerUnreachable` (`internal/messaging/adapters`) | Through a cut proxy, single and batch hand-offs are `ErrBrokerUnavailable` (nothing published), never a counted failure; restored, the next goes through. |
| `TestService_RunsAndSends` (`internal/messaging`) | `Run` started with the broker unreachable still serves `/readyz` and accepts sends. Once the broker is back, its own loop connects and delivers them, and the engine's reports come back through the DLR route. A sandbox credential's message is delivered by the simulator, with the engine getting nothing. |
| `TestSettleHolds_RetriesALedgerFailure`, `TestExpiry_Concurrent` (`internal/messaging/app`) | A capture the ledger refuses is left unsettled and retried by the sweep once the ledger is back, then never again. Concurrent sweeps settle each message once. |
| `TestCampaign_PageFailuresGiveBack`, `TestCampaign_ConcurrentRunners`, `TestCampaign_CancelledDuringAPage` (`internal/messaging/app`) | A campaign page whose hold fails stores nothing and gives back its count. Runners on several replicas never expand a recipient twice. A cancellation during a page gives back its hold and count. |

**Latest run** (2026-11-30, the 7.13 code): all of the above passed. They run in every `make check`.

## In operation

**Alerts:** log lines for now. Monitoring pages on them in Phase 16.

- **`alert=sms_engine_unreachable`:** the engine's broker can't be reached. It's logged once when the broker becomes unreachable, and once more when it's back. Messages wait in v4 as `accepted`, with no attempt counted; their deadlines keep running.
- **`alert=sms_engine_topology_missing`:** at startup, v3's exchanges or queues are missing on the broker. v4 declares nothing there and keeps retrying every `MESSAGING_ENGINE_RETRY`.

**When a dependency is down:**

- **The ledger:** a send can't hold its tokens, so it's refused. A capture or release that fails waits for the settlement sweep (`MESSAGING_SETTLE_INTERVAL`, 30s).
- **Contacts:** a send can't check consent, so it's refused. A campaign's check or page fails, and the next run carries on from its cursor.
- **Accounts:** sends fail closed.

**Settings that bear on load:**

- **The hand-off:** `MESSAGING_HANDOFF_BATCH` and `_HANDOFF_POLL` for single sends.
- **The engine adapter:** `MESSAGING_ENGINE_CHANNELS` and `_ENGINE_BATCH_SIZE` (500, also a campaign page).
- **Campaigns:** `MESSAGING_CAMPAIGN_RUNNERS`, `_CAMPAIGN_MAX_PACE` and `_CAMPAIGN_INLINE_WAIT`.
- **Events:** the relay publishes 1,000 events a pass, back to back while there are more.

**Volume:** a campaign writes about 3 events per message (accepted, sent and the final status). Every webhook endpoint subscribed to those types, or to `*`, receives each one.

## Not yet recorded

- **Real SMS on staging:** Safaricom, Airtel and Telkom through the real engine, with charges, VAT and final statuses. This needs staging (Phase 8) and the engine owners.
- **Load against the real engine and network.** The figures above stop at the broker.
