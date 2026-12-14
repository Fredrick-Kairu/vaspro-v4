#!/bin/sh
# Writes dist/staging.env for the compose staging profile (task 8.7): a
# fresh random key or password for every setting that needs one. Never
# committed; run again to change them all (the volumes keep data sealed
# under the old keys, so `make reset` first).
set -eu
mkdir -p dist
out=${1:-dist/staging.env}
mkdir -p "$(dirname "$out")"
key() { head -c 32 /dev/urandom | base64 | tr -d '\n'; }
pw() { head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n'; }
umask 077
{
	for v in IDENTITY_TOTP_KMS_KEY IDENTITY_SIGNING_KEYS_KMS_KEY IDENTITY_CHALLENGE_SIGNING_KEY \
		PAYMENTS_CREDENTIALS_KMS_KEY PAYMENTS_CALLBACK_SECRET PAYMENTS_CHECKOUT_SECRET \
		WEBHOOKS_SECRETS_KMS_KEY WEBHOOKS_SECRET_FINGERPRINT_KEY \
		CONTACTS_FILES_KMS_KEY CONTACTS_DOWNLOAD_KEY \
		MESSAGING_RECIPIENT_HASH_KEY MESSAGING_DLR_TOKEN_KEY \
		BILLING_DOCUMENTS_KMS_KEY BILLING_ETIMS_KMS_KEY; do
		echo "$v=$(key)"
	done
	for s in IDENTITY ACCOUNTS LEDGER PAYMENTS WEBHOOKS CONTACTS MESSAGING BILLING APPLICATIONS; do
		echo "MIGRATE_${s}_PASSWORD=$(pw)"
	done
} >"$out"
echo "staging-env: $out"
