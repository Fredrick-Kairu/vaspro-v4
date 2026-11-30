# OD-10: how v3 hands SMS to the engine (findings from the v3 code)

Status: findings for the ADR. Source: the v3 zip `vaspro-api-v3-2` (PHP/Phalcon) and the `vaspro.sql` schema dump. Reviewed 23 Nov 2026.

All file references are relative to `vaspro-api-v3-2/app/`. Line numbers are from the zip. **The zip may not match what is running in production.** Treat every finding here as "what the code says". Confirm the items in section 6 against production before Phase 7 relies on them.

No credentials are reproduced in this document. The v3 code contains plaintext credentials (RabbitMQ, Safaricom, M-Pesa, mail), including **RabbitMQ credentials written into live code in `MessagingController.php` (around lines 2300–2310, 2350–2360 and 2560–2566) and in commented-out code (around 3024–3030)**. Treat all of them as leaked and rotate them.

---

## 1. Short answers to the four OD-10 questions

| # | Question | Answer from the code | Confidence |
|---|---|---|---|
| 1 | Correlator format and length | The MySQL `outbox.outbox_id` (`bigint` auto-increment), currently around 5.47 billion (10 digits). It is sent as a **string of digits** in most payloads. It travels as `outbox_id` (quick queue), `correlator` (OUTBOX_API queue, mno_apps), `kmp_correlator` (bulk-submit queue), `uniqueId` (Safaricom 6D) and `account` (Kannel). One exception: the direct Safaricom path in `apiAction` sends **one** `uniqueId` for the whole batch, `"PRTAL#" + campaign_id`. | High for the format. The Safaricom `uniqueId` length limit is unknown. |
| 2 | Single sends: direct or queued? | **Queued.** `/v3/BulkSMS/api/create` (QuickSendVerification) always publishes to `VASPRO_QUICK*`. `$enqueue` is hard-coded to 1 and `$retry` is forced to true, so both the direct-send branch and the refund branch are unreachable. The only always-direct path is `/smpp/api/create`. | High (from code) |
| 3 | How Safaricom bulk DLRs come back | Not to v3. Every 6D request sets `actionResponseURL` to `mnoApps.newSafBulkDlrUrl`, a separate `mno_sys/dlr.php` service outside this repo. What it does next (DB write, `core_dlr`, client callback) is not in the v3 code. | High that v3 doesn't receive them. The onward route is unknown. |
| 4 | Contact-group campaigns without `VASPRO_BULK_COMPOSE` | Possible, and needed. `BULK_COMPOSE` carries only `list_ids` and a recipient **count**, so its consumer must read v3's MySQL contact tables. v4 contacts are in Postgres and that consumer can't see them. v4 should expand groups itself and publish recipient batches in the `VASPRO_OUTBOX_API` format (section 3.2). | High (from code) |

---

## 2. RabbitMQ topology (what v3 does)

Source: `utils/Queue.php` lines 28–80 (`ConnectAndPublishToQueue`).

| Item | v3 behaviour |
|---|---|
| Names | The config value plus a suffix: `<NAME>_QUEUE`, `<NAME>_EXCHANGE`, `<NAME>_ROUTE`, upper-cased. For example, `VASPRO_QUICK_1` becomes `VASPRO_QUICK_1_QUEUE`, `VASPRO_QUICK_1_EXCHANGE` and `VASPRO_QUICK_1_ROUTE`. |
| Queue declare | `durable=true`, `exclusive=false`, `auto_delete=false`, no arguments (no DLX, TTL or max-length). |
| Exchange | `direct`, `durable=true`, `auto_delete=false`. |
| Binding | `queue_bind(queue, exchange)` with **no routing key** (line 65). |
| Publish | `basic_publish(msg, <NAME>_EXCHANGE, <NAME>_ROUTE)`. The body is `json_encode($payload)` with `delivery_mode=2` (persistent). |
| Connection | A new connection and channel for every message, closed after publishing. vhost `/`. No publisher confirms and no mandatory flag. |
| Variants | `ConnectAndPublishToQueueTZ` publishes to the given names without suffixes, on a different broker. `ConnectAndPublishToQueueBB` uses the payments broker. |

