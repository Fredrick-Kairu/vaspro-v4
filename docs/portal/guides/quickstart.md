# Quickstart: send an SMS and get its delivery report

In about ten minutes you'll send an SMS from the sandbox and receive its delivery report as a signed webhook. Nothing here costs real money or reaches a real phone: the sandbox answers every message from a scripted test number.

You'll need:
- a VASPRO account (sign up in the portal; the sandbox needs no verification);
- somewhere to receive webhooks: an https URL that reaches your machine, such as a tunnel to a local server.

## 1. Create a sandbox API client

In the portal, open **API keys** and create a client:
- **Environment:** sandbox.
- **Scopes:** `sms:send` and `sms:read`.

The portal shows the client's ID and secret **once**. Store the secret somewhere safe. A sandbox client can only ever reach the sandbox: it can't send a real SMS or move real money.

## 2. Add a sandbox webhook endpoint

In the portal, open **Webhooks** and add an endpoint:
- **URL:** your https URL.
- **Environment:** sandbox.
- **Events:** `message.delivered` and `message.failed` (or `*` for everything).

Store its signing secret (it starts `whsec_`). Before the endpoint receives anything, VASPRO checks it with a challenge: your endpoint must answer the challenge's `POST` with a 2xx and the same `challenge` value in a JSON body. Then press **Verify**. [Webhooks](webhooks.md) has the details and ready-made verification code.

## 3. Get an access token

Exchange the client's ID and secret for a token, which lasts an hour:

```sh
curl -s https://<gateway>/v1/oauth/token \
  -d grant_type=client_credentials \
  -d client_id="$CLIENT_ID" \
  -d client_secret="$CLIENT_SECRET"
```

The answer's `access_token` goes in the `Authorization` header of every call that follows. Fetch a new one when it expires.

## 4. Send an SMS

Send to `+254700000001`, a reserved test number that's always delivered. Your account's ID is in the portal under **Account**.

```sh
curl -s https://<gateway>/v1/messaging/tenants/$TENANT_ID/messages \
  -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -H "Idempotency-Key: $(uuidgen)" \
  -d '{"to": "+254700000001", "sender_id": "VASPRO", "text": "Hello from the sandbox", "purpose": "transactional", "client_ref": "quickstart-1"}'
```

The answer is `202 Accepted` with the message, `status: accepted`, its `id` (`msg_…`) and the tokens it will cost. The tokens come from your sandbox wallet, which is credited every month. The first send also buys tokens with that credit, and the message's `auto_buy` shows the purchase.

Sending the same `Idempotency-Key` again returns the same message rather than sending twice, so retry a failed request with its original key. See [Idempotency](idempotency.md).

## 5. Receive the delivery report

Within a few seconds your endpoint receives a `POST`:

```json
{
  "id": "0193b1d2-4e5f-7a60-8b71-c2d3e4f5a6f1",
  "type": "message.delivered",
  "version": 1,
  "tenant_id": "<your account>",
  "occurred_at": "2026-12-02T09:00:03Z",
  "data": {
    "tenant_id": "<your account>",
    "environment": "sandbox",
    "message_id": "msg_0193b1d2-4e5f-7a60-8b71-c2d3e4f5a601",
    "client_ref": "quickstart-1",
    "status": "delivered",
    "sender_id": "VASPRO",
    "segments": 1,
    "tokens": "1",
    "billable": true
  }
}
```

Before you trust it, check its `Vaspro-Webhook-Signature` with your endpoint's secret, as [Webhooks](webhooks.md) shows. Then answer with any 2xx. Use `Vaspro-Webhook-Id` to ignore a delivery you've already handled: a retry carries the same ID.

You can also read the message at any time:

```sh
curl -s https://<gateway>/v1/messaging/tenants/$TENANT_ID/messages/$MESSAGE_ID \
  -H "Authorization: Bearer $TOKEN"
```

Its `.../timeline` shows every step: accepted, handed off, sent and the delivery report.

## 6. Try the other outcomes

Each reserved number scripts an outcome, so you can test how your code handles failures:

| Number | What happens |
|---|---|
| `+254700000001`–`049` | delivered |
| `+254700000050`–`059` | failed, `DLR-7003` absent subscriber |
| `+254700000060`–`069` | failed, `DLR-7001` unknown number |
| `+254700000070`–`079` | refused by the operator, retried, then failed |
| `+254700000080`–`089` | delivered after a minute |
| `+254700000090`–`099` | no report: expired after 48 hours |

Any other number is refused in the sandbox (`VAL-4029`). The [sandbox guide](sandbox.md) has the rest: top-ups, the monthly credit and the daily cap.

## Next

- [Authentication](authentication.md): scopes, token lifetimes and IP allowlists.
- [Errors](errors.md): every code and what to do about it.
- [Going live](going-live.md): what changes when you swap to a live client. Your code doesn't.
