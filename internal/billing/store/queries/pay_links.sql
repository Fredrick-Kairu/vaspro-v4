-- name: CreatePayLink :one
-- One active link per invoice (pay_links_one_active): revoke the old first.
INSERT INTO billing.pay_links (id, invoice_id, tenant_id, token_hash, status, expires_at, created_at)
VALUES ($1, $2, $3, $4, 'active', $5, $6)
RETURNING *;

-- name: RevokeActivePayLinks :exec
UPDATE billing.pay_links SET status = 'revoked' WHERE invoice_id = $1 AND status = 'active';

-- name: MarkPayLinksUsed :exec
-- The invoice is paid: its link has done its work.
UPDATE billing.pay_links SET status = 'used' WHERE invoice_id = $1 AND status = 'active';

-- FindPayLink finds a link by its token's hash across clients, as
-- billing_system (the page has no login).
-- name: FindPayLink :one
SELECT * FROM billing.pay_links WHERE token_hash = $1;

-- name: StampPayLinkOpened :exec
-- As billing_system: when the page last read it.
UPDATE billing.pay_links SET last_opened_at = $2 WHERE id = $1;
