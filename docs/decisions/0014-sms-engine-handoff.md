# 0014. SMS engine hand-off: correlator, queues, delivery reports

**Date:** 2026-11-23 · **Status:** Proposed

Answers OD-10 (ROADMAP §4.3) **from the v3 code**, not yet from the engine's owners. The evidence, with v3 file and line references, is in [`OD-10-v3-engine-contract-findings.md`](OD-10-v3-engine-contract-findings.md). The provisional contract samples are in `test/contract/v3/` (see its `README.md` and `MANIFEST.md`).

## Context
v4 must hand SMS to the existing Go SMS engine exactly as v3 does, without changing the engine (D-14, system design §5.2). OD-10 asked four questions: the correlator's format and length; whether single sends go to gateways directly or through the engine's queues; how Safaricom bulk delivery reports come back; and how contact-group campaigns work without `VASPRO_BULK_COMPOSE`.

The v3 code answers all four (findings §1):
- the correlator is MySQL's `outbox.outbox_id`, a `bigint` around 5.47 × 10⁹, sent as a string of digits under a different field name per hand-off;
- single sends are queued (`VASPRO_QUICK*`);
- Safaricom 6D delivery reports go to `mno_sys/dlr.php`, outside v3;
- `VASPRO_BULK_COMPOSE` carries list IDs and a count, so its consumer reads v3's MySQL contact tables, which v4 can't fill.

It also shows faults v4 must not carry over:
- v3 publishes with a routing key its own binding doesn't use, with no confirms (findings §2);
- several delivery-report handlers record failures as delivered (§5.3);
- resends depend on something polling v3's `outbox` table (§5.4).

## Decision
The recommendations of findings §7, as v4's hand-off contract:

1. **Correlator.** A numeric `bigint` from a dedicated Postgres sequence, starting at **100 000 000 000 000** (15 digits). It never collides with v3's `outbox_id` range (about 5.5 × 10⁹), fits any bigint column the engine or DLR tables use, and stays under the 16 characters 6D is known to accept. It is stored on the v4 message next to the UUIDv7 and sent as a JSON **string** in the field each hand-off expects (`outbox_id`, `correlator`, `kmp_correlator`, `uniqueId`, `account`). No UUIDs on the wire until Blocked-on question 3 is answered.
2. **Single sends.** Published to the `VASPRO_QUICK` family in the findings §3.1 shape. v3's spread over the numbered queues is kept but made deterministic (correlator mod n) instead of random; `_6` for Ghana, `_7` when `network_regex == 2`.
3. **Groups and bulk.** v4 expands groups from its own contacts service and publishes batches in the `VASPRO_OUTBOX_API` shape (an object with `campaignId` plus numbered items). **Never `VASPRO_BULK_COMPOSE`.** The batch size is agreed with the engine's owners; it starts at 500 per message and is configurable.
4. **Delivery reports.** Every `dlr_url` / `callbackUrl` points at **v4's own DLR endpoint**, never the client's URL. v4 records the status, then sends it to the client as its own signed webhook. This depends on Blocked-on question 4; until it's answered, plan a fallback that reads the engine's DLR store.
5. **DLR mapping.** Kannel types map as: 1 → delivered; 2 or 16 → failed; 4 → buffered (pending); 8 → accepted by the SMSC. Repeats are idempotent: one terminal status per correlator, and later callbacks don't change counters. The v3 bugs in findings §5.3 are negative tests (`test/contract/v3/dlr/expected-status-mapping.json`).
6. **Hand-off safety.**
   - Passive declares only: v4 declares and binds nothing on the production broker, and refuses to start if the topology is missing.
   - `mandatory=true` and publisher confirms; a `basic.return` or a nack is a failed hand-off.
   - One long-lived connection with a channel pool, not one connection per message.
   - A failed confirm means the message isn't submitted, and the outbox retries it.
   - v4 records `submitted` itself when the broker confirms the publish; it doesn't expect a 2000 record from the engine (findings §5.5).
7. **Daraja.** v4 owns `CallBackURL` for STK, the C2B confirmation and validation URLs, and the B2C result and timeout URLs. It records every callback, then forwards to the client. Samples come from the Daraja sandbox (`test/contract/v3/daraja/`), since v3 never receives raw Daraja payloads (findings §5.6).
8. **Credentials.** Every credential found in the v3 code is rotated before v4 shares any infrastructure with v3 (findings, preamble).

