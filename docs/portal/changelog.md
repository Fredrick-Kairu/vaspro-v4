# Changelog

Every change to VASPRO's public API, newest first. Additive changes stay in `/v1`; a breaking change needs a new version. Deprecations are listed with the date they stop working, and come with `Deprecation` and `Sunset` headers on every call. The rules are in [Versioning and deprecation](versioning.md).

Each entry is one of: **Added**, **Changed** (additive), **Fixed**, **Deprecated** (with its sunset) or **Removed**.

## 2026-12 — the sandbox and the developer portal

**Added**
- **The sandbox, for API clients.** A sandbox client's calls run against simulators, never the SMS engine or M-Pesa, and charge sandbox money (XTS, shown as "KES (test)") that's credited every month. Live money is never touched.
  - SMS go only to the reserved test numbers, each scripting its outcome and delivery report.
  - Top-ups and checkout links are scripted by the amount's last digit. See [the sandbox guide](guides/sandbox.md).
- **`environment` on every webhook event**, `live` or `sandbox`. Each webhook endpoint is live or sandbox, and receives only events of its environment.
- **Top-ups and checkout links for API clients**, with the `payments:topup` and `payments:checkout` scopes, which are never granted by default.
  - A live client's top-up must prompt a number on the account's payer allowlist, is at most KES 150,000, and is limited to 10 an hour per account (RATE-4290 with `Retry-After`).
- **The payer allowlist** in the portal (`listPayers`, `addPayer`, `removePayer`), and the `payer_allowlist.changed` event.
- **Auto-buy shown on messages:** a message whose hold bought tokens carries `auto_buy`, and every message has `links`.
- **`GET /v1/notices`:** active deprecation notices, for the portal's banner.
- **The API explorer's token** (`POST /v1/auth/explorer-tokens`): the portal runs calls as one of your sandbox clients for an hour, tied to your session, without the client's secret. A message sent from it has `explorer_user_id`.
- **CORS** at the gateway for the portal's own origins.
- **The delivery log by environment** (`environment` on every delivery and as a filter), each row's `last_attempt`, and **a change feed**: poll `listWebhookDeliveries` with `changed_since`.
- **The go-live checklist** (`getGoLiveChecklist`): the tier, a first live top-up, the sender ID and a verified live webhook endpoint. **Creating a live API client now needs it complete** (`AUTH-4027`); existing live clients keep working.
- **SDKs for Go, PHP, Node, Python and Java**, generated from the API-key operations, each with a token helper that fetches and renews the client's token; **a Postman collection** of every public operation; and **a typed TypeScript client** for the portal. Built from the spec with each release; package registries come later.
- **Retention of the delivery log:** an attempt's answer is cleared after 30 days (`trimmed_at`), and a finished delivery deleted after 90.
- **The public reference:** one spec, `openapi.public.yaml`, for every operation an API client or the portal calls.

**Changed**
- `PAY-6508` (no result from the rail) for a top-up never answered; `PAY-6504` now means only that the payer didn't respond.

## 2026-11 — SMS, campaigns, contacts and webhooks

**Added**
- Sending SMS one at a time or in batches of up to 1,000, campaigns to contact groups, segments or uploaded files, a message's timeline, the account's own limits, and the `message.*`, `campaign.completed` and `messaging_limit.crossed` events.
- Webhook endpoints with signed deliveries, retries, the delivery log, replays and test events.
- Top-ups by M-Pesa STK push and paybill, and hosted checkout links.
