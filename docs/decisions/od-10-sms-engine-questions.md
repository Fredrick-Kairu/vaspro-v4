# OD-10: questions for the SMS engine's owners, and the v3 samples Phase 7 needs

**Status:** superseded, 2026-11-23, before it was sent: the v3 code review answered OD-10 (`docs/decisions/OD-10-v3-engine-contract-findings.md`, ADR 0014), and its §6 holds the questions still for the engine's owners. Parts B and C below keep a few questions the findings don't ask (encoding, segment counting, pacing, DLR callback retries); fold any still needed into the engine owners' list. Originally: draft, not yet sent. Phase 7 can't start until this is answered and the samples are in `test/contract/v3/` (ROADMAP §4.3 OD-10, Stage A item A7, §8.5).

**For:** whoever runs the existing Go SMS engine and the gateways behind it (Kannel, the MNO apps gateway, the Safaricom bulk API account).

**Why we ask.** v4 replaces v3's PHP code but must not change the engine (decision D-14). It has to publish and call exactly what v3 does, so traffic can move from v3 to v4 one queue at a time. Everything v4 knows about the engine comes from reading v3's calls to it (system design §5.2); the engine's code isn't available to us. Where this draft states how v3 behaves, please correct anything that's wrong.

Each question says what v4 does with the answer. Part A is OD-10 itself; Part B is what we also need before building the adapter; Part C is the list of samples.

---

## Part A: OD-10

### A1. The correlator

v3 sends a numeric ID as the correlator. v4's message IDs are UUIDv7: 36 characters as `0193a5f2-7c1e-7b3a-9f00-4c2d8e1a6b55`, or 32 as hex without hyphens. The ID goes in a different field per hand-off.

| Hand-off | Field | What we need to know |
|---|---|---|
| RabbitMQ queues (`VASPRO_QUICK_*`, `VASPRO_OUTBOX_API`, `VASPRO_NESTED`, `VASPRO_OUTBOXTEST_*`) | `outbox_id` | Is it read as a number or as a string? Is it parsed, stored in a numeric column, or used in arithmetic? What's the maximum length? |
| Kannel `sendsms` | `account` | Does Kannel or anything after it truncate `account`? What's the maximum length, and which characters are allowed? |
| MNO apps gateway | `correlator` | The same three questions. |
| Safaricom bulk API | `uniqueId` | Safaricom's documented limit and allowed characters for `uniqueId`. |