## Blocked on
This ADR stays `Proposed` until the engine and gateway owners answer these questions, copied from findings §6:

1. **Bindings:** confirm the live bindings for each queue in 2.1. Run `rabbitmqctl list_bindings`, or export the definitions from the management UI. Is the `<NAME>_ROUTE` binding present everywhere?
2. **Consumers:** which service consumes each queue, its prefetch and ack mode, and what it does with an invalid message (drop, requeue or dead-letter).
3. **Correlator limits:** the maximum length and character set of Safaricom 6D `uniqueId`, of the mno_apps `correlator`, and of Kannel `account`. v3 proves that 16 characters such as `PRTAL#1234567890` are accepted by 6D. Does any engine or DLR table store the correlator as `bigint`? `outbox_dlr.outbox_id` is a bigint.
4. **DLR route:** where does `mno_sys/dlr.php` send Safaricom DLRs? Does the engine, or mno_sys, POST a DLR to the `dlr_url` / `callbackUrl` / `kmp_dlrUrl` in the payload? In what format and how many times?
5. **OUTBOX_API callbacks:** that payload has no `dlr_url`. How does the engine find the callback? (Probably from MySQL.)
6. **Token refresh:** which process writes `sdp_credentials`, and what does code 2077 mean?
7. **Resend poller:** what polls `outbox` for `sent=251` and what does it do?
8. **Staging:** is there a staging broker or vhost with a consumer that does not send to real handsets? If not, Phase 7 needs one (a sink engine) before any end-to-end test.
9. **NESTED and bulk-submit correlators:** the consumer creates outbox rows for NESTED. What correlator does it return to the client, and how?
10. **Production drift:** is the deployed code the same as this zip, particularly `QuickSendVerification` lines 2476 and 2506 (`$enqueue = 1`, `$retry = true`)?

## Raised while building the adapter (2026-11-23)
These came up building `internal/messaging/adapters` against the provisional samples. They aren't in findings §6; add them to what the engine owners are asked.

11. **`VASPRO_QUICK_7`:** findings §2.1 says v3 publishes a `network_regex == 2` message to `_7` as "a second publish". v4 publishes it **once**, to `_7` only, since publishing twice could send it twice. Is v3's second publish deliberate (does another consumer read `_7`)?
12. **Encoding:** v4 encodes bodies as PHP's `json_encode` does with its default flags (`/` as `\/`, every non-ASCII character as `\uXXXX`, `<>&` unescaped), because findings §2 says v3 calls it with no flags. The captures confirm or correct this.
13. **`campaign_id` / `campaignId` and `sms-id`:** v4's campaigns have UUIDs, v3's numeric IDs. The adapter sends the number and caller tag it's given (0 when there's no campaign). What should v4 send, and does the engine look the campaign up in v3's MySQL (see question 5)? *Until answered, v4's single sends carry `campaign_id` 0 and `sms-id` `VASPRO_V4` (built 7.8).*
14. **`VASPRO_OUTBOX_API` has no `dlr_url`,** so recommendation 4 can't hold for batches until question 5 is answered.
15. **An unconfirmed publish** (no confirm before the timeout, or the channel failed) may have reached the engine. The outbox's retry then hands it off again with the same correlator. Does the engine ignore a correlator it has already sent?

16. **Sender routes:** does the engine use the same sender → Safaricom 6D route table as v3's API, or its own copy? (v3's API uses it only on its direct paths, SMPP and `enqueue=1`.)
17. **Unmapped senders:** does the engine send senders not in the mapping as `22067` on Airtel, Telkom and Equitel?
18. **`sdp_credentials.is_blocked`:** what does `0` mean? v3 answers "account is blocked" when it is 0.

(16–18 are from `docs/reference/v3/ke-routes/README.md`.)

