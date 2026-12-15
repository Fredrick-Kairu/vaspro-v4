#!/bin/sh
# Dev environment database set-up (docs/runbooks/dev-environment.md).
# Runs in the migrate image as the PostgreSQL superuser (PGHOST, PGUSER,
# PGPASSWORD, PGDATABASE) and is safe to run again:
#
#   1. extensions the migrations need, created once as the superuser;
#   2. per service, <svc>_owner (runs its migrations and owns its schema)
#      and <svc>_app (the service's login role, which owns nothing),
#      both with search_path <svc>,public. The owner has CREATEROLE (the
#      migrations create their narrow roles) and BYPASSRLS: migrations
#      seed rows no tenant may write, such as accounts' built-in roles,
#      which the tests do as the superuser. The app role has neither,
#      so RLS binds the running service;
#   3. goose migrations per schema as the owner, each service with its
#      own version table in the goose schema;
#   4. the app roles' grants, including the narrow roles each service
#      reaches only through SET ROLE (WITH INHERIT FALSE);
#   5. ClickHouse's migrations (webhooks' events table, task 5.6), when
#      CLICKHOUSE_URL is set.
#
# Passwords come from <SVC>_OWNER_PASSWORD and <SVC>_DB_PASSWORD and are
# never printed.
set -eu

SERVICES="identity accounts ledger payments webhooks contacts messaging billing applications ussd"
MIGRATIONS_DIR="${MIGRATIONS_DIR:-/app/migrations}"

for svc in $SERVICES; do
	up=$(echo "$svc" | tr '[:lower:]' '[:upper:]')
	for var in "${up}_OWNER_PASSWORD" "${up}_DB_PASSWORD"; do
		eval "val=\${$var:-}"
		if [ -z "$val" ]; then
			echo "db-setup: $var is required" >&2
			exit 1
		fi
	done
done

psql_super() {
	psql -X -q -v ON_ERROR_STOP=1 "$@"
}

echo "db-setup: extensions and the goose schema"
psql_super <<'SQL'
CREATE EXTENSION IF NOT EXISTS citext SCHEMA public;
CREATE EXTENSION IF NOT EXISTS btree_gist SCHEMA public;
CREATE SCHEMA IF NOT EXISTS goose;
SQL

for svc in $SERVICES; do
	up=$(echo "$svc" | tr '[:lower:]' '[:upper:]')
	echo "db-setup: $svc roles"
	# \getenv keeps the passwords off the command line.
	psql_super -v svc="$svc" <<SQL
\getenv owner_pw ${up}_OWNER_PASSWORD
\getenv app_pw ${up}_DB_PASSWORD
SELECT format('CREATE ROLE %I LOGIN CREATEROLE', :'svc' || '_owner')
WHERE NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = :'svc' || '_owner') \gexec
SELECT format('CREATE ROLE %I LOGIN', :'svc' || '_app')
WHERE NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = :'svc' || '_app') \gexec
SELECT format('ALTER ROLE %I CREATEROLE BYPASSRLS PASSWORD %L', :'svc' || '_owner', :'owner_pw') \gexec
SELECT format('ALTER ROLE %I PASSWORD %L', :'svc' || '_app', :'app_pw') \gexec
SELECT format('ALTER ROLE %I SET search_path = %I, public', r, :'svc')
FROM unnest(ARRAY[:'svc' || '_owner', :'svc' || '_app']) AS r \gexec
SELECT format('GRANT CREATE ON DATABASE %I TO %I', current_database(), :'svc' || '_owner') \gexec
SELECT format('GRANT USAGE, CREATE ON SCHEMA goose TO %I', :'svc' || '_owner') \gexec
SQL

	echo "db-setup: $svc migrations"
	eval "owner_pw=\${${up}_OWNER_PASSWORD}"
	PGUSER="${svc}_owner" PGPASSWORD="$owner_pw" \
		goose -dir "$MIGRATIONS_DIR/$svc" -table "goose.${svc}_version" \
		postgres "sslmode=${PGSSLMODE:-disable}" up
