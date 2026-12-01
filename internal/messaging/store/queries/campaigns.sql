-- name: CreateCampaign :one
INSERT INTO messaging.campaigns (id, tenant_id, name, status, audience_type, audience_id, sender_id, text,
  purpose, outside_window, on_shortfall, pace, encoding, segments, scheduled_at, created_by, api_client_id, environment)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18)
RETURNING *;

-- name: GetCampaign :one
SELECT * FROM messaging.campaigns WHERE id = $1;

-- name: GetCampaignForUpdate :one
-- A campaign's runner, or a cancellation, holds the row while it moves it.
SELECT * FROM messaging.campaigns WHERE id = $1 FOR UPDATE;

-- name: ListCampaigns :many
-- Newest first, after the cursor's (created_at, id). RLS keeps it to the
-- tenant.
SELECT * FROM messaging.campaigns
WHERE (sqlc.narg(status)::text IS NULL OR status = sqlc.narg(status))
  AND (sqlc.narg(environment)::text IS NULL OR environment = sqlc.narg(environment))
  AND (sqlc.narg(before_created_at)::timestamptz IS NULL
       OR (created_at, id) < (sqlc.narg(before_created_at), sqlc.narg(before_id)::uuid))
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(page_size);

-- name: ListDueCampaigns :many
-- As messaging_system (task 7.11): campaigns whose time has come, to
-- check up front or to expand further, oldest first. Each is then taken
-- under its own advisory lock.
SELECT id, tenant_id FROM messaging.campaigns
WHERE status IN ('scheduled', 'expanding')
  AND coalesce(next_batch_at, scheduled_at) <= sqlc.arg(now)::timestamptz
ORDER BY coalesce(next_batch_at, scheduled_at), id
LIMIT sqlc.arg(batch_size);

-- name: StartCampaign :exec
-- The up-front check passed: expand up to planned recipients.
UPDATE messaging.campaigns
SET status = 'expanding', started_at = sqlc.arg(at)::timestamptz, planned = sqlc.arg(planned), next_batch_at = NULL,
    updated_at = sqlc.arg(at), version = version + 1
WHERE id = sqlc.arg(id) AND status = 'scheduled';

-- name: FailCampaign :exec
-- Refused up front (or its audience is gone): nothing was sent.
UPDATE messaging.campaigns
SET status = 'failed', reason_code = sqlc.arg(reason_code), finished_at = sqlc.arg(at)::timestamptz,
    updated_at = sqlc.arg(at), version = version + 1
WHERE id = sqlc.arg(id) AND status IN ('scheduled', 'expanding');

-- name: RecordCampaignPage :exec
-- One expanded page: its counts and where the next page starts.
UPDATE messaging.campaigns
SET recipients = recipients + sqlc.arg(recipients), accepted = accepted + sqlc.arg(accepted),
    rejected = rejected + sqlc.arg(rejected), expand_cursor = sqlc.narg(cursor), next_batch_at = sqlc.narg(next_batch_at),
    updated_at = sqlc.arg(at), version = version + 1
WHERE id = sqlc.arg(id);

-- name: PauseCampaign :exec
-- Outside its send window: carry on at the next opening.
UPDATE messaging.campaigns
SET next_batch_at = sqlc.arg(next_batch_at)::timestamptz, updated_at = sqlc.arg(at), version = version + 1
WHERE id = sqlc.arg(id);

-- name: FinishExpanding :exec
-- Expansion ended: every recipient read, the planned number reached, or
-- stopped early with a reason (a hold or limit refused mid-way).
UPDATE messaging.campaigns
SET status = 'sending', expanded_at = sqlc.arg(at)::timestamptz, reason_code = sqlc.narg(reason_code),
    next_batch_at = NULL, updated_at = sqlc.arg(at), version = version + 1
WHERE id = sqlc.arg(id) AND status = 'expanding';

-- name: CancelCampaign :exec
UPDATE messaging.campaigns
SET status = 'cancelled', finished_at = sqlc.arg(at)::timestamptz, next_batch_at = NULL,
    updated_at = sqlc.arg(at), version = version + 1
WHERE id = sqlc.arg(id) AND status IN ('scheduled', 'expanding');

