-- Wallet alerts (task 11.7, data model §5).

-- name: GetWalletAlert :one
SELECT * FROM ledger.wallet_alerts WHERE account_id = $1;

-- name: SaveWalletAlert :exec
-- The wallet's alert as it now is; the caller holds the balance's lock.
INSERT INTO ledger.wallet_alerts
  (account_id, tenant_id, level_tokens, level_set_by, level_set_at, state, low_armed, last_low_at, last_empty_at)
VALUES (@account_id, @tenant_id, @level_tokens, @level_set_by, @level_set_at, @state, @low_armed, @last_low_at, @last_empty_at)
ON CONFLICT (account_id) DO UPDATE SET
  level_tokens = EXCLUDED.level_tokens, level_set_by = EXCLUDED.level_set_by, level_set_at = EXCLUDED.level_set_at,
  state = EXCLUDED.state, low_armed = EXCLUDED.low_armed,
  last_low_at = EXCLUDED.last_low_at, last_empty_at = EXCLUDED.last_empty_at;

-- name: ListWalletAlerts :many
-- The tenant's wallets' alerts, for its balances.
SELECT * FROM ledger.wallet_alerts;
