# Developer portal: the handoff to the frontend team

Phase 8 built the backend for the developer portal; the screens are yours (OQ-34). This is what each screen calls, what it must show, and what it must never do. The reference is the public spec (`docs/portal/openapi.public_gen.yaml`, rendered on the developer site); this page says how the pieces fit.

## Calling the API

- **The client:** `make gen-ts` builds `@vaspro/portal-client` in `dist/ts`: the public spec's types and `createVasproClient(baseUrl, token)` over openapi-fetch. Every path, parameter and answer is typed; regenerate it whenever the spec changes (CI uploads it with the SDKs).
- **Signing in is not in the public spec.** Sign-up, sign-in, MFA, passkeys, Google and sessions are the dashboard's (track F1) and live in `docs/api/identity.yaml`. Generate their types from that file too (`openapi-typescript docs/api/identity.yaml`) if the portal shares the dashboard's sign-in.
- **The token:** portal operations take the dashboard session's token (`Authorization: Bearer sess_…`). The explorer's calls take the explorer token instead (below).
- **The selected account:** a session works in one account, chosen with `selectSessionTenant`. Paths carry the account's ID; it must be the selected one.
- **Every write** takes an `Idempotency-Key` header: a fresh UUID per user action, **reused when retrying that action**, so a retry never does it twice.
- **Errors** are `application/problem+json` with a `code` (`VAL-4003`, `AUTH-4012` …) and a `detail`. Show the detail; link the code to its page on the developer site (`/errors/<code>.html`). Never guess from the HTTP status alone.
  - `AUTH-4012`: a fresh step-up is needed. Run the step-up flow (`createStepUpTotpVerification`, or `createStepUpEmail` then `createStepUpEmailConfirmation`) and retry the same request with the same key.
  - `AUTH-4024`: the user's role lacks the permission. Hide or disable what they can't do (the role is in `listMyMemberships`).
  - `RATE-4290`: wait for `Retry-After` seconds.
- **CORS:** the gateway answers the portal's origins only, as configured (`GATEWAY_CORS_ORIGINS`); tell the platform team every origin the portal is served from (staging, production, local). No cookies: the token is a header. A page can read `Retry-After`, `Deprecation`, `Sunset` and `Location`.
- **Money** is minor units with a currency code. Never use floats to show or compute it.

## Everywhere: the deprecation banner

`listNotices` (`GET /v1/notices`) answers the API's active deprecations, soonest sunset first. Show a dismissible banner while it's not empty, with each notice's operation, its sunset date and its replacement. A response with `Deprecation` and `Sunset` headers means a call used something deprecated: the same banner applies.

## Sandbox keys

The API clients a developer integrates with, starting in the sandbox.

| Calls | |
|---|---|
| `listApiClients`, `getApiClient` | Needs credentials:read. |
| `createApiClient` | `environment: sandbox` by default on this screen. Needs credentials:manage **and a fresh step-up** (AUTH-4012). |
| `createApiClientSecret` | Rotation: a second secret; the first keeps working for 7 days. At most two at once (VAL-4000 asks to revoke one). |
| `revokeApiClientSecret`, `revokeApiClient` | |

- **The secret is shown once,** in the creation's or rotation's answer (`secret.secret`, `secret`). Show it with a copy button and a warning that it won't be shown again. **A retry with the same Idempotency-Key answers `null` there**: say the secret was already shown, never an empty box.
- Scopes: offer the API-key scopes only (`sms:send`, `sms:read`, `payments:topup`, `payments:checkout`); top-ups and checkout links are never granted by default.
- **A live client** is created from the go-live checklist, not here, and refused until it's complete (AUTH-4027).

## The API explorer

Runs a public API-key operation as one of the account's **sandbox** clients, from the browser, without ever seeing that client's secret.

1. The user picks a sandbox client. `createExplorerToken` with its `client_id` (and optionally fewer `scope`s) answers an access token for **one hour**. It needs credentials:read. A live client is AUTH-4016: offer sandbox clients only.
2. Call the operation with that token: `createVasproClient(baseUrl, () => explorerToken)`.
3. **The token dies with the session**: if the user signs out, loses access or loses credentials:read, the next call is AUTH-4010. Mint a new one when that happens or the hour runs out; never store it beyond the page.
4. Each write needs its own `Idempotency-Key`: generate one per run, and show it so the user can retry with it.

What the screen must show:
- **A sandbox banner**: "Runs in the sandbox as <client name>. Nothing here reaches a real phone or moves real money."
- **The request as sent** (method, path, headers with the token masked, body) and **the answer** (status, headers, body), with the problem's code linked.
- **A message sent from the explorer** has `explorer_user_id` (the user who sent it); show "sent from the explorer by you" on it.
- **What the sandbox does with each input**: the tables below, beside the relevant operations.

