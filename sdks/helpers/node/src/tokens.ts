// Hand-written, copied into the generated SDK by sdks/generate.sh (task
// 8.6): an API client's token, fetched and renewed.
import { Configuration, ConfigurationParameters } from './runtime';
import { AuthenticationApi } from './apis/AuthenticationApi';

export interface TokenParameters extends ConfigurationParameters {
    clientId: string;
    clientSecret: string;
    /** Space-separated; every scope the client has when left out. */
    scope?: string;
}

/**
 * tokenConfiguration is a Configuration whose calls carry the API
 * client's access token, exchanged from its ID and secret (POST
 * /v1/oauth/token) and renewed a minute before it expires.
 *
 *     const config = tokenConfiguration({ basePath, clientId, clientSecret, scope: 'sms:send sms:read' });
 *     const messages = new MessagesApi(config);
 */
export function tokenConfiguration(params: TokenParameters): Configuration {
    const { clientId, clientSecret, scope, ...rest } = params;
    const auth = new AuthenticationApi(new Configuration(rest));
    let token = '';
    let until = 0;
    let pending: Promise<string> | undefined;
    const current = (): Promise<string> => {
        if (token && Date.now() < until) {
            return Promise.resolve(token);
        }
        if (!pending) {
            pending = auth.createOAuthToken({ clientId, clientSecret, grantType: 'client_credentials', scope })
                .then((answer) => {
                    pending = undefined;
                    token = answer.accessToken;
                    until = Date.now() + (answer.expiresIn - 60) * 1000;
                    return token;
                }, (err) => {
                    pending = undefined;
                    throw err;
                });
        }
        return pending;
    };
    return new Configuration({ ...rest, accessToken: current });
}
