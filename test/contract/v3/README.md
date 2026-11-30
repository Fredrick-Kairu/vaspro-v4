# v3 contract samples (test/contract/v3)

These files describe **exactly** what v3 sends to the SMS engine and gateways, and what comes back. Phase 7's hand-off adapters and DLR handlers are tested against them, byte for byte.

## Current state: PROVISIONAL

Every file here was **derived from the v3 code or from Daraja's public docs**. None has been captured from production yet. `MANIFEST.md` gives each file's provenance and status. Until a file is marked `captured`:

* tests that use it must be tagged `//go:build contract_provisional`, or skipped with the reason "provisional sample";
* field **types** are best guesses. PHP usually JSON-encodes database values as strings. The samples follow that, but the captures decide.

A file is promoted by replacing it with an anonymised capture and changing its row in `MANIFEST.md` to `captured (date, who)`.

## Folder layout

```
test/contract/v3/
  README.md              this file
  MANIFEST.md            one row per sample: provenance, status, code reference
  tools/anonymise.py     run on every capture before it is committed
  queues/                RabbitMQ message bodies, one file per queue family
    amqp-topology.json   names, flags and bindings (confirm against a broker export)
  gateways/              outbound HTTP requests and responses (Safaricom 6D, mno_apps)
  dlr/                   inbound delivery reports, plus expected-status-mapping.json
  smpp/                  /smpp/api/create submissions from the SMPP front end
  daraja/                raw Daraja callbacks (sandbox), for v4's own M-Pesa endpoints
    v3-forwarded/        the normalised shapes v3 receives from the payments service (migration only)
```

Naming: `<target>.<kind>[.<variant>].<ext>`. `<kind>` is one of `message` (queue), `request`, `response` or `query` (a raw GET line or form body). A file whose name contains `MISSING` is a placeholder for a sample nobody can derive from code.

## How to capture (ask the v3 and engine owners to do this, not Claude Code)

| What | Method | Notes |
|---|---|---|
| Queue messages | On the production broker, add a **shadow queue** per exchange, bound with the same `<NAME>_ROUTE` key and capped with `x-max-length: 50` and `x-message-ttl: 3600000`. A direct exchange copies each message to every matching queue, so the engine is not affected. Export with `rabbitmqadmin get queue=<shadow> count=50 ackmode=ack_requeue_false`, then delete the shadow queue. | Needs the engine owners' approval because it adds a binding on prod. **Never** use "Get messages" on the real queues: it changes ordering and redelivery flags. |
| Broker topology | Management UI: Overview → Export definitions (JSON). | Remove the `users` and `permissions` sections before sharing. |
| Gateway requests | v3 already logs them: search the info logs for `Bulk Saf Request::` (6D body), `[http…/mno_apps/outgoing.php?…]Response:` and `SendGetRequest::`. | The logs don't include the bearer token, but check anyway. |
| Gateway responses | The same log lines (`Saf Response::`, `Response:`). | Collect a success and every distinct failure seen in the last 30 days. |
| DLR callbacks | v3 info logs: `Redstring Request:`, `kannelDLR {}` and `kannelBulkDLR {}`. For 6D DLRs: the request log of `mno_sys/dlr.php` (owned outside v3). | Get at least one of each Kannel type (1, 2, 4, 8, 16) and the 6D delivered, failed and expired cases. |
| SMPP submissions | v3 logs for `SmppController`. | |
| Daraja | The Daraja **sandbox**: STK success, STK cancelled (1032), STK timeout (1037), C2B validation and confirmation, B2C success, B2C failure and B2C timeout. | Use your own sandbox app; never production. |

Aim for 3 to 5 examples per file, including at least one with a long or Unicode message (2+ pages, UCS-2).

## Anonymisation rules (mandatory)

Run `python3 -I tools/anonymise.py <capture> <out>` and then read the output yourself.

| Data | Rule |
|---|---|
| Phone numbers | Reserved range `254700000001` to `254700000099`, mapped consistently within a file |
| Message text | Same length and same character set: letters become x/X and digits become 0; spaces, punctuation, emoji and non-Latin characters are kept, so the encoding and page count don't change |
| Credentials (password, token, username, apiKey and similar) | `X` repeated to the original length |
| Person names (Daraja `FirstName`, `ReceiverPartyPublicName` and similar) | `TEST` padded with X to the original length |
| Client callback URLs | Replace the host with `client.example.test` and keep the path shape |
| Kept as-is | Correlators, campaign and transaction IDs, status codes, timestamps, sender IDs (they are public brands; replace them with `TESTSENDER` if the client asks) |

Never commit a capture that hasn't been through these rules (CLAUDE.md: no secrets or real numbers in code, tests or logs).