1. **Can each field carry 36 characters with hyphens?** If not, can it carry 32 hex characters, or 26 Crockford base32 characters?
2. If a field allows **digits only**, how many digits does it allow? (We'd then send a numeric correlator that v4 maps back to the message.)
3. **Is the correlator echoed back unchanged in every DLR,** including each part of a multipart message and each retry or resubmission the engine makes? Or do some DLRs carry only the gateway's own message ID?
4. **Does the engine need correlators to be unique across v3 and v4** while both send at once? Is there any index, cache or deduplication keyed on `outbox_id` alone? (A v4 correlator won't collide with a v3 numeric ID, but a short numeric one might.)
5. Does anything use the correlator for **ordering or routing** (for example, picking a consumer or partition)?

*v4 uses this to choose the correlator format per route in the pack, and for the correlator round-trip test in 7.8 and 7.9.*

### A2. Single sends: direct gateway calls or the engine's queues

v3 sends some messages straight to a gateway over HTTP (Kannel `sendsms`, the MNO apps gateway, the Safaricom bulk API) and others through the engine's queues (`VASPRO_OUTBOX_API` for API sends).

1. **Which v3 traffic uses which path today?** For example: API single sends, OTPs, scheduled single sends, and each network.
2. **Should v4 keep the direct gateway calls,** or put all traffic on the engine's queues? If on the queues, which queue replaces each direct call, and does the engine then pick the SMSC from `gateway`/`network`, or does it need the SMSC named?
3. If v4 keeps the direct calls:
   - who paces them? (§5 assumes pacing towards operators stays in the engine, but a direct call skips the engine);
   - what are each gateway's rate limits, timeouts and error responses?
   - what's each gateway's address from v4's network, and its staging or test address?
4. **Are there SMSCs that only the direct path can reach,** or only the queues?

*v4 uses this to define the pack's hand-off types (7.7) and the adapter's paths (7.8).*

### A3. Safaricom bulk delivery reports

v3 sends `actionResponseURL` with each Safaricom bulk request, but the DLRs land on a separate DLR service, not in v3.

1. **Who runs that DLR service, and where do its records end up?** Does it feed `VASPRO_SAF_DLR`, a database, or something else?
2. **Does Safaricom use the `actionResponseURL` sent with each request,** or a URL registered per package or account? Can v4 give its own URL per request?
3. If it's registered per package, **can v4 get its own package,** or should the DLR service forward v4's DLRs to v4 (by correlator), and in what format?
4. What does a Safaricom bulk DLR look like (see C3), and **which source addresses** does it come from, so v4 can check where callbacks come from as it does for M-Pesa (4.4)?
5. Are bulk DLRs **batched** (several numbers per callback) or one per number?

*v4 uses this for the Safaricom path in DLR intake (7.9).*

### A4. Contact-group campaigns without `VASPRO_BULK_COMPOSE`

`VASPRO_BULK_COMPOSE` carries `campaign_id` and `list_ids`, and its receiver reads v3's contact tables. v4 has its own contacts service (Phase 6), so v4 will expand groups itself and hand off the numbers.

1. **Which queue should an expanded campaign go on?**
   - one message per number on `VASPRO_QUICK_n`?
   - a campaign with a list of numbers on `VASPRO_NESTED` or `VASPRO_OUTBOXTEST_n`?
   - and how is `n` chosen today (network, client, load)?
2. **How many recipients can one queue message carry?** Is `recipients` an array or a delimited string? Can one message carry numbers from different networks?
3. With several recipients per message and one `outbox_id`, **how does a DLR say which number it's for?** Does v4 need one correlator per number?
4. Is there a **pacing or prefetch limit** on the consumers that v4 should respect when handing off a 1,000,000-recipient campaign? Is the queue depth watched or capped?
5. Does anything else read `VASPRO_BULK_COMPOSE` or v3's contact tables that would break once v4 stops using it? (v3 keeps using it until each client moves.)

*v4 uses this for campaigns (7.11) and the 1M-recipient load test.*

---

## Part B: also needed before 7.7–7.10

These aren't part of OD-10's wording, but the adapter can't be built without them. The samples in Part C answer most of them; please confirm the rest.

### B1. RabbitMQ

1. For each queue: the **exchange name** (we read `<QUEUE>_EXCHANGE`), exchange type (direct), **routing key**, and whether the exchange and queue are durable or have any other arguments.
2. **Message properties** v3 sets: `delivery_mode` 2, `content_type`, `content_encoding`, headers, `message_id`, `timestamp`, priority.
3. Does the engine **declare the queues itself**, or must the publisher declare them? Should v4 declare passively only?
4. Are **publisher confirms** expected? What happens to an unroutable message?
5. The **virtual host**, and whether v3 and v4 may publish to the same queues at the same time during migration.
6. Is the **Tanzania server** (`TZ_SMS`, `TZ_SMS_VERIFICATION`) the same engine? *Tanzania isn't in Phase 7; it's here so we only ask once.*

### B2. Message fields

For `outbox_id`, `campaign_id`, `recipients`, `short_code`, `message`, `message_pages`, `network`, `gateway`, `alert_type` and `dlr_url`, please give:
- **types and whether each is required:** for example, is `campaign_id` null, 0 or absent for a single send?
- **allowed values** of `network`, `gateway` and `alert_type`, and what each does;
- **number formats:** `2547…`, `+2547…` or `07…`;
- whether the engine **counts segments** from `message`, or uses `message_pages` as given (what we charge has to match what's sent);
- **text encoding:** does the engine choose GSM-7 or UCS-2, or must v4 tell it? How should emoji, Swahili accents and GSM-7 extended characters be sent?
- the **validity period**, and who sets it;
- whether `dlr_url` may be **any HTTPS URL** v4 gives, and whether the engine adds query parameters to it (Kannel-style `%d`, `%A` placeholders?).

### B3. Delivery reports

1. The **Kannel DLR types** v3 receives (1 delivered, 2 failed, 4 buffered, 8 SMSC submit, 16 SMSC reject?), and the `dlrvalue`/`stat:` texts with their meanings, per network.
2. What 2001 and 2002 mean in v3, and **every other numeric status** stored.
3. **Who resubmits a rejected blast message** (v3 retries up to 5 times): v3's PHP, or the engine? v4 plans to decide retries itself (§5.2), so the engine mustn't also retry the same message.
4. Does the engine **retry a DLR callback** that fails or times out? With what schedule, and does it treat a non-2xx as a failure?
5. **What answer does the engine expect** from the DLR URL (status, body)?
6. **Who publishes the 2000 "submitted" records** to `VASPRO_DLR` and `VASPRO_SAF_DLR`, and **who consumes them?** Must v4 keep publishing them for those consumers?

### B4. Environments and credentials

1. Is there a **staging or test setup** of the engine and gateways v4 can use? Phase 7's exit gate (M1) is real SMS from staff accounts on Safaricom, Airtel and Telkom, with test numbers on each network.
2. **Credentials** for RabbitMQ, Kannel, the MNO apps gateway and the Safaricom bulk API go into the secrets store and are rotated (§5.2). Who issues v4's own credentials, and can v4 have separate ones from v3?
3. Which **source address** will v4 call from, if the gateways have allowlists?

---

## Part C: the v3 samples (`test/contract/v3/`)

Contract tests compare v4's output with these field by field: names, types, encodings, and queue, exchange and routing keys (ROADMAP §8.5). Please capture **real examples from v3**, with personal data replaced as described below.

### What to capture for each sample

- **A queue message:** the body exactly as published (raw bytes, not re-formatted), plus the exchange, routing key and every AMQP property and header. The RabbitMQ management UI's "Get messages" on a copy of the queue, or a shovel to a test queue, gives all of these.
- **An HTTP call:** the method, full URL with its query string, every request header, and the body as sent; then the response's status, headers and body.
- **A DLR or callback:** the same as an HTTP call, as received.
- For each: the **date**, and the **network and route** it was for.

### Replacing personal data

- **Phone numbers:** use `+254 700 000 000` to `+254 700 000 099` (§8.4's reserved block), in the same format as the original (`2547…`, `07…` or `+2547…`).
- **Message text:** replace with text of the same length and the same character set. Keep one sample with emoji, one with GSM-7 extended characters (`€ [ ] { } ~ ^ | \`), and one long enough to need three segments.
- **Tokens, passwords and API keys:** replace with `REDACTED` padded to the original length.
- **Client names and sender IDs:** use `VASPRO` or `TESTSENDER`.
- Keep IDs, correlators and timestamps in their **real format and length**: digits stay digits.

### The list

**C1. Queue messages** (one each)

| # | Queue | Notes |
|---|---|---|
| 1–5 | `VASPRO_QUICK_1` to `_5` | One campaign or scheduled send each; say which network or client each one carries |
| 6 | `VASPRO_QUICK_6` | Ghana. Only to confirm the shape; not needed for Kenya |
| 7 | `VASPRO_QUICK_7` | Say which network |
| 8 | `VASPRO_OUTBOX_API` | An API single send |
| 9 | `VASPRO_NESTED` | A nested bulk send, with its list of numbers |
| 10–13 | `VASPRO_OUTBOXTEST_1` to `_4` | Bulk to uploaded numbers |
| 14 | `VASPRO_BULK_COMPOSE` | Kept for reference only; v4 won't publish it |
| 15 | `VASPRO_DLR` | A 2000 "submitted" record |
| 16 | `VASPRO_SAF_DLR` | A 2000 "submitted" record for Safaricom |
| 17–18 | `TZ_SMS`, `TZ_SMS_VERIFICATION` | Optional now: Tanzania comes after Phase 7 |

Also, on any of the queues above: one **multipart (3-segment)** message and one **Unicode** message.

**C2. Gateway calls** (request and response)

| # | Gateway | Cases |
|---|---|---|
| 19 | Kannel `sendsms` | Accepted; refused (a bad SMSC or bad parameter); one per SMSC v3 uses in Kenya |
| 20 | MNO apps gateway | Accepted and refused, for Airtel, Telkom, Equitel and one international route |
| 21 | Safaricom bulk API | The token request and its response; a send accepted; refused (a bad package, a bad sender, an expired token) |

**C3. Delivery reports** (as received)

| # | Kind | Cases |
|---|---|---|
| 22 | Kannel-style DLR on `/v3/callback/create` | Delivered, failed, buffered, SMSC submit, SMSC reject; a multipart message's DLRs; a duplicate |
| 23 | Kannel DLR on `/v3/SMS/Report/kannel/dlr` | The same cases, if this path's format differs |
| 24 | MNO apps gateway DLR | Delivered and failed, per network, if they don't arrive as Kannel DLRs |
| 25 | Safaricom bulk DLR | Delivered, failed, absent subscriber, blacklisted or DND, from the DLR service (A3) |
| 26 | Operator failure reasons | For each network, the raw `stat:`/`err:` values or status texts for: delivered, absent subscriber, unknown number, blocked by content filter, sender ID not registered, expired. These fill the pack's DLR mapping tables (§8) |

**C4. Daraja callbacks** (§8.5 lists them too; Phase 4 was built on a fake and assumed columns, OQ-22)

| # | Kind |
|---|---|
| 27 | STK push callback: success, cancelled (1032), timeout (1037), insufficient funds (1), wrong PIN (2001) |
| 28 | C2B validation and confirmation |
| 29 | An M-Pesa org-portal statement export (CSV), a few rows, to confirm 4.6's assumed columns |
| 30 | B2C result and timeout callbacks, if v3 has them (Phase 13) |

### Where they go

```
test/contract/v3/
  README.md                  # who captured them, when, from where, and how data was replaced
  queues/<QUEUE>/<case>.json # {"exchange", "routing_key", "properties", "headers", "body_base64", "body"}
  gateways/<gateway>/<case>.json  # {"request": {...}, "response": {...}}
  dlr/<kind>/<case>.json
  daraja/<kind>/<case>.json
```

The JSON wrapper around each sample can be written by us from what you send. **The raw bytes are what matters**, so a test can check exact encoding.

---

## Once answered

- The answers become an ADR (`docs/decisions/0014-sms-engine-contract.md`), and OD-10 is marked answered in ROADMAP §4.3.
- The KE pack's `operators` and `routes` (Stage A item A6) are written from A2, B1 and B2.
- Phase 7 starts with the engine fake and the contract tests (7.8), as its kickoff prompt says.