**Important:** v3 binds with an empty routing key but publishes with `<NAME>_ROUTE`. On a direct exchange that message only reaches the queue if a **second binding** with routing key `<NAME>_ROUTE` exists. That binding must have been created by the engine or by hand. If it is ever missing, v3's publish "succeeds" and the message is silently dropped, because there are no confirms and no mandatory flag.

**Rule for v4:** don't declare or bind anything on the production broker. Check the topology at startup (passive declare) and refuse to start if it's missing. Publish with `mandatory=true` and publisher confirms. Treat a `basic.return` or a nack as a failed hand-off.

### 2.1 Queues v3 publishes SMS to

Config: `config/enviroment.php` lines 540–660 (`$prefix = "VASPRO"`).

| Queue base name | Used by | Code | Payload (section 3) |
|---|---|---|---|
| `VASPRO_QUICK`, `_1`, `_2`, `_3`, `_5` | Quick single send (`/v3/BulkSMS/api/create`) | `MessagingController.php` 2981–3035 | 3.1 |
| `VASPRO_QUICK_6` | Same, when network = `GHANA_TRX` | 3008–3012 | 3.1 |
| `VASPRO_QUICK_7` | Same, when `network_regex == 2` (a second publish) | 3019–3035 | 3.1 |
| `VASPRO_OUTBOX_API` | Bulk API `/v3/BulkSMS/create` (default, `enqueue` 0 or missing) | 2346–2378 | 3.2 |
| `VASPRO_BULK_COMPOSE` | Portal group campaigns (`ApproveMessages`, `groupAction`, scheduler) | 633–668, 1639–1663; `SchedulerController.php` 860–879 | 3.3 |
| `VASPRO_NESTED` | Personalised API `/v3/BulkSMS/bulk/nested` (`nestedMessaging`) | 4859–4880 | 3.4 |
| `VASPRO_OUTBOXTEST_1` to `_4` | Bulk-submit API `bulk/create` (`bulkSubmitAction`) | 5361–5385 | 3.5 |
| `VASPRO_DLR` | Submit-success record. Only on the SDP SOAP path, which is unreachable (section 4). | `helpers/MqSendSms.php` 1205–1220 (also 991 and 1085) | 3.6 |
| `TZ_SMS…` (other broker) | Hard-coded tenant routing for one sender ID to non-Safaricom numbers | 2340–2370, 2560–2575 | Out of scope; drop it |

How quick sends pick a queue (lines 3001–3006): `rand(0,5)`. Values 1, 2, 3 and 5 go to `_1`, `_2`, `_3`, `_5`; values 0 and 4 go to the base `VASPRO_QUICK`. So the base queue gets about a third of the traffic and each numbered queue about a sixth.

Despite its name, **`VASPRO_OUTBOXTEST_*` is a production queue.** It is used by the live bulk-submit API.

---

## 3. Queue payloads (fields and types)

PHP `json_encode` of database values usually gives **strings**. That includes IDs from `lastInsertId()` (`ControllerBase.php` 833) and Phalcon model properties. Where the code casts a value with `(int)`, the type is given as int. All other types are "likely string". **Each one must be confirmed with a captured message.**

### 3.1 `VASPRO_QUICK*` (one message per recipient)
Built at `MessagingController.php` 2981–2995. The shared helper `ControllerBase::QueueMessage` (lines 648–690) uses the same shape.

| Field | Type | Meaning |
|---|---|---|
| `campaign_id` | string or int | v3 campaign |
| `message_pages` | int | SMS pages (ceil(len/160)) |
| `sms-id` | string | Caller tag, for example `"QUICKSENDVERIFICATION"` (the PHP function name, upper-cased) |
| `network_regex` | int | 1 for local (Kenya) routes. Otherwise taken from the international route table. |
| `network` | string | `SAFARICOM`, `AIRTEL_KE`, `TELKOM_KE`, `EQUITEL`, `GHANA_TRX`, `NIGERIA_TRX`, `SOMALIA`, `UK_TRX` |
| `alert_type` | string | `TRANSACTIONAL` or `INTERNATIONAL` (QueueMessage lower-cases it) |
| `recipients` | string | **One** MSISDN, `2547XXXXXXXX` with no `+` |
| `outbox_id` | string (digits) | **The correlator** |
| `short_code` | string | Sender ID |
| `gateway` | int | Same value as `network_regex` |
| `message` | string | Text as entered |
| `date_created` | string | `Y-m-d H:i:s`, Nairobi local time |
| `dlr_url` | string | The **client's** callback URL (`extra_data.dlr`); can be empty |
| `auth_token` | string | Constant `"auth_token_api"` (`"auth_token"` in QueueMessage). It is not a secret. |