-- name: ListSendingCampaigns :many
-- As messaging_system: campaigns handed off whose messages may all be
-- final now.
SELECT id, tenant_id FROM messaging.campaigns WHERE status = 'sending'
ORDER BY updated_at, id
LIMIT sqlc.arg(batch_size)
FOR UPDATE SKIP LOCKED;

-- name: CampaignOutcomes :one
-- As messaging_system: a campaign's messages by outcome.
SELECT count(*) FILTER (WHERE status = 'delivered')::int AS delivered,
       count(*) FILTER (WHERE status = 'failed')::int AS failed,
       count(*) FILTER (WHERE status = 'expired')::int AS expired,
       count(*) FILTER (WHERE status IN ('accepted', 'queued', 'sent'))::int AS open
FROM messaging.messages WHERE campaign_id = sqlc.arg(campaign_id);

-- name: RecordCampaignOutcomes :exec
-- As messaging_system: the counts, and completed once nothing is open.
UPDATE messaging.campaigns
SET delivered = sqlc.arg(delivered), failed = sqlc.arg(failed), expired = sqlc.arg(expired),
    status = CASE WHEN sqlc.arg(complete)::boolean THEN 'completed' ELSE status END,
    finished_at = CASE WHEN sqlc.arg(complete)::boolean THEN sqlc.arg(at)::timestamptz ELSE finished_at END,
    updated_at = sqlc.arg(at), version = version + 1
WHERE id = sqlc.arg(id) AND status = 'sending';

-- name: ExistingCampaignRecipients :many
-- Which of a page's recipients the campaign already has (a file that
-- names a number twice).
SELECT recipient_hash FROM messaging.messages
WHERE campaign_id = sqlc.arg(campaign_id) AND recipient_hash = ANY(sqlc.arg(hashes)::bytea[]);

-- name: InsertCampaignMessages :many
-- One page's messages in one statement; a recipient already in the
-- campaign is skipped. The correlators come from the sequence.
INSERT INTO messaging.messages (id, tenant_id, campaign_id, batch_id, recipient, recipient_hash, network,
  sender_id, text, purpose, encoding, segments, tokens, status, reason_code, billable, final_at, expires_at,
  created_at, updated_at, environment)
SELECT r.id, sqlc.arg(tenant_id), sqlc.arg(campaign_id), r.batch_id, r.recipient, decode(r.recipient_hash, 'hex'),
       r.network, sqlc.arg(sender_id), sqlc.arg(text), sqlc.arg(purpose), sqlc.arg(encoding), sqlc.arg(segments),
       r.tokens, r.status, r.reason_code,
       CASE WHEN r.status = 'rejected' THEN false END,
       CASE WHEN r.status = 'rejected' THEN sqlc.arg(at)::timestamptz END,
       CASE WHEN r.status = 'accepted' THEN sqlc.arg(expires_at)::timestamptz END,
       sqlc.arg(at)::timestamptz, sqlc.arg(at)::timestamptz, sqlc.arg(environment)
FROM jsonb_to_recordset(sqlc.arg(rows)::jsonb) AS r(id uuid, batch_id uuid, recipient text, recipient_hash text,
  network text, tokens numeric, status messaging.message_status, reason_code text)
ON CONFLICT (campaign_id, recipient_hash) WHERE campaign_id IS NOT NULL DO NOTHING
RETURNING id;

-- name: ClaimHeldBatches :many
-- As messaging_system (task 7.11): campaigns' batches of one environment
-- waiting to be handed off (live to the engine, sandbox to the simulator;
-- 7.13), oldest first, locked until the outcome is recorded.
SELECT b.id, b.tenant_id, b.campaign_id, b.handoff_attempts, c.engine_id
FROM messaging.handoff_batches b JOIN messaging.campaigns c ON c.id = b.campaign_id
WHERE b.status = 'held' AND c.environment = sqlc.arg(environment)
ORDER BY b.created_at, b.id
LIMIT sqlc.arg(batch_size)
FOR UPDATE OF b SKIP LOCKED;

