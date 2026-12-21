#!/bin/sh
# Generates staging's Secrets (docs/runbooks/staging.md) with fresh random
# values: one env file per Secret, plus object storage's s3.json, in a new
# folder only its owner can read. Never overwrites an earlier run. Needs
# openssl.
#
#   deploy/k8s/staging-secrets.sh [folder]   # default dist/staging-secrets
#
# The values that come from someone else are left empty (the script lists
# them at the end): Safaricom's callback ranges, the SMS engine owners'
# staging broker and report ranges, and the host's certificate. Load the
# files into the secrets manager, then create the Secrets from them:
#
#   for f in <folder>/vaspro-*.env; do
#     kubectl -n vaspro-staging create secret generic "$(basename "$f" .env)" --from-env-file="$f"
#   done
#   kubectl -n vaspro-staging create secret generic vaspro-object-storage --from-file=<folder>/vaspro-object-storage/s3.json
#
# The values are never printed. Run it once per environment: changing a
# key later breaks what it sealed or signed (see the runbook).
set -eu

out=${1:-dist/staging-secrets}
if [ -e "$out" ]; then
	echo "staging-secrets: $out already exists; leaving it alone (pass a new folder)" >&2
	exit 1
fi
command -v openssl >/dev/null || {
	echo "staging-secrets: needs openssl" >&2
	exit 1
}

key32() { openssl rand -base64 32; } # LocalKMS and HMAC keys: 32 bytes
password() { openssl rand -hex 24; } # URL-safe: they go in connection URLs

umask 077
tmp="$out.tmp.$$"
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$tmp/vaspro-object-storage"

# The database owner's login, ClickHouse's, and one login role per
# service (vaspro-migrate creates the roles with these passwords).
db=vaspro
pg_user=vaspro
pg_password=$(password)
ch_user=vaspro
ch_password=$(password)
ch_url="clickhouse://$ch_user:$ch_password@clickhouse:9000/$db"
schemas="identity accounts ledger payments webhooks contacts messaging billing applications"
for s in $schemas; do
	eval "pw_$s=\$(password)"
done

# database_url prints a service's URL, as its login role.
database_url() {
	pw=
	eval "pw=\$pw_$1"
	printf 'postgres://vaspro_%s:%s@postgres:5432/%s?sslmode=disable&search_path=%s,public' "$1" "$pw" "$db" "$1"
}

# Object storage: one identity each for contacts and billing.
contacts_access=$(openssl rand -hex 10)
contacts_secret=$(password)
billing_access=$(openssl rand -hex 10)
billing_secret=$(password)

# secret NAME then KEY=value lines on stdin: writes NAME.env.
secret() { cat >"$tmp/$1.env"; }

secret vaspro-postgres <<EOF
POSTGRES_USER=$pg_user
POSTGRES_PASSWORD=$pg_password
POSTGRES_DB=$db
EOF

secret vaspro-clickhouse <<EOF
CLICKHOUSE_USER=$ch_user
CLICKHOUSE_PASSWORD=$ch_password
CLICKHOUSE_DB=$db
EOF

{
	echo "MIGRATE_DATABASE_URL=postgres://$pg_user:$pg_password@postgres:5432/$db?sslmode=disable"
	echo "MIGRATE_CLICKHOUSE_URL=$ch_url"
	for s in $schemas; do
		eval "echo MIGRATE_$(echo "$s" | tr "[:lower:]" "[:upper:]")_PASSWORD=\$pw_$s"
	done
} | secret vaspro-migrate

secret vaspro-identity <<EOF
IDENTITY_DATABASE_URL=$(database_url identity)
IDENTITY_TOTP_KMS_KEY=$(key32)
IDENTITY_SIGNING_KEYS_KMS_KEY=$(key32)
IDENTITY_CHALLENGE_SIGNING_KEY=$(key32)
EOF

secret vaspro-accounts <<EOF
ACCOUNTS_DATABASE_URL=$(database_url accounts)
EOF

secret vaspro-ledger <<EOF
LEDGER_DATABASE_URL=$(database_url ledger)
EOF

secret vaspro-payments <<EOF
PAYMENTS_DATABASE_URL=$(database_url payments)
PAYMENTS_CREDENTIALS_KMS_KEY=$(key32)
PAYMENTS_CALLBACK_SECRET=$(key32)
PAYMENTS_CHECKOUT_SECRET=$(key32)
PAYMENTS_DARAJA_CALLBACK_CIDRS=
EOF

secret vaspro-webhooks <<EOF
WEBHOOKS_DATABASE_URL=$(database_url webhooks)
WEBHOOKS_CLICKHOUSE_URL=$ch_url
WEBHOOKS_SECRETS_KMS_KEY=$(key32)
WEBHOOKS_SECRET_FINGERPRINT_KEY=$(key32)
EOF

secret vaspro-contacts <<EOF
CONTACTS_DATABASE_URL=$(database_url contacts)
CONTACTS_OBJECT_STORAGE_ACCESS_KEY=$contacts_access
CONTACTS_OBJECT_STORAGE_SECRET_KEY=$contacts_secret
CONTACTS_FILES_KMS_KEY=$(key32)
CONTACTS_DOWNLOAD_KEY=$(key32)
EOF

secret vaspro-messaging <<EOF
MESSAGING_DATABASE_URL=$(database_url messaging)
MESSAGING_ENGINE_AMQP_URL=
MESSAGING_RECIPIENT_HASH_KEY=$(key32)
MESSAGING_DLR_TOKEN_KEY=$(key32)
MESSAGING_DLR_SOURCE_CIDRS=
EOF

secret vaspro-billing <<EOF
BILLING_DATABASE_URL=$(database_url billing)
BILLING_DOCUMENTS_KMS_KEY=$(key32)
BILLING_ETIMS_KMS_KEY=$(key32)
BILLING_OBJECT_STORAGE_ACCESS_KEY=$billing_access
BILLING_OBJECT_STORAGE_SECRET_KEY=$billing_secret
EOF

secret vaspro-applications <<EOF
APPLICATIONS_DATABASE_URL=$(database_url applications)
EOF

cat >"$tmp/vaspro-object-storage/s3.json" <<EOF
{
  "identities": [
    {
      "name": "contacts",
      "credentials": [{ "accessKey": "$contacts_access", "secretKey": "$contacts_secret" }],
      "actions": ["Admin", "Read", "Write", "List", "Tagging"]
    },
    {
      "name": "billing",
      "credentials": [{ "accessKey": "$billing_access", "secretKey": "$billing_secret" }],
      "actions": ["Admin", "Read", "Write", "List", "Tagging"]
    }
  ]
}
EOF

mkdir -p "$(dirname "$out")"
mv "$tmp" "$out"
trap - EXIT

# Names only: the values are secrets.
cat <<EOF
staging-secrets: wrote $out (the Secrets' env files and vaspro-object-storage/s3.json)

Fill these in before deploying; they come from their owners, not from here:
  vaspro-payments.env   PAYMENTS_DARAJA_CALLBACK_CIDRS  Safaricom's published callback ranges (empty refuses every callback)
  vaspro-messaging.env  MESSAGING_ENGINE_AMQP_URL       the SMS engine owners' STAGING broker, never production (messaging can't start without it)
  vaspro-messaging.env  MESSAGING_DLR_SOURCE_CIDRS      the engine's report ranges (empty refuses every report)
  vaspro-tls            tls.crt and tls.key             the staging host's certificate
EOF