### 3.2 `VASPRO_OUTBOX_API` (one message per API call)
Built at 2057–2215 and published at 2373. It's a PHP array with a string key plus numeric keys, so **JSON gives an object, not an array**:
```json
{"campaignId": 123, "0": {"correlator": "…", "msisdn": "…", "network": "…", "message": "…", "short_code": "…", "send_time": "…"}, "1": {…}}
```
Each item holds `correlator` (outbox_id), `msisdn`, `network`, `message`, `short_code` and `send_time` (`Y-m-d H:i:s`). `campaignId` is 0 when no campaign row was created. No `dlr_url` is sent here. It looks like the engine reads the callback from the campaign or the outbox row in MySQL; confirm this with the engine owners.

### 3.3 `VASPRO_BULK_COMPOSE`
Built at 644–654:
`action` ("BulkGroupCompose"), `sms_pages`, `callback_url`, `billable_amount`, `transaction_id`, `recipients` (**a count**), `short_code`, `message`, `campaign_id`, `list_ids` (a single list ID from `$listIds[0]`).
There are no MSISDNs and no correlators, so the consumer must read v3's MySQL. **v4 cannot use this queue.**

### 3.4 `VASPRO_NESTED`
Built at 4859–4867:
`campaignId`, `callbackUrl`, `rate`, `short_code`, `user_mapId`, `send_time`, and `message_data`, an array of `{recipient, network, valid (bool), smsPages, uniqueId (the client's), message}`.
No outbox rows exist yet, so **the consumer creates the correlators.** Messages are pre-processed: `&` becomes `{and}`, and `{line}`, `[line]` and `<line>` become `\n`.

### 3.5 `VASPRO_OUTBOXTEST_1` to `_4` (bulk submit)
Built at 5143–5185 and 5315–5367:
`campaignId`, `transactionId`, `kmp_code` (sender), `recipients` (a count), `kmp_dlrUrl`, and `kmp_messageData`. That is an array of `{kmp_sms-id:"BULK_SUBMIT_API", kmp_recipients, kmp_message, kmp_messageType, kmp_network, network_regex, kmp_message_pages, kmp_message_cost, kmp_timestamp, kmp_correlator}`.
Invalid numbers are removed with `unset()`, which leaves gaps in the array. When that happens **`kmp_messageData` becomes a JSON object with numeric keys** instead of an array.

### 3.6 `VASPRO_DLR` (submit-success record, unreachable path)
`MqSendSms.php` 1205–1220: `network`, `correlator`, `service_id`, `request_id`, `delivery_status:"2000"`, `delivery_description:"SubmitSuccess"`, `route`, `gateway` (1 single, 2 multi), `msisdn` (comma-joined), `callbackUrl`.

---

## 4. HTTP gateways v3 calls directly

