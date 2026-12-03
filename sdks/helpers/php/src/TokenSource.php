<?php
// Hand-written, copied into the generated SDK by sdks/generate.sh (task
// 8.6): an API client's token, fetched and renewed.

namespace Vaspro;

use Vaspro\Api\AuthenticationApi;

/**
 * TokenSource exchanges an API client's ID and secret for its access
 * token (POST /v1/oauth/token) and renews it a minute before it expires.
 *
 *     $tokens = new TokenSource($config, $clientId, $clientSecret, 'sms:send sms:read');
 *     $messages = new Api\MessagesApi(null, $tokens->configuration());
 *
 * Ask for configuration() again for a long-lived process: it renews the
 * token when it's due. A null scope asks for every scope the client has.
 */
final class TokenSource
{
    private ?string $token = null;
    private int $until = 0;

    public function __construct(
        private readonly Configuration $config,
        private readonly string $clientId,
        private readonly string $clientSecret,
        private readonly ?string $scope = null,
    ) {
    }

    public function token(): string
    {
        if ($this->token === null || time() >= $this->until) {
            $answer = (new AuthenticationApi(null, $this->config))
                ->createOAuthToken($this->clientId, $this->clientSecret, 'client_credentials', $this->scope);
            $this->token = $answer->getAccessToken();
            $this->until = time() + $answer->getExpiresIn() - 60;
        }
        return $this->token;
    }

    /** A copy of the configuration carrying a current token. */
    public function configuration(): Configuration
    {
        $c = clone $this->config;
        $c->setAccessToken($this->token());
        return $c;
    }
}
