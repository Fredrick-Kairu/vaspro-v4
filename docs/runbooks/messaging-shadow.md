# Messaging shadow run

Task 7.14 (OQ-33). For a copy of v3's SMS traffic, `vaspro messaging shadow` works out what v4 would have decided about each message. It compares that with what v3 did and reports every difference. It reads files only: no database, bus or SMS engine is touched, and nothing is stored, held or sent.

Phase 7's exit gate needs this report: v4's decisions match v3's, or every difference is explained and accepted. **The run waits for a copy of v3 traffic**, like the v3 dry runs.

## Input

One JSON object per line (JSONL). Each object is one message v3 handed to the engine:

- the fields of its `VASPRO_QUICK` payload (findings §3.1);
- what v3 charged;
- v3's client.

Only these fields are read; any others are ignored.

| Field | From v3 | Used for |
| --- | --- | --- |
| `outbox_id` | `outbox.outbox_id` (the correlator) | identifying the record in the report; required |
| `client_id` | v3's client | the report |
| `recipients` | the number, `2547…` | the network and the number check |
| `network`, `network_regex`, `alert_type` | the payload's | the route |
| `message_pages` | the payload's | pages |
| `short_code` | the payload's sender | the sender check |
| `message` | the text | segments and the text check |
| `campaign_id` | the payload's | not compared |
| `date_created` | `Y-m-d H:i:s`, Nairobi time | the send window |
| `units` | what v3 charged (assumed: one unit = one v4 token) | tokens; not compared when absent |
| `purpose` | `transactional` or `promotional` (assumed column) | the send window; not compared when absent |

**`units` and `purpose` are assumed columns.** v3's queue payload has neither, so the export that produces the copy must add them. Confirm them, and adjust the reader if they differ, when the copy arrives, as with the M-Pesa statement's columns (OQ-22).

The copy holds real numbers and texts, so it stays on the operator's machine and never goes into the repository. The report holds neither.

## Running it

```
vaspro messaging shadow -in v3.jsonl -out report/ [-packs packs]
```

It uses the KE pack's sender IDs, standard SMS rate and promotional window, and v4's Kenyan routes. It writes:

- **`report/summary.txt`** (also printed to standard output): the records compared, unreadable lines, the records with no difference, and the differences by category, explained and unexplained;
- **`report/differences.csv`**: one row per difference, with the v3 outbox ID, v3 client, field, v3's value, v4's value, the category and whether it's explained. It never contains a number or a text.

The exit code is:

- **0:** no unexplained difference;
- **3:** at least one unexplained difference;
- **1:** an error;
- **2:** bad arguments.

## What's compared

| Field | v4's decision |
| --- | --- |
| `network`, `network_regex`, `alert_type` | the network `internal/msisdn` reads from the number, and `internal/routing`'s fields for it |
| `route` | a network whose route is still a placeholder: v4 refuses it (RTE-6001) |
| `check` | the number (VAL-4020), the sender ID against the pack's (RTE-6020), the text (VAL-4027) |
| `pages` | segments: GSM-7 or UCS-2, 160/153 or 70/67 |
| `tokens` | segments × the pack's standard rate |
| `window` | for a promotional message, whether v4 would have queued it for the country's hours |

**Not compared:** consent and limits, because v3 clients' contacts and limits aren't in v4 yet. The window isn't compared without a `purpose`, and tokens aren't compared without `units`. The summary counts the records for each.

## Explained differences

These are differences v4 makes on purpose:

| Category | Why |
| --- | --- |
| `v3_pages_by_characters` | v3 counted pages as characters ÷ 160 rounded up; v4 counts real segments (ADR 0014 point 19) |
| `v3_units_follow_pages` | v3 charged its own page count |
| `placeholder_route` | v4 has no route for this network yet (Airtel, Telkom and Equitel's are placeholders until the engine owners confirm them) |
| `sender_not_in_pack` | v4 sends only the pack's sender IDs until client sender IDs arrive (Phase 12) |

Every other difference is unexplained. The exit gate needs each one fixed, or accepted and recorded here.
