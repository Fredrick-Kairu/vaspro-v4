-- SetOperatorExpiry records the operator's expiry date on an active or
-- suspended item; a new date is a renewal, so it's due notice again.
-- name: SetOperatorExpiry :one
UPDATE applications.application_items
SET operator_expires_on = sqlc.arg(expires_on)::date, renewal_notified_at = NULL
WHERE id = sqlc.arg(id) AND state IN ('active', 'suspended')
RETURNING *;

-- MarkRenewalNotified records the renewal notice for the date it was
-- found with, once.
-- name: MarkRenewalNotified :one
UPDATE applications.application_items SET renewal_notified_at = sqlc.arg(at)::timestamptz
WHERE id = sqlc.arg(id) AND renewal_notified_at IS NULL AND operator_expires_on = sqlc.arg(expires_on)::date
  AND state IN ('active', 'suspended')
RETURNING *;

-- ListRenewalsDue finds live items not yet given notice whose expiry
-- date is on or before horizon, across clients, as applications_system.
-- name: ListRenewalsDue :many
SELECT i.id, i.tenant_id, i.application_id FROM applications.application_items i
JOIN applications.applications a ON a.id = i.application_id
WHERE i.state IN ('active', 'suspended') AND a.environment = 'live'
  AND i.renewal_notified_at IS NULL AND i.operator_expires_on <= sqlc.arg(horizon)::date
ORDER BY i.operator_expires_on, i.id
LIMIT sqlc.arg(max);

-- ListExpiriesDue finds live items whose expiry date is on or before
-- horizon, across clients, as applications_system.
-- name: ListExpiriesDue :many
SELECT i.id, i.tenant_id, i.application_id FROM applications.application_items i
JOIN applications.applications a ON a.id = i.application_id
WHERE i.state IN ('active', 'suspended') AND a.environment = 'live'
  AND i.operator_expires_on <= sqlc.arg(horizon)::date
ORDER BY i.operator_expires_on, i.id
LIMIT sqlc.arg(max);

-- ListRenewals is staff's list of live networks given renewal notice and
-- not yet renewed or expired, soonest first after the cursor, across
-- clients, as applications_system.
-- name: ListRenewals :many
SELECT i.id, i.tenant_id, i.application_id, i.network, i.state, i.label, i.operator_expires_on, i.renewal_notified_at,
       a.kind, t.number AS ticket_number
FROM applications.application_items i
JOIN applications.applications a ON a.id = i.application_id
JOIN applications.ops_tickets t ON t.application_id = a.id
WHERE i.state IN ('active', 'suspended') AND a.environment = 'live' AND i.renewal_notified_at IS NOT NULL
  AND (sqlc.narg(after_on)::date IS NULL
       OR (i.operator_expires_on, i.id) > (sqlc.narg(after_on)::date, sqlc.narg(after_id)::uuid))
ORDER BY i.operator_expires_on, i.id
LIMIT sqlc.arg(max);

-- LastChangeTo is an item's latest move to a state.
-- name: LastChangeTo :one
SELECT * FROM applications.state_changes
WHERE item_id = sqlc.arg(item_id) AND to_state = sqlc.arg(to_state)
ORDER BY at DESC, id DESC
LIMIT 1;
