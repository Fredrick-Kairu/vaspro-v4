# SDKs and the portal's client (task 8.6, OQ-43)

Nothing generated is committed: `make sdks`, `make gen-ts` and `make postman` build into `dist/`, and CI uploads them.

- `config/<lang>.yaml`: OpenAPI Generator's settings for each SDK (Go, PHP, Node, Python, Java), from `dist/sdks/openapi.client.yaml`, the API-key operations (`tools/publicspec -only client`).
- `helpers/<lang>/`: the hand-written token helper copied into each SDK (Go's as `token.go.in`, so this module never builds it alone).
- `smoke/<lang>/`: each SDK's smoke test, and the TypeScript client's (`smoke/ts`). `test/contract/sdks_test.go` runs them in each language's official image against Prism serving the spec.
- `README.sdk.md`: shipped in each SDK as `VASPRO.md`.
- `generate.sh`: what `make sdks` runs.

The portal's client is `clients/ts` (openapi-typescript and openapi-fetch over the whole public spec). Publishing to npm, PyPI, Packagist, Maven Central and a Go module path waits for the package names and accounts (OQ-43).