19. **`message_pages`:** v3 sends `ceil(characters / 160)` (findings §3.1), whatever the encoding. v4 sends the real segment count (GSM-7 160/153, UCS-2 70/67, extended characters and emoji never split; task 7.3), which differs for UCS-2 and long messages. Does the engine use `message_pages` for anything (pacing, charging, splitting), or split the text itself?
20. **Delivery reports (task 7.9, OQ-28):** until question 4 is answered, v4 assumes the engine calls each message's `dlr_url` with v3's /v3/callback/create query (`type`, `message_id` = the correlator, `dlrvalue`, the rest kept raw), GET or form POST, and may repeat it. Is that the format, and does the engine append `message_id` to the URL it's given? A Kannel type 16 is handed off again by v4 with the same correlator: does the engine accept that?
21. **Campaigns (task 7.11, OQ-30):** until question 13 is answered, a v4 campaign's batches carry `campaign_id` = its `engine_id`, a number from 9,000,000,000 upwards that v3's own campaign IDs shouldn't reach (please confirm v3's highest), with `sms-id` `VASPRO_V4`; a campaign message the SMSC refuses is handed off again alone through `VASPRO_QUICK` with the same `campaign_id` and correlator. A failed batch publish is retried whole with the same correlators (question 15's concern, for 500 at once). Does the engine look `campaign_id` up anywhere, and is that range safe? Until question 5 is answered, batch messages' delivery reports are assumed to reach v4's endpoint as single sends' do.

## Kenyan prefixes and routing (2026-11-23)
From v3's code, in `docs/reference/v3/ke-routes/` (reference data, not design):
- **Operator by prefix:** `internal/msisdn` embeds a copy of `ke-number-prefixes.v3.json` (a test fails if it differs from the reference). A number is normalised to 12 digits `254…` and the longest prefix wins; `UNKNOWN` is refused at validation (v3 sent it through INFNAT). It's v3's table, not the Communications Authority's plan: ported numbers are misdetected, as in v3, accepted for Phase 7.
- **Routing fields:** `internal/routing` embeds `ke-networks.json`: per network, v3's name, `network_regex` (also sent as `gateway`) and `alert_type`. SAFARICOM is `1`/`TRANSACTIONAL` (hard-coded in v3's quick send). **AIRTEL_KE, TELKOM_KE and EQUITEL are placeholders** until v3's `networks` query result arrives; the adapter refuses them with `ROUTE_NOT_CONFIGURED`, and so does any network not in the table. The adapter takes these fields from the table, never from its caller.
- **Reference only in Phase 7:** SMSC names, the 6D routes, CpIds and PackageIds, and the three sender CSVs. The engine picks them; no payload carries them. The 6D credentials come from the secrets manager later.
- Both tables are data: the checked numbering plan, or the `networks` result, replaces its file with no code change.

**TODO, not acted on: check v3's table against the Communications Authority numbering plan:**
- [ ] 25474x: v3 maps all of 074x to Safaricom. We believe 0747 belongs to JTL (Faiba); check the rest of 074x as well.
- [ ] 2541x: v3 decides on two digits only, so 0100-0109 are all Airtel, 0110-0129 are all Safaricom, and 0130-0199 are UNKNOWN. Check the actual 01xx blocks.
- [ ] 25476x: apart from 0762, 0768 and 0769, every 076x is Equitel in v3. Check 0760, 0761 and 0763-0767.
- [ ] 25475x: apart from 0757-0759, every 075x is Airtel in v3. Check 0750-0756.
- [ ] 25420: this is the Nairobi fixed-line area code, which v3 labels Telkom. Decide whether v4 should reject it for SMS.
- [ ] There is no rule for 077x beyond Telkom, or for MVNOs. Add them if the plan lists any.

Also: contacts reads Kenyan mobiles by the pack's `mobile_prefixes` (`1`, `7`), so it refuses `2542…` numbers that v3's table maps to Telkom (`25420`). Resolve with the item above.

## Consequences
- Phase 7 builds against **provisional** samples. Tests reading a sample whose `MANIFEST.md` status isn't `captured` carry the build tag `contract_provisional` and run with `make test-contract-provisional`, not `make test`.
- **Phase 7 can't be marked done** until the `MANIFEST.md` rows for `vaspro_quick`, `vaspro_outbox_api`, `safaricom_6d_dlr` and the Kannel DLRs say `captured` (ROADMAP Phase 7 exit gate).
- The messaging schema gets `messaging.sms_correlator_seq` and `messages.correlator` (task 7.1's migration, started ahead of it).
- The adapter (`internal/messaging/adapters`, task 7.8) publishes only to the `VASPRO_QUICK` family and `VASPRO_OUTBOX_API`; any other queue is refused before the broker. The direct HTTP gateway calls (Safaricom 6D, mno_apps) aren't built: findings §1 says single sends are queued.
- v4's resends never rely on polling a table the engine reads; they are v4's decision on the pack's next route (system design §5.2).
- v3's TZ routing (`TZ_SMS…`) is dropped (findings §2.1).
- If a captured sample contradicts the findings, the sample wins, and this ADR and the findings are corrected before the ADR is accepted.
