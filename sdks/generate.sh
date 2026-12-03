#!/bin/sh
# Generates the five SDKs (task 8.6, OQ-43) into dist/sdks/<lang> from the
# API-key operations' spec, then adds each language's hand-written token
# helper. Run by `make sdks`; nothing here is committed.
set -eu
GEN_IMAGE="${OPENAPI_GENERATOR_IMAGE:-openapitools/openapi-generator-cli:v7.27.0}"
go run ./tools/publicspec -only client -out dist/sdks/openapi.client.yaml
for lang in ${SDK_LANGS:-go php node python java}; do
	rm -rf "dist/sdks/$lang"
	docker run --rm -u "$(id -u):$(id -g)" -v "$PWD:/local" -w /local "$GEN_IMAGE" \
		generate -i dist/sdks/openapi.client.yaml -c "sdks/config/$lang.yaml" --skip-validate-spec >"dist/sdks/$lang.log" 2>&1 ||
		{ cat "dist/sdks/$lang.log"; exit 1; }
	if [ -d "sdks/helpers/$lang" ]; then
		cp -R "sdks/helpers/$lang/." "dist/sdks/$lang/"
	fi
	# Go helpers are kept as .go.in, so the main module never builds them
	# without the SDK around them.
	for f in "dist/sdks/$lang"/*.go.in; do
		[ -e "$f" ] && mv "$f" "${f%.in}"
	done
	if [ "$lang" = node ]; then
		echo "export * from './tokens';" >>dist/sdks/node/src/index.ts
	fi
	cp sdks/README.sdk.md "dist/sdks/$lang/VASPRO.md"
	echo "sdks: $lang in dist/sdks/$lang"
done
