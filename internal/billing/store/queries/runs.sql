-- ClaimBillingRun starts a day's run. The replica that inserts the day's
-- row runs it; a row still running an hour after it started belongs to
-- a run that died and is taken over (3.8's pattern). Otherwise nothing
-- comes back (pgx.ErrNoRows) and this replica skips.
-- name: ClaimBillingRun :one
INSERT INTO billing.billing_runs (id, run_date, status, started_at)
VALUES (@id, @run_date, 'running', @started_at)
ON CONFLICT (run_date) DO UPDATE SET started_at = excluded.started_at
WHERE billing.billing_runs.status = 'running'
  AND billing.billing_runs.started_at < excluded.started_at - interval '1 hour'
RETURNING *;

-- FinishBillingRun: only the run that claimed it (same started_at)
-- finishes it, once; a run taken over finds nothing.
-- name: FinishBillingRun :one
UPDATE billing.billing_runs
SET status = @status, invoices_created = @invoices_created, errors = @errors, finished_at = @finished_at
WHERE id = @id AND started_at = @started_at AND status = 'running'
RETURNING *;

-- name: GetBillingRun :one
SELECT * FROM billing.billing_runs WHERE run_date = $1;

-- SeedNumberSeries adds a country's series from its pack, starting at 1;
-- an existing series keeps its next value and takes the pack's prefix.
-- name: SeedNumberSeries :exec
INSERT INTO billing.number_series (country_code, doc_type, prefix, next_value)
VALUES ($1, $2, $3, 1)
ON CONFLICT (country_code, doc_type) DO UPDATE SET prefix = EXCLUDED.prefix;
