# OD-11 and OQ-60: what v3's code shows (15 Dec 2026)

Read from v3's API (`vaspro-api-v3-2`) and a client's USSD menu app (`madfun-ussd-apps`), copies the user placed in `v3code/` (git- and docker-ignored; they hold production credentials). Nothing here is confirmed by the engine or gateway owners yet: OD-11 and OQ-60 stay open until they are.

## OD-11: how MO reaches v3

**Intake.** `POST /v3/notify/create` (`NotifyController::indexAction`), a JSON body:

| Field | Use in v3 |
| --- | --- |
| `shortCode` | Digits kept; required. One code is refused outright. |
| `recipient` | The subscriber's number; required; its network is derived from the prefix (an unknown one is refused). |
| `message` | Trimmed, cleaned, upper-cased, cut to 699 characters. |
| `linkId` | The operator's link ID. Missing: v3 builds `<shortCode><recipient><dateReceived>`. Duplicates are refused on it (`inbox.link_id`). |
| `source` | Required (401 without it); its value isn't checked. |
| `dateReceived` | Optional; defaults to now. |
| `network`, `dialCode`, `udh` | Read; `network` is overwritten from the prefix. |
| `apiKey` | Read and masked in logs, **never checked**. The route has no IP allowlist either. |

The caller isn't in v3's code. The config's `mnoApps.incomingUrl` (an internal `mno_apps/index.php`) and `MO_SMSC` suggest the MNO apps gateway (or the engine) posts it. **To confirm with the engine owners:** who calls it, from which addresses, and with what `source` values.

**Routing** (`computeRoute`), in order:
1. The default shortcode (`defaultShortCode`) goes to the contact-list builder (keyword → client's list).
2. Otherwise the message is stored in `inbox` (with the client from `sender_id_setting` joined to `sender_id` on the code, `send_type_id` 1, 2 or 4), and a contact is built for the client.
3. Configured survey shortcodes run the survey flow.
4. A code with `auto_status = 1` replies with `auto_respond` (or a default) on the `VASPRO_MO` queue: `kmp_recipients`, `kmp_code`, `kmp_message`, `kmp_correlator`, `kmp_messageType: MO`, `kmp_network`, **`kmp_linkId`** (the reply window, 12.5), `kmp_dlrUrl`. Some codes charge the client per reply page.
5. Otherwise the message is forwarded to the client's `callbackUrl` (with its `authorization`); a failure or timeout goes on `VASPRO_FAILED_ACK` for a later retry. A handful of shortcodes are hardcoded to their own URLs and formats.

An unknown shortcode is created on the fly, assigned to a default client.

**What this suggests for OD-11** (for the user and the engine owners to decide): v4 takes MO on the same contract, `POST` with these fields, so the upstream only changes its URL, with real authentication added (a secret or source addresses, which v3 never had).

## OQ-60: what a client's USSD URL receives

The menu app is a client's own (it calls the client's API). It shows the VASPRO USSD gateway's request to a client URL, which v4's 11.2 adapter assumed was Africa's Talking's shape. **It isn't:**

| Field (form POST, or GET query) | Meaning |
| --- | --- |
| `sessionID` | The session |
| `MSISDN` | The subscriber's number |
| `input` | **Base64-encoded** on POST (plain on GET); **cumulative**, `*`-separated: the app takes the last segment |
| `accessPoint` | The code dialled |
| `networkID` | The network |
| `activityID` | Not used by the menu |
| `sessionState`, `expiryPeriod`, `expiryDate` | Read; not used by the menu |

**The response** is JSON, HTTP 200: `PAGE_STRING` (the screen), `MNO_RESPONSE_SESSION_STATE` (`CONTINUE` or `END`), `SERVICE_DESCRIPTION`, `SESSION_ID`, `MSISDN`.

The menu keeps its own session (Redis, keyed by number and session ID, TTL an hour by default). It doesn't check who called it. Navigation conventions in the menus: `50` main menu, `51` exit, `52` back.

**Still unknown, for the gateway's owners:** what the gateway receives from each operator, the values of `networkID` and `sessionState`, whether a timeout and a cancel are reported, characters per screen, the gateway's timeout and retries. VASPRO's default menu (`mnoApps.DefaultUssdMenu`, a separate `ussd_menu` app) isn't in these copies.

**For v4:** 11.2's provisional adapter and 11.5's client-URL format should move to this shape; that's a task of its own (it changes `test/contract/v3/ussd`'s fixtures from `assumed`).

## Also confirmed

- **OTP and transactional SMS** go on the plain `VASPRO_QUICK` queue (`QueueMessage`): `sms-id`, `MSISDN`, `message`, `correlator`, `short_code` (the default sender ID), `network_regex`, `gateway`, `type` (`TRANSACTIONAL` or `INTERNATIONAL`). v4's `HandOffQuick` publishes to that family.
- **Transactional email** (verification codes, notices) goes through Amazon SES's SMTP endpoint, implicit TLS on port 465, from `no-reply@vaspro.co` (`Mailer::SendEmailWithoutAttachments`). v4's services now send the same way through `internal/platform/mail`.
