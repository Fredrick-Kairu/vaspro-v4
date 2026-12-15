-- Session counts and low-balance levels (tasks 11.1, 11.7; data model §14).

-- name: CountSession :exec
-- One ended session, on its day in the country's zone.
INSERT INTO ussd.daily_sessions (tenant_id, environment, day, network, sessions, tokens)
VALUES (@tenant_id, @environment, @day, @network, 1, @tokens)
ON CONFLICT (tenant_id, environment, day, network)
DO UPDATE SET sessions = ussd.daily_sessions.sessions + 1, tokens = ussd.daily_sessions.tokens + EXCLUDED.tokens;

-- name: SessionsBetween :one
-- A tenant's live sessions and tokens on the days [since, until) (the
-- low-balance level's 7 complete days, task 11.7).
SELECT coalesce(sum(sessions), 0)::bigint AS sessions, coalesce(sum(tokens), 0)::numeric AS tokens
FROM ussd.daily_sessions WHERE environment = 'live' AND day >= @since AND day < @until;

-- name: LowBalanceTenants :many
-- Run as ussd_system: the tenants whose level to set today: live
-- sessions in [since, until), or a level last set above 0 (their use
-- fell to none: the level is cleared).
SELECT DISTINCT d.tenant_id FROM ussd.daily_sessions d
WHERE d.environment = 'live' AND d.day >= @since::date AND d.day < @until::date
UNION
SELECT l.tenant_id FROM ussd.low_balance_levels l
WHERE l.level_tokens > 0 AND l.day = (SELECT max(m.day) FROM ussd.low_balance_levels m WHERE m.tenant_id = l.tenant_id);

-- name: LowBalanceLevelSet :one
-- Whether today's level is set already.
SELECT EXISTS (SELECT 1 FROM ussd.low_balance_levels WHERE tenant_id = @tenant_id AND day = @day);

-- name: RecordLowBalanceLevel :execrows
-- Once a day: a second the same day writes nothing.
INSERT INTO ussd.low_balance_levels (tenant_id, day, level_tokens, kept, set_at)
VALUES (@tenant_id, @day, @level_tokens, @kept, @at)
ON CONFLICT (tenant_id, day) DO NOTHING;