### Reserved numbers (SMS)

Only these numbers work in the sandbox; any other is VAL-4029.

| Number | Outcome |
|---|---|
| `+254700000001`–`049` | delivered |
| `+254700000050`–`059` | failed, `DLR-7003` absent subscriber |
| `+254700000060`–`069` | failed, `DLR-7001` unknown number |
| `+254700000070`–`079` | refused by the operator, retried, then failed `DLR-7099` |
| `+254700000080`–`089` | delivered after a minute |
| `+254700000090`–`099` | no report: expired `DLR-7010` at 48 hours |

The sandbox allows 1,000 messages a day per account (LIM-4501).

### Top-ups and checkout (the amount's last digit)

The payer must be a reserved number too. The amount is whole shillings.

| Last digit | Outcome |
|---|---|
| 0, 6, 7, 8, 9 | paid, the sandbox wallet credited |
| 1 | failed, `PAY-6505` insufficient funds |
| 2 | no answer: expires `PAY-6508` |
| 3 | failed, `PAY-6503` cancelled by the payer |
| 4 | failed, `PAY-6506` wrong PIN |
| 5 | failed, `PAY-6504` the payer didn't respond |

(The tables come from `packs/ke/sandbox.yaml`; keep them in step with it.)

## The sandbox wallet

| Calls | |
|---|---|
| `listBalances` | Both environments' wallets. |
| `getStatement` | A wallet's lines with the balance after each, paged. |
| `listTenantTokenPrices`, `quoteTokenPurchase`, `createTokenPurchase` | Buying tokens with the wallet's money. |
| `listTenantAutoBuyRules`, `setTenantAutoBuyRule` | |

- **Sandbox money is currency `XTS`. Never show "XTS":** show **"KES (test)"** with a **sandbox badge**, and keep sandbox and live wallets visibly apart (never one total).
- **The monthly credit:** every account gets KES (test) 1,000.00 at the start of each month in its time zone, topped up to that level, never added to it. `listBalances` answers `sandbox_credit_resets_at`: show "Resets to 1,000.00 on <date>".
- **Auto-buy:** a sandbox wallet starts with a rule (buy 1,000 tokens when under 100); **live wallets have none unless the user sets one**. A message whose send bought tokens carries `auto_buy` (tokens, cost) and a `balances` link: show "bought 1,000 tokens for 800.00 KES (test)" on it, never silently.
- Sandbox money can't be moved to live, converted, withdrawn or carried over; there's nothing to build for that.

### Wallet alerts and the top-up page (task 11.7)

