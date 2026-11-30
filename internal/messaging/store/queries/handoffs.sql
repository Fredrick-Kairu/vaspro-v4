-- name: InsertHandoff :one
INSERT INTO messaging.handoffs (id, tenant_id, message_id, batch_id, queue, attempt, outcome, error)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
RETURNING *;

-- name: LogHandoff :exec
-- As messaging_system (task 7.8), which may write the log but never read
-- it, so nothing is returned. at is the app's clock, as a message's
-- statuses are, so a timeline orders them together (7.12).
INSERT INTO messaging.handoffs (id, tenant_id, message_id, batch_id, queue, attempt, outcome, error, at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9);

-- name: ListHandoffsForMessage :many
SELECT * FROM messaging.handoffs WHERE message_id = $1 ORDER BY attempt, at;

-- name: InsertDeliveryReport :one
-- As messaging_system (task 7.9). A repeat (same correlator, type and
-- dlrvalue) is skipped: pgx.ErrNoRows.
INSERT INTO messaging.delivery_reports (id, tenant_id, message_id, source, correlator, report_type, outcome,
  stat, err, reason_code, effect, value_hash, raw, received_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
ON CONFLICT (correlator, report_type, value_hash) DO NOTHING
RETURNING *;

-- name: ListDeliveryReportsForMessage :many
SELECT * FROM messaging.delivery_reports WHERE message_id = $1 ORDER BY received_at, id;

-- name: InsertUnmatchedReport :exec
-- As messaging_system: a report with no v4 message. A repeat is skipped.
INSERT INTO messaging.unmatched_reports (id, source, reason, correlator, report_type, stat, err, value_hash, raw)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
ON CONFLICT (correlator, report_type, value_hash) DO NOTHING;

-- name: ListUnmatchedReports :many
SELECT * FROM messaging.unmatched_reports ORDER BY received_at, id;

-- name: GetMessageForReport :one
-- As messaging_system: the message a report names, locked until the
-- report is applied.
SELECT id, tenant_id, status, network, tokens, handoff_attempts, smsc_accepted_at, next_handoff_at, environment
FROM messaging.messages WHERE correlator = $1
FOR UPDATE;

-- name: ReportDelivered :exec
UPDATE messaging.messages
SET status = 'delivered', reason_code = NULL, billable = true, final_at = sqlc.arg(at)::timestamptz,
    sent_at = coalesce(sent_at, sqlc.arg(at)::timestamptz), next_handoff_at = NULL,
    updated_at = sqlc.arg(at), version = version + 1
WHERE id = sqlc.arg(id);

-- name: ReportFailed :exec
UPDATE messaging.messages
SET status = 'failed', reason_code = sqlc.arg(reason_code), billable = sqlc.arg(billable), final_at = sqlc.arg(at)::timestamptz,
    sent_at = coalesce(sent_at, sqlc.arg(at)::timestamptz), next_handoff_at = NULL,
    updated_at = sqlc.arg(at), version = version + 1
WHERE id = sqlc.arg(id);

-- name: ReportSent :exec
-- A report before the confirm is recorded (or a type 8): the message
-- reached the engine.
UPDATE messaging.messages
SET status = CASE WHEN status IN ('accepted', 'queued') AND next_handoff_at IS NULL
                  THEN 'sent'::messaging.message_status ELSE status END,
    sent_at = CASE WHEN next_handoff_at IS NULL THEN coalesce(sent_at, sqlc.arg(at)::timestamptz) ELSE sent_at END,
    smsc_accepted_at = CASE WHEN sqlc.arg(smsc_accepted)::boolean THEN coalesce(smsc_accepted_at, sqlc.arg(at)::timestamptz) ELSE smsc_accepted_at END,
    updated_at = sqlc.arg(at), version = version + 1
WHERE id = sqlc.arg(id);

-- name: ResubmitMessage :exec
-- The SMSC refused it (type 16): handed off again from next_handoff_at.
UPDATE messaging.messages
SET status = 'accepted', next_handoff_at = sqlc.arg(next_handoff_at)::timestamptz,
    updated_at = sqlc.arg(at), version = version + 1
WHERE id = sqlc.arg(id) AND status = 'sent';

-- name: ListUnsettledMessages :many
-- As messaging_system: single sends final but not yet captured or
-- released, oldest first. SKIP LOCKED: the sweep's replicas share them.
SELECT id, tenant_id, status, tokens, billable, environment
FROM messaging.messages
WHERE hold_settled_at IS NULL AND status IN ('delivered', 'failed', 'expired') AND batch_id IS NULL
ORDER BY final_at, id
LIMIT sqlc.arg(batch_size)
FOR UPDATE SKIP LOCKED;

-- name: ListUnsettledMessagesByID :many
-- As messaging_system: the given messages a report, hand-off or expiry
-- has just made final, if not yet settled. It waits for their row locks
-- rather than skipping them: a concurrent sweep's FOR UPDATE can hold a
-- row it has just found no longer open (7.10's concurrent expiry), and
-- skipping it would leave the hold to the next sweep.
SELECT id, tenant_id, status, tokens, billable, environment
FROM messaging.messages
WHERE hold_settled_at IS NULL AND status IN ('delivered', 'failed', 'expired') AND batch_id IS NULL
  AND id = ANY(sqlc.arg(ids)::uuid[])
ORDER BY id
FOR UPDATE;

-- name: MarkHoldSettled :exec
UPDATE messaging.messages SET hold_settled_at = sqlc.arg(at)::timestamptz WHERE id = sqlc.arg(id);

-- name: ClaimDueMessages :many
-- As messaging_system, in the hand-off worker's transaction (task 7.8):
-- single sends that are accepted, or queued with their window open,
-- oldest first, and a campaign's message the SMSC refused, handed off
-- again alone (7.11, OQ-30). SKIP LOCKED so replicas never claim one
-- message twice; the lock lasts until the worker records each outcome.
SELECT m.id, m.tenant_id, m.correlator, m.recipient, m.network, m.sender_id, m.text, m.segments, m.handoff_attempts,
       m.created_at, coalesce(c.engine_id, 0)::bigint AS engine_id, (m.sent_at IS NOT NULL)::boolean AS was_sent, m.environment
FROM messaging.messages m LEFT JOIN messaging.campaigns c ON c.id = m.campaign_id
WHERE m.environment = sqlc.arg(environment)   -- live to the engine, sandbox to the simulator (7.13)
  AND (m.campaign_id IS NULL OR m.next_handoff_at IS NOT NULL)
  AND (m.status = 'accepted' OR (m.status = 'queued' AND m.send_after <= sqlc.arg(now)::timestamptz))
  AND (m.next_handoff_at IS NULL OR m.next_handoff_at <= sqlc.arg(now)::timestamptz)
  AND m.expires_at > sqlc.arg(now)::timestamptz   -- past its deadline the expiry sweep takes it
ORDER BY m.created_at, m.id
LIMIT sqlc.arg(batch_size)
FOR UPDATE OF m SKIP LOCKED;

-- name: MarkMessageSent :exec
-- As messaging_system: the broker confirmed. A report that arrived first
-- (7.9) has already moved the status, so only the attempt is recorded
-- then.
UPDATE messaging.messages
SET status = CASE WHEN status IN ('accepted', 'queued') THEN 'sent'::messaging.message_status ELSE status END,
    sent_at = coalesce(sent_at, sqlc.arg(at)::timestamptz), next_handoff_at = NULL,
    handoff_attempts = sqlc.arg(attempt), updated_at = sqlc.arg(at), version = version + 1
WHERE id = sqlc.arg(id);

-- name: CountHandoffAttempt :exec
-- As messaging_system: a failed attempt to be retried.
UPDATE messaging.messages
SET handoff_attempts = sqlc.arg(attempt), updated_at = sqlc.arg(at), version = version + 1
WHERE id = sqlc.arg(id);

-- name: FailHandoff :execrows
-- As messaging_system: the last attempt failed, or the message can never
-- be handed off. Not billable; the caller releases its hold.
UPDATE messaging.messages
SET status = 'failed', reason_code = sqlc.arg(reason_code), billable = false, final_at = sqlc.arg(at)::timestamptz,
    handoff_attempts = sqlc.arg(attempt), next_handoff_at = NULL, updated_at = sqlc.arg(at), version = version + 1
WHERE id = sqlc.arg(id) AND status IN ('accepted', 'queued');

-- name: ListExpiredMessages :many
-- As messaging_system (task 7.10): open messages past their deadline,
-- oldest first, locked until each is moved.
SELECT id, tenant_id, (sent_at IS NOT NULL)::boolean AS sent
FROM messaging.messages
WHERE status IN ('accepted', 'queued', 'sent') AND expires_at <= sqlc.arg(now)::timestamptz
ORDER BY expires_at, id
LIMIT sqlc.arg(batch_size)
FOR UPDATE SKIP LOCKED;

-- name: ExpireMessage :execrows
-- expired DLR-7010 if it reached the engine, else failed RTE-6002.
UPDATE messaging.messages
SET status = sqlc.arg(status), reason_code = sqlc.arg(reason_code), billable = sqlc.arg(billable),
    final_at = sqlc.arg(at)::timestamptz, next_handoff_at = NULL, updated_at = sqlc.arg(at), version = version + 1
WHERE id = sqlc.arg(id) AND status IN ('accepted', 'queued', 'sent');

-- name: MessagesForEvents :many
-- A message event's fields (task 7.12): never the number or text.
SELECT id, tenant_id, client_ref, campaign_id, status, reason_code, network, sender_id, segments, tokens, billable, environment
FROM messaging.messages WHERE id = ANY(sqlc.arg(ids)::uuid[])
ORDER BY id;

-- name: InsertOutboxEvents :exec
-- Many events in one statement (task 7.12: a page or batch writes up to
-- 500), as platform/outbox.Write writes one.
INSERT INTO messaging.outbox_events (id, tenant_id, aggregate, aggregate_id, event_type, payload, occurred_at)
SELECT r.id, r.tenant_id, r.aggregate, r.aggregate_id, r.event_type, r.payload, r.occurred_at
FROM jsonb_to_recordset(sqlc.arg(rows)::jsonb) AS r(id uuid, tenant_id uuid, aggregate text, aggregate_id uuid,
  event_type text, payload jsonb, occurred_at timestamptz);

-- name: ListBatchHandoffsForMessage :many
-- The hand-offs of a campaign message's batch, for its timeline.
SELECT h.* FROM messaging.handoffs h
JOIN messaging.messages m ON m.batch_id = h.batch_id
WHERE m.id = sqlc.arg(message_id)
ORDER BY h.attempt, h.at;

-- name: InsertSandboxReports :execrows
-- As messaging_system: the sandbox simulator's scripted reports (7.13),
-- for sandbox messages only; the tenant is the message's.
INSERT INTO messaging.sandbox_reports (id, tenant_id, correlator, report_type, dlrvalue, due_at)
SELECT r.id, m.tenant_id, r.correlator, r.report_type, r.dlrvalue, r.due_at
FROM jsonb_to_recordset(sqlc.arg(rows)::jsonb) AS r(id uuid, correlator bigint, report_type int, dlrvalue text, due_at timestamptz)
JOIN messaging.messages m ON m.correlator = r.correlator AND m.environment = 'sandbox';

-- name: ClaimDueSandboxReports :many
-- As messaging_system: scripted reports due, oldest first, locked until
-- each is delivered.
SELECT id, correlator, report_type, dlrvalue FROM messaging.sandbox_reports
WHERE delivered_at IS NULL AND due_at <= sqlc.arg(now)::timestamptz
ORDER BY due_at, id
LIMIT sqlc.arg(batch_size)
FOR UPDATE SKIP LOCKED;

-- name: MarkSandboxReportDelivered :exec
UPDATE messaging.sandbox_reports SET delivered_at = sqlc.arg(at)::timestamptz WHERE id = sqlc.arg(id);
