// Hand-written, copied into the generated SDK by sdks/generate.sh (task
// 8.6): an API client's token, fetched and renewed.
package io.vaspro.client;

import io.vaspro.client.api.AuthenticationApi;
import io.vaspro.client.model.OAuthTokenResponse;
import java.net.http.HttpRequest;
import java.time.Instant;
import java.util.function.Consumer;

/**
 * TokenSource exchanges an API client's ID and secret for its access
 * token (POST /v1/oauth/token), renews it a minute before it expires, and
 * puts it on every request as an ApiClient's request interceptor:
 *
 * <pre>
 * ApiClient api = new ApiClient();
 * api.updateBaseUri(baseUri);
 * api.setRequestInterceptor(new TokenSource(baseUri, clientId, clientSecret, "sms:send sms:read"));
 * </pre>
 *
 * A null scope asks for every scope the client has.
 */
public final class TokenSource implements Consumer<HttpRequest.Builder> {
  private final AuthenticationApi auth;
  private final String clientId;
  private final String clientSecret;
  private final String scope;
  private String token;
  private Instant until = Instant.EPOCH;

  public TokenSource(String baseUri, String clientId, String clientSecret, String scope) {
    ApiClient exchange = new ApiClient();
    exchange.updateBaseUri(baseUri);
    this.auth = new AuthenticationApi(exchange);
    this.clientId = clientId;
    this.clientSecret = clientSecret;
    this.scope = scope;
  }

  /** The current token, exchanged again when it's due. */
  public synchronized String token() throws ApiException {
    if (token == null || !Instant.now().isBefore(until)) {
      OAuthTokenResponse answer = auth.createOAuthToken(clientId, clientSecret, "client_credentials", scope);
      token = answer.getAccessToken();
      until = Instant.now().plusSeconds(answer.getExpiresIn() - 60L);
    }
    return token;
  }

  @Override
  public void accept(HttpRequest.Builder request) {
    try {
      request.setHeader("Authorization", "Bearer " + token());
    } catch (ApiException e) {
      throw new IllegalStateException("vaspro: exchanging the client's credentials failed", e);
    }
  }
}