- **Each service wallet's `alert`** on `listBalances` is `none`, `low_balance` (its tokens fell below its level: a few days of recent use left) or `empty` (a request needing tokens was refused, or none are left). Show a **banner** for the wallet while it isn't `none`, with a **Top up** button. `low_balance_level` is the level, when one is set.
- **The top-up page:** billing's low-balance and empty emails link to **`/billing/top-up?service=<code>`** on the dashboard (e.g. `?service=ussd`). Build that route: the wallet's balance, a quote and purchase for that service (`quoteTokenPurchase`, `createTokenPurchase`), the main wallet's balance with a link to top it up (`getTopupDetails`), and the auto-buy rule for that service (`setTenantAutoBuyRule`).
- **USSD setup:** `getUssdStatus` answers the USSD wallet's alert, tokens and level, the last 7 days' average daily tokens, and `auto_buy`. When `auto_buy` is false, **offer an auto-buy rule** during USSD setup (a suggestion: buy 7 days' worth when under the level). Every live USSD session is charged the network's per-session rate; an empty wallet ends sessions at once with the app's unavailable message.

## The USSD simulator (task 11.8)

A handset on the page, where a client tries a USSD service before callers dial it. The backend runs it; the page only shows its screens and sends what's typed.

| Calls | |
|---|---|
| `startUssdSimulation` | Dial a sandbox code (`code`, e.g. `*999*12#`) or open an app (`app_id`); `version` `published` (default) or `draft`; `phone_number` (a reserved test number, default `+254700000001`); `network`. Answers the first screen (201). |
| `sendUssdSimulationInput` | What the user typed (`text`); the next screen. |
| `cancelUssdSimulation` | The handset's cancel. |

- **The handset:** a phone frame with the `screen` text (keep its line breaks; 182 characters at most for GSM-7), an input box and a keypad when `continue` is true, **Send** and **Cancel**. When `continue` is false the session has ended: show the last screen, `ended_reason` in small text ("Ended: app_end"), and a **Dial again** button.
- **Which version ran:** show `version` on every screen ("Draft" or "Published v3"); for a menu app being edited, a toggle between the draft and the published version (the builder's natural "Test" button runs the draft).
- **Preview (a live menu):** `preview` true. Show a **Preview** badge and "Nothing is called and nothing is recorded" under the handset. At an `api_call` node the screen lists the node's branches; also render `choices` as buttons (`input` → `branch`), each sending its `input`. Screens starting `[preview]` are the backend's placeholders for a forward or a node that isn't available yet: show them as such (grey, italic).
- **Sandbox runs:** a sandbox app is run for real: its URL is called (the request log is the client's own server's). It's never charged.
- **Pickers:** the app or the sandbox code (from `listUssdApps`, `listUssdCodes` with `environment=sandbox`), the number (the reserved block, +254700000001 to +254700000099), the network (SAFARICOM, AIRTEL_KE, TELKOM_KE).
- **Limits:** 200 sessions a day per account (previews included) answer **LIM-4507**: "You've used today's simulator sessions; they reset at midnight". 60 steps a minute answer **RATE-4290** with `Retry-After`: disable Send for that many seconds with a countdown.
- **Who:** users with `ussd:manage` (Admin, Developer); a sandbox API key can call the same operations.

## The webhook inspector

Endpoints and every delivery to them, updating as they happen.

| Calls | |
|---|---|
| `listWebhookEndpoints`, `getWebhookEndpoint` | Each endpoint is `live` or `sandbox`, fixed when created. |
| `createWebhookEndpoint` | Needs a fresh step-up. Shows the `whsec_` secret **once** (null on a retry with the same key). |
| `verifyWebhookEndpoint` | The challenge: the endpoint must echo it. Pending until it passes; also re-enables a disabled endpoint. |
| `updateWebhookEndpoint` | A new URL needs a step-up and goes back to pending. |
| `rotateWebhookEndpointSecret` | The old secret keeps signing for 24 hours (`previous_valid_until`). |
| `disableWebhookEndpoint`, `deleteWebhookEndpoint`, `sendWebhookTestEvent` | |
| `listWebhookDeliveries`, `getWebhookDelivery`, `replayWebhookDelivery` | The log. |

**Live updates by polling** (OQ-41):
1. Load the first page (`listWebhookDeliveries`, with the user's filters, `environment=sandbox` by default on this screen). Keep its `changes_cursor`.
2. Every **2 to 5 seconds**, call it again with `changed_since=<the last changes_cursor>` (and the same filters, no `cursor`). It answers only the deliveries created or moved since, in the order they were written, and a new `changes_cursor`. **When `more` is true, call again at once.**
3. **Merge by delivery `id`, keeping the latest**: a delivery may come more than once.
4. Stop polling while the tab is hidden.

What each row shows: the event type and ID, the environment, the status (`pending`, `succeeded`, `dead` with its `dead_reason`), the attempts, and `last_attempt` (its outcome, HTTP status and duration); the next attempt's time while pending.

The detail (`getWebhookDelivery`): the exact body sent, and every attempt with the headers sent (the signature included, never the secret) and what came back. A body that isn't UTF-8 comes base64 (`response_body_encoding`). **An attempt's answer is cleared after 30 days** (`trimmed_at` set): say so rather than showing it empty. Deliveries are deleted 90 days after they finished.

**Replay** sends the same event ID and body again, signed afresh: say so, since receivers deduplicate by `Vaspro-Webhook-Id`.

Link each endpoint to the verification snippets (`docs/webhooks/verify/`, on the developer site's webhooks guide).

## The go-live checklist

`getGoLiveChecklist` (account:read) answers `complete`, four `items` in order with `done` and a `detail` (what it means, or what to do), and `notices`.

| Item | Done when | Link the user to |
|---|---|---|
| `kyc_tier` | the account is on Starter or above | verification (the dashboard's KYC screens) |
| `first_topup` | a live top-up by M-Pesa has been credited | top-up (`getTopupDetails` for the paybill and account number) |
| `sender_id` | always: VASPRO's shared sender ID, for now | nothing; say their own sender IDs come later |
| `callback_url` | a **live** webhook endpoint has passed its verification | the inspector's endpoints, environment live |

- Show the `notices` (today: live wallets have no auto-buy rule unless set).
- When `complete`, offer **"Create live credentials"**: `createApiClient` with `environment: live` (step-up). Before that it's AUTH-4027, whose detail names what's still to do; show it if the checklist changed in between.
- Refresh the checklist when the user comes back to it: it's worked out on every read.
- Live clients created before the checklist keep working; there's no override.

## What isn't in the backend yet

- Publishing the SDKs to package registries (their names are an open question, OQ-43).
- Client sender IDs (Phase 12).
- A staff view of any of this (the console, Phase 10).