-- name: ListBatchMessages :many
-- As messaging_system: a batch's messages still to hand off.
SELECT id, correlator, recipient, network, sender_id, text, created_at
FROM messaging.messages
WHERE batch_id = sqlc.arg(batch_id) AND status = 'accepted' AND next_handoff_at IS NULL
ORDER BY correlator;

-- name: MarkBatchHandedOff :exec
UPDATE messaging.handoff_batches SET status = 'handed_off', handoff_attempts = sqlc.arg(attempt) WHERE id = sqlc.arg(id);

-- name: CountBatchAttempt :exec
UPDATE messaging.handoff_batches SET handoff_attempts = sqlc.arg(attempt) WHERE id = sqlc.arg(id);

-- name: MarkBatchFailed :exec
UPDATE messaging.handoff_batches SET status = 'failed', handoff_attempts = sqlc.arg(attempt) WHERE id = sqlc.arg(id);

-- name: SendBatchMessages :many
-- The broker confirmed the batch. A report that came first keeps its
-- status.
UPDATE messaging.messages
SET status = 'sent', sent_at = coalesce(sent_at, sqlc.arg(at)::timestamptz), handoff_attempts = sqlc.arg(attempt),
    updated_at = sqlc.arg(at), version = version + 1
WHERE batch_id = sqlc.arg(batch_id) AND status = 'accepted' AND next_handoff_at IS NULL
RETURNING id;

-- name: FailBatchMessages :many
-- The batch's last attempt failed: not billable; the batch's hold is
-- settled when every message under it is final.
UPDATE messaging.messages
SET status = 'failed', reason_code = sqlc.arg(reason_code), billable = false, final_at = sqlc.arg(at)::timestamptz,
    handoff_attempts = sqlc.arg(attempt), updated_at = sqlc.arg(at), version = version + 1
WHERE batch_id = sqlc.arg(batch_id) AND status = 'accepted' AND next_handoff_at IS NULL
RETURNING id;

-- name: ListSettleableBatches :many
-- As messaging_system: batches handed off (or failed) whose messages are
-- all final, locked, with what they owe: the billable messages' tokens
-- and count.
WITH due AS (
  SELECT b.id, b.tenant_id, b.created_at,
         (SELECT c.environment FROM messaging.campaigns c WHERE c.id = b.campaign_id) AS environment
  FROM messaging.handoff_batches b
  WHERE b.status IN ('handed_off', 'failed')
    AND NOT EXISTS (SELECT 1 FROM messaging.messages o WHERE o.batch_id = b.id AND o.status IN ('accepted', 'queued', 'sent'))
  ORDER BY b.created_at, b.id
  LIMIT sqlc.arg(batch_size)
  FOR UPDATE SKIP LOCKED
)
SELECT due.id, due.tenant_id, due.environment::text AS environment,
       coalesce(sum(m.tokens) FILTER (WHERE m.billable), 0)::numeric AS tokens,
       count(m.id) FILTER (WHERE m.billable)::bigint AS events
FROM due LEFT JOIN messaging.messages m ON m.batch_id = due.id
GROUP BY due.id, due.tenant_id, due.created_at, due.environment
ORDER BY due.created_at, due.id;

-- name: MarkBatchSettled :exec
UPDATE messaging.handoff_batches SET status = 'settled', settled_at = sqlc.arg(at)::timestamptz WHERE id = sqlc.arg(id);

-- name: MarkBatchMessagesSettled :exec
UPDATE messaging.messages SET hold_settled_at = sqlc.arg(at)::timestamptz
WHERE batch_id = sqlc.arg(batch_id) AND hold_settled_at IS NULL AND status IN ('delivered', 'failed', 'expired');

-- name: CreateHandoffBatch :one
INSERT INTO messaging.handoff_batches (id, tenant_id, campaign_id, messages, tokens, status)
VALUES ($1, $2, $3, $4, $5, $6)
RETURNING *;

-- name: GetHandoffBatch :one
SELECT * FROM messaging.handoff_batches WHERE id = $1;

-- name: CampaignForEvent :one
-- As messaging_system: a campaign's campaign.completed fields.
SELECT id, tenant_id, name, environment, planned, reason_code, recipients, accepted, rejected, delivered, failed, expired, finished_at
FROM messaging.campaigns WHERE id = sqlc.arg(id);