| Gateway | Function | Reachable? | Request shape |
|---|---|---|---|
| Safaricom 6D bulk API (`POST …/api/public/CMS/bulksms`, bearer token) | `MqSendSms::Send6DBulkSMS` 465–633 | **Yes.** It is the only live Safaricom sender. `SendSafaricomQuickSMS` (938) and `OptimizedSafaricomSendSms` (1127) return it as their first line. | `{"timeStamp": date("YmdGis"), "dataSet":[{"userName","channel":"sms","packageId","oa","message","uniqueId","msisdn":"2547…,2547…","actionResponseURL"}]}`. `packageId` is left out for test gateways. Success requires HTTP 200, `status` truthy and `statusCode == "SC0000"`. |
| Safaricom 6D token | `Query6DToken` 106–200 | Yes | v3 **reads** the token from MySQL `sdp_credentials` (`cp_id`, `expiring_on > now()`, `is_blocked`). **Nothing in v3 calls `/api/auth/login`.** Another process refreshes the token. |
| Safaricom SDP ParlayX SOAP | `OptimizedSafaricomSendSms` body | **No** (unreachable) | Skip |
| MNO apps gateway (`GET …/mno_apps/outgoing.php?…`) | `SendOtherMnoSMS` 680–870 | Yes, for all non-Safaricom networks | Query: `msisdn`, `short_code`, `message`, `smsc`, `correlator`, `priority=3`, `dlr_url`, and `alert_type` (non-Airtel only). Airtel SMSCs `AIRTEL_TRX`, `AIRTEL_MOMT` and `AIRTEL_BULK` use `KannelOutgoingUrl` with `dlr_url = VasproDlrUrl`. Others use `MnoAppsAPI` with `dlr_url` pointing at v3's `/v3/callback/create?…&message_id=`. HTTP 200 or 202 counts as accepted. |
| Kannel `sendsms` | `KannelQueue` 636–675 | **No** (its only caller, line 923, is commented out) | It shows `account=<correlator>`, `dlr-mask=16` and `dlr-url`. Note that `username` and `password` are swapped in this code. |

`timeStamp` uses PHP `G` (hour **without** a leading zero), so its length varies (13 or 14 digits). Don't validate it as fixed-width.

---

## 5. Delivery reports (DLRs) and callbacks

### 5.1 Routes v3 exposes

| Route | Handler | Caller |
|---|---|---|
| `GET/POST /v3/callback/create` | `RedStringController::indexAction` 803–983 | Kannel via mno_apps. Query string `from=%P&msg=%I-%t&type=%d&time=%t&usr=%n&message=%b&kannel_id=%F&MSISDN=%p&dlrvalue=%A&message_id=<correlator>` |
| `GET/POST /v3/SMS/Report/kannel/dlr` | `MessagingReportController::kannelDLR` 282–358 | Kannel |
| `GET/POST /v3/SMS/Report/kannelbulk/dlr` | `kannelBulkDLR` 359–414 | Kannel (bulk DB) |
| `POST /smpp/api/create` | `SmppController::indexAction` | An SMPP front end (Kannel, `source:"SMPP-KANNEL"`) submitting MT messages |

### 5.2 Status codes (`outbox_dlr.status`, int, default 2000)

| Code | Meaning in v3 | Written by |
|---|---|---|
| 2000 | Submitted or queued ("QueuedForDelivery", "SubmitSuccess") | v3 when a quick send is published (2961); the engine (VASPRO_DLR) |
| 2001 | Failed or rejected (Kannel type 16) | DLR handlers |
| 2002 | Delivered ("DeliveredToTerminal", or the `stat:` value) | DLR handlers |
| 2003 | Failed to queue or submit ("FailedQueuedSubmitted", "FailedToQueueMessage") | v3 |
| 200 | Stray value: `kannelDLR` stores it for any type other than 1 | bug |

Kannel `%d` DLR types: 1 delivered, 2 failed, 4 buffered, 8 SMSC accepted, 16 SMSC rejected.

### 5.3 v3 DLR bugs v4 must **not** copy (keep them as negative tests)
1. `/v3/callback/create` treats **every type other than 16 as delivered**, including 2 (failed), 4 (buffered) and 8 (SMSC ack).
2. In the `BLAST_BULK` branch of the same handler, a new row stores 2001 for "delivered", which is the reverse of the normal branch. The update branch also writes to an undefined `$dlr`.
3. `kannelBulkDLR` records type **2 (failed) as 2002 delivered**.
4. `kannelDLR` parses `dlrvalue` by splitting on spaces and taking item [7] (`stat:…`). This fails if the SMSC's DLR text is formatted differently.
5. Campaign counters (`bulk_campaign_reports.delivered/failed`) go up on **every** callback, including repeats.

### 5.4 Who resends
* **BLAST_BULK only:** on `dlrvalue == "NACK/REJECTED"` with `number_of_sends <= 5`, v3 sets `outbox.sent=251, processed=0, priority=10` (RedStringController 834–841). The resend itself is done by **something outside this repo** that polls the MySQL `outbox` table.
* Quick sends: there is no application-level resend. `retry` is always true and only affects whether the client is refunded.
* SMPP: when the send fails, v3 returns HTTP 500 (`retryKannel`), so the **SMPP front end retries**.
* v4: resends belong to v4 (OD-10 ADR). Never rely on outbox-table polling.

