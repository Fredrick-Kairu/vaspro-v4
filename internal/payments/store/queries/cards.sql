-- Card payments (task 9.7b-1, data model §7).

-- name: CreateCardIntent :one
INSERT INTO payments.payment_intents (id, tenant_id, purpose, rail_account_id, method, amount_minor, currency,
  account_reference, invoice_id, credits, idempotency_key, expires_at, created_at,
  card_provider, fee_minor, save_card, requested_by, card_payment_method_id)
VALUES ($1, $2, $3, $4, 'card', $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17)
RETURNING *;

-- MarkCardIntentPending records the provider's reference once its page
-- or charge exists; only a created intent moves.
-- name: MarkCardIntentPending :execrows
UPDATE payments.payment_intents SET status = 'pending', provider_reference = $2
WHERE id = $1 AND status = 'created';

-- GetCardIntentByReference finds the intent a provider's notification
-- is about, across tenants (payments_system).
-- name: GetCardIntentByReference :one
SELECT * FROM payments.payment_intents WHERE card_provider = $1 AND provider_reference = $2;

-- name: InsertCardPaymentMethod :one
INSERT INTO payments.card_payment_methods (id, tenant_id, environment, provider, token_ciphertext, kms_key_id,
  brand, last4, exp_month, exp_year, first_intent_id, consented_by, consented_at, payer_email, status)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, 'active')
ON CONFLICT (first_intent_id) DO NOTHING
RETURNING *;

-- name: ListCardPaymentMethods :many
-- The account's cards, newest first; removed ones aren't shown.
SELECT * FROM payments.card_payment_methods WHERE status <> 'removed' ORDER BY created_at DESC, id DESC;

-- name: GetCardPaymentMethod :one
SELECT * FROM payments.card_payment_methods WHERE id = $1;

-- name: RemoveCardPaymentMethod :one
UPDATE payments.card_payment_methods SET status = 'removed', removed_at = $2
WHERE id = $1 AND status <> 'removed'
RETURNING *;
