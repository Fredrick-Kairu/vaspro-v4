# Authentication

VASPRO has two kinds of caller, and every operation in the [reference](../reference.html) says which it takes.

| Caller | Credential | Used for |
|---|---|---|
| **An API client** | An access token from `POST /v1/oauth/token` | Your systems: sending SMS, campaigns, top-ups and checkout links |
| **A dashboard user** | A session from signing in to the portal | The portal: API keys, webhooks, wallets, limits and the account |

Operations in the reference's "Account and portal" section take a dashboard session only. An API client's token is refused there.

## API clients

Create one in the portal under **API keys**. Each client has:
- **an environment**, sandbox or live, fixed when it's created. A sandbox client's calls run in the [sandbox](sandbox.md); a live client's run live. The address and your code are the same for both;
- **scopes**: what it may do. A client has only the scopes it was created with;
- optionally **an IP allowlist** (addresses or CIDR ranges it may call from) and **an expiry**.

| Scope | Allows |
|---|---|
| `sms:send` | Sending messages, batches and campaigns, and recipient uploads |
| `sms:read` | Reading messages, timelines and campaigns |
| `payments:topup` | Top-ups by M-Pesa STK push, and reading them. Never granted by default |
| `payments:checkout` | Checkout links. Never granted by default |

A call needing a scope the token lacks is `AUTH-4014`; one from an address outside the allowlist is `AUTH-4015`.

### Getting a token

```sh
curl -s https://<gateway>/v1/oauth/token \
  -d grant_type=client_credentials \
  -d client_id="$CLIENT_ID" \
  -d client_secret="$CLIENT_SECRET" \
  -d scope="sms:send"
```

This is standard OAuth 2.0 client credentials (RFC 6749), so any OAuth library works. Leave out `scope` to get every scope the client has. The token lasts **an hour**: cache it, and fetch a new one shortly before it expires rather than one per call. Send it as `Authorization: Bearer <token>`.

The token names its account. In paths like `/v1/messaging/tenants/{tenantId}/...`, `tenantId` must be that account (`VAL-4003` otherwise).

### Rotating and revoking

- **Rotating** gives the client a second secret. The old one keeps working for **7 days**, so you can roll the new one out without downtime; then revoke the old one. A client has at most two secrets.
- **Revoking** a secret or the whole client stops new tokens at once. A token already issued works until it expires, at most an hour.
- Creating a client or a secret needs a fresh step-up in the portal (a code from your authenticator app or your email).

Secrets are shown once and stored hashed. If you lose one, rotate.

## The API explorer

The portal's API explorer runs calls as one of your **sandbox** clients without ever showing it the client's secret. It asks for a token for your session (`POST /v1/auth/explorer-tokens`):
- the token is the client's own: its scopes (or fewer), IP allowlist, limits, sandbox cap and wallet;
- it lasts an hour, and ends at once if you sign out or lose access to the account;
- live clients can't be used (`AUTH-4016`);
- a message sent from the explorer records you as its `explorer_user_id`.

## Dashboard sessions

The portal signs users in with a password and a second factor, a passkey, or Google. Sessions aren't meant for your systems: use an API client.