done

echo "db-setup: grants"
for svc in identity accounts; do
	psql_super -v svc="$svc" <<'SQL'
SELECT format('GRANT USAGE ON SCHEMA %I TO %I', :'svc', :'svc' || '_app') \gexec
SELECT format('GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA %I TO %I', :'svc', :'svc' || '_app') \gexec
SELECT format('GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA %I TO %I', :'svc', :'svc' || '_app') \gexec
SELECT format('ALTER DEFAULT PRIVILEGES FOR ROLE %I IN SCHEMA %I GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO %I', :'svc' || '_owner', :'svc', :'svc' || '_app') \gexec
SELECT format('ALTER DEFAULT PRIVILEGES FOR ROLE %I IN SCHEMA %I GRANT USAGE, SELECT ON SEQUENCES TO %I', :'svc' || '_owner', :'svc', :'svc' || '_app') \gexec
SQL
done

psql_super <<'SQL'
-- Narrow roles, reached only inside db.Pool.WithRoleTx.
GRANT identity_token_exchange      TO identity_app WITH INHERIT FALSE;
GRANT identity_sso_domain_lookup   TO identity_app WITH INHERIT FALSE;
GRANT accounts_membership_lookup   TO accounts_app WITH INHERIT FALSE;
GRANT accounts_kyc_webhook         TO accounts_app WITH INHERIT FALSE;
GRANT accounts_registration_lookup TO accounts_app WITH INHERIT FALSE;
GRANT accounts_staff_review        TO accounts_app WITH INHERIT FALSE;
-- The ledger's grant role (task 3.1): its migrations grant it exactly
-- what the service may do, and it reaches ledger_system,
-- ledger_price_review and ledger_settlement itself (WITH INHERIT FALSE).
GRANT ledger_service TO ledger_app;
-- Payments follows the ledger (task 4.1): payments_service has the
-- column-limited grants and reaches payments_system and
-- payments_operations itself (WITH INHERIT FALSE).
GRANT payments_service TO payments_app;
-- Webhooks (task 5.1) and contacts (task 6.1) the same way: the grant
-- role reaches webhooks_system / contacts_system itself.
GRANT webhooks_service TO webhooks_app;
GRANT contacts_service TO contacts_app;
-- Messaging (task 7.1): messaging_service reaches messaging_system itself.
GRANT messaging_service TO messaging_app;
-- Billing (task 9.1): billing_service reaches billing_system itself.
GRANT billing_service TO billing_app;
-- Applications (task 10.1): applications_service reaches
-- applications_system itself.
GRANT applications_service TO applications_app;
-- USSD (task 11.1): ussd_service reaches ussd_system itself.
GRANT ussd_service TO ussd_app;
SQL

echo "db-setup: dev-only sandbox SMS"
psql_super <<'SQL'
-- Dev only (your call, 8 Dec): sandbox-tier accounts send live SMS
-- (accounts' dev image sets KE's SMS minimum tier to sandbox), at most 50
-- a day. Accounts that chose SMS before this are enabled here, without a
-- service.enabled event.
INSERT INTO accounts.tier_caps (country_code, tier, metric, period, value)
VALUES ('KE', 'sandbox', 'sms_messages', 'day', 50)
ON CONFLICT (country_code, tier, metric, period) DO UPDATE SET value = EXCLUDED.value;
UPDATE accounts.tenant_services ts
SET status = 'enabled', enabled_at = now()
FROM accounts.tenants t
WHERE t.id = ts.tenant_id AND t.tier = 'sandbox' AND t.status = 'active'
  AND ts.service_code = 'sms' AND ts.status = 'selected';
SQL

if [ -n "${CLICKHOUSE_URL:-}" ]; then
	echo "db-setup: clickhouse migrations"
	goose -dir "$MIGRATIONS_DIR/clickhouse" clickhouse "$CLICKHOUSE_URL" up
else
	echo "db-setup: CLICKHOUSE_URL unset, skipping clickhouse"
fi

echo "db-setup: done"