### 5.5 The "2000 submitted" record
v3 writes `outbox_dlr` status 2000 itself only for quick sends (2961). For OUTBOX_API, NESTED, BULK_COMPOSE and bulk-submit it writes nothing; the engine or later DLRs fill it in. **For v4:** record the `submitted` status yourself when the broker confirms the publish. Don't expect a 2000 from the engine.

### 5.6 M-Pesa (Daraja) callbacks: v3 does not receive raw Daraja payloads
* **STK push:** `CheckOutController::stkInitiate` sends `CallBackURL` = **the client's own URL** (lines 305–308, then `MpesaTools::InitiateMpesaStk`). Safaricom posts the result straight to the client. v3's own `/v3/callback/mpesa/stk` (`RedStringController::checkoutMpesaCallback` 463–502) is a stub that only returns 200. **v3 never records STK outcomes.**
* **C2B:** `/v3/payment/mpesa` (`PaymentsController::mpesaAction` 2827+) accepts a **forwarded** payload, optionally wrapped in `{"payload": …}`, with `token`, `TransAmount`, `TransType` (not Daraja's `TransactionType`), `TransID`, `BillRefNumber`, `BusinessShortCode`, `OrgAccountBalance`, `MSISDN`, `KYCInfo`, `TransTime` and `ReconType`. Some intermediate service normalises it first.
* **B2C:** `/v3/payouts/b2c/callback` (`BulkPaymentsController::mpesaCallbackAction` 26–133) accepts a **normalised** payload from the payments service: `id`, `transaction_id`, `response_code`, `response_status`, `response_description`, `b2c_balance` and `transaction_amount`. It is not Daraja's `Result` object.

So "golden Daraja samples from v3" can't be captured from v3. v4 talks to Daraja directly. Take the raw Daraja samples from the **Daraja sandbox**. Only add v3-shaped samples if v4 has to accept forwarded traffic during migration.

---

## 6. Questions only the engine and gateway owners can answer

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

---

## 7. Recommendations for the OD-10 ADR

1. **Correlator.** Use a numeric `bigint` from a dedicated Postgres sequence, starting at **100 000 000 000 000** (15 digits). It never collides with v3's `outbox_id` range (about 5.5 × 10⁹). It fits any bigint column the engine or DLR tables use. It stays under the 16 characters 6D is known to accept. Store it on the v4 message next to the UUIDv7, and send it as a JSON **string** in the field each hand-off expects (section 1, row 1). Don't send UUIDs until question 3 is answered.
2. **Single sends.** Publish to the `VASPRO_QUICK` family using the 3.1 shape. Keep v3's spread over the numbered queues, but make it deterministic (correlator mod n) instead of random. Use `_6` for Ghana and `_7` when `network_regex == 2`.
3. **Groups and bulk.** v4 expands groups from its own contacts and publishes batches in the `VASPRO_OUTBOX_API` shape (the object with `campaignId` plus numbered items). Never use `BULK_COMPOSE`. Pick the batch size with the engine owners; start at 500 per message.
4. **DLRs.** Put a **v4 DLR endpoint** in every `dlr_url` / `callbackUrl`, never the client's URL. v4 then records the status and forwards it to the client with its own signed webhook. This depends on question 4. Until it's answered, plan a fallback that reads the engine's DLR store.
5. **DLR mapping.** Map Kannel types properly (1 → delivered; 2 or 16 → failed; 4 → buffered or pending; 8 → accepted). Treat repeats as idempotent: one terminal status per correlator, and later callbacks don't change counters.
6. **Hand-off safety.** Use passive declares, `mandatory=true` and publisher confirms. Use one long-lived connection with a channel pool, not one connection per message. A failed confirm means the message isn't submitted, and the outbox retries it.
7. **Daraja.** v4 owns `CallBackURL` for STK, the C2B confirmation and validation URLs, and the B2C result and timeout URLs. It records every callback, then forwards to the client. Take the samples from the Daraja sandbox (see `test/contract/v3/daraja/`).
8. **Credentials.** Rotate every credential found in the v3 code before v4 shares any infrastructure with v3.
