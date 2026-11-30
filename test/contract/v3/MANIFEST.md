# Manifest: v3 contract samples

Status values: `derived-from-code` (built by reading the v3 zip), `from-public-docs` (Daraja documentation shape), `MISSING` (needs a capture), `captured (date, who)`.
Code references are in `vaspro-api-v3-2/app/`. See `docs/decisions/OD-10-v3-engine-contract-findings.md` for the details.

| File | Status | Source in v3 | What to check when capturing |
|---|---|---|---|
| queues/amqp-topology.json | derived-from-code | utils/Queue.php 28–80; config/enviroment.php 540–660 | Whether the `<NAME>_ROUTE` bindings exist; any queue arguments |
| queues/vaspro_quick.message.json | derived-from-code | MessagingController.php 2981–2995 | Whether `outbox_id` and `campaign_id` are strings or ints; `dlr_url` when empty |
| queues/vaspro_outbox_api.message.json | derived-from-code | MessagingController.php 2057–2215, 2373 | Top-level object with `campaignId` plus `"0"`, `"1"`… keys |
| queues/vaspro_bulk_compose.message.json | derived-from-code | MessagingController.php 644–654 | v4 will **not** publish this; kept for reference only |
| queues/vaspro_nested.message.json | derived-from-code | MessagingController.php 4859–4867 and the message_data build above it | `{and}` and `\n` substitutions; the `valid:false` items |
| queues/vaspro_outboxtest.message.json | derived-from-code | MessagingController.php 5143–5185, 5315–5367 | Types of `network_regex` and `kmp_message_cost` |
| queues/vaspro_outboxtest.message.with-gaps.json | derived-from-code | same (`unset()` leaves gaps) | Confirm the object form appears when invalid numbers are present |
| queues/vaspro_dlr.message.json | derived-from-code | helpers/MqSendSms.php 1205–1220 | Unreachable path in this zip; check whether anything still publishes it |
| gateways/safaricom_6d_bulksms.request.json | derived-from-code | helpers/MqSendSms.php 465–633 | `packageId` type; the variable-length `timeStamp` |
| gateways/safaricom_6d_bulksms.request.portal-batch.json | derived-from-code | MessagingController.php 2268–2290 (`PRTAL#` + campaignId) | Only when the API caller passes `enqueue=1` |
| gateways/safaricom_6d_bulksms.response.success.json | derived-from-code | MqSendSms.php 605–616 (status, statusCode SC0000) | The full real response body and the failure bodies |
| gateways/mno_apps_outgoing.request.query.txt | derived-from-code | MqSendSms.php 845–860 | The real `smsc` values per network |
| gateways/mno_apps_outgoing.airtel.request.query.txt | derived-from-code | MqSendSms.php 805–815 | `VasproDlrUrl` target (blank in the zip config) |
| dlr/v3_callback_create.delivered.query.txt | derived-from-code | RedStringController.php 803–983; dlr_url template MqSendSms.php 857 | How mno_apps appends `message_id` |
| dlr/v3_callback_create.rejected.query.txt | derived-from-code | same | The real `dlrvalue` text for NACKs |
| dlr/v3_callback_create.failed-type2.query.txt | derived-from-code | same | Negative test: v3 records this as delivered (bug) |
| dlr/kannel_dlr.delivered.query.txt | derived-from-code | MessagingReportController.php 282–358 | The `dlrvalue` layout (v3 takes item [7] of a space split) |
| dlr/expected-status-mapping.json | derived-from-code + v4 target | as above | Not a capture: the v4 mapping table |
| dlr/safaricom_6d_dlr.MISSING.json | **MISSING** | not in v3 (goes to `mno_sys/dlr.php`) | **Highest priority capture** |
| smpp/smpp_api_create.request.form.txt | derived-from-code | SmppController.php 21–41, 268–354 | Form vs JSON body; the real `smsc` and `usr` values |
| daraja/stk_callback.success.json | from-public-docs | n/a (v3 sends STK callbacks to the client) | Capture from the sandbox |
| daraja/stk_callback.cancelled.json | from-public-docs | n/a | Capture from the sandbox; also add a timeout (1037) |
| daraja/c2b_confirmation.json | from-public-docs | n/a | Capture from the sandbox |
| daraja/c2b_validation.json | from-public-docs | n/a | Capture from the sandbox |
| daraja/b2c_result.success.json | from-public-docs | n/a | Capture from the sandbox; the ResultParameter list varies |
| daraja/b2c_result.failed.json | from-public-docs | n/a | Capture from the sandbox; add the queue-timeout body |
| daraja/v3-forwarded/c2b_forwarded.json | derived-from-code | PaymentsController.php 2827–2870 | Only needed if v4 must accept forwarded C2B during migration |
| daraja/v3-forwarded/b2c_normalised.json | derived-from-code | BulkPaymentsController.php 26–133 | Same as above |
