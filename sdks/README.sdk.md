# VASPRO SDK

Generated from VASPRO's public API (the operations an API client calls) by OpenAPI Generator. Its version is the API's. Don't edit the generated files; they're regenerated from the spec.

## Authenticating

Create an API client in the portal (sandbox first), then use this SDK's token helper. It exchanges the client's ID and secret for its access token and renews it a minute before it expires:

| Language | Helper |
|---|---|
| Go | `vaspro.NewTokenSource(client, id, secret, scope)` in the context as `vaspro.ContextOAuth2` |
| PHP | `new Vaspro\TokenSource($config, $id, $secret, $scope)`, then `$tokens->configuration()` |
| Node | `tokenConfiguration({ basePath, clientId, clientSecret, scope })` |
| Python | `vaspro.tokens.TokenConfiguration(host, client_id, client_secret, scope)` |
| Java | `api.setRequestInterceptor(new TokenSource(baseUri, id, secret, scope))` |

A sandbox client's calls run in the sandbox, a live client's live; the code doesn't change.

## Writes and errors

Every write takes an `Idempotency-Key`: send the same key again to retry without doing it twice. An error answer is `application/problem+json` with a VASPRO `code`; the developer site lists every code and what to do.

## Webhooks

Verifying a webhook's signature is the same few lines in every language: copy them from the developer site's webhooks guide (`docs/webhooks/verify/` in VASPRO's repository), which are tested against VASPRO's own signer.
