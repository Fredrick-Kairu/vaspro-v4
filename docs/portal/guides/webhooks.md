# Webhooks

VASPRO tells your systems what happened by `POST`ing events to your webhook endpoints: a message delivered, a top-up paid, tokens bought. Add endpoints in the portal under **Webhooks**.

## Endpoints

- **Each endpoint is live or sandbox**, fixed when it's added, and receives only events of its environment. Every event's `data.environment` says which it is.
- **It subscribes** to event types, or `*` for all of them.
- **It must be https** and reachable from the internet: private, loopback and cloud-metadata addresses are refused.
- **An account has at most 16 live and 16 sandbox endpoints.**
- **Before it receives anything it must pass a challenge:**
  1. VASPRO posts a signed `webhook.verification` event carrying a `challenge`.
  2. Your endpoint answers with a 2xx and the body `{"challenge": "<the same value>"}`.
  3. Then the endpoint is active.
  - Changing its URL needs the challenge again.

## Every delivery

A `POST` with a JSON body, the event:

```json
{"id": "…", "type": "message.delivered", "version": 1, "tenant_id": "…", "occurred_at": "…", "data": {"environment": "sandbox", "…": "…"}}
```

and three headers:

| Header | |
|---|---|
| `Vaspro-Webhook-Id` | The event's ID. Retries and replays keep it: use it to ignore one you've already handled. |
| `Vaspro-Webhook-Timestamp` | When this attempt was signed, in Unix seconds. |
| `Vaspro-Webhook-Signature` | `v1=` and the hex HMAC-SHA256 of the timestamp, a full stop and the body, keyed by the endpoint's secret. During a secret rotation it has two values, the new secret's first. |

## Verifying the signature

**Always verify before you trust a delivery.** Use the raw body bytes, the secret exactly as shown (`whsec_` and all), refuse a timestamp more than 5 minutes off, and compare in constant time. Ready-made, tested code, one file using only the standard library:

| Language | File |
|---|---|
| Go | `go/vasprowebhook/verify.go` |
| PHP | `php/VasproWebhook.php` |
| Node | `node/vaspro-webhook.js` |
| Python | `python/vaspro_webhook.py` |

They're in the site's [webhook verification downloads](../webhooks/verify/README.html), with a handler example in each.

## Answering and retries

- **Answer with any 2xx within 10 seconds**, then do slow work afterwards. Anything else is a failure: another status, a timeout, a refused connection or a redirect (redirects aren't followed).
- **A failed delivery is retried** after 30 seconds, 2 minutes, 10 minutes, 30 minutes, then 1, 3, 6, 12, 24 and 24 hours: 11 attempts over about 3 days. Then it's dead.
- **An endpoint that has failed for 72 hours is disabled**, its pending deliveries ended, and you're sent `webhook_endpoint.disabled` to your other endpoints. Passing the challenge again re-enables it.
- **Deliveries can arrive out of order and more than once.** Deduplicate by `Vaspro-Webhook-Id`, and use each event's `occurred_at` and the resource's own status rather than arrival order.

## The delivery log

The portal shows every delivery and every attempt with its request headers and your endpoint's answer, live or sandbox, updating as deliveries are made. You can **replay** a delivery (same ID and body, signed afresh) and send a **test event**. The same is in the reference's portal operations: poll `listWebhookDeliveries` with `changed_since` for what changed since your last look.

**Kept for:** an attempt's answer (its body and headers) 30 days; the delivery itself, with each attempt's status and timing, 90 days after it finished.

## Rotating the secret

Rotating gives the endpoint a new secret; the old one keeps signing too for 24 hours, so you can deploy the new one without missing a delivery. Accept either while you switch.
