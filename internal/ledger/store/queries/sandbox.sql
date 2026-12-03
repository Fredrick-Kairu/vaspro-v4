-- Sandbox credits (task 8.2b, data model §12, OQ-36).

-- name: SandboxCreditExists :one
SELECT EXISTS (SELECT 1 FROM ledger.sandbox_credits WHERE tenant_id = $1 AND month = $2);

-- name: InsertSandboxCredit :execrows
-- A month already credited (a concurrent request committed first) is
-- 0 rows: the caller carries on.
INSERT INTO ledger.sandbox_credits (tenant_id, month, amount_minor, transaction_id, created_at)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (tenant_id, month) DO NOTHING;

-- name: HasSandboxMainWallet :one
SELECT EXISTS (
  SELECT 1 FROM ledger.accounts WHERE tenant_id = $1 AND type = 'main_wallet' AND currency = 'XTS'
);
