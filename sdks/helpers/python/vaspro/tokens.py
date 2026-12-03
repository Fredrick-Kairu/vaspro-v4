# Hand-written, copied into the generated SDK by sdks/generate.sh (task
# 8.6): an API client's token, fetched and renewed.
import time

from vaspro.api.authentication_api import AuthenticationApi
from vaspro.api_client import ApiClient
from vaspro.configuration import Configuration


class TokenConfiguration(Configuration):
    """A Configuration whose calls carry the API client's access token,
    exchanged from its ID and secret (POST /v1/oauth/token) and renewed a
    minute before it expires.

        config = TokenConfiguration(host, client_id, client_secret, "sms:send sms:read")
        messages = vaspro.MessagesApi(vaspro.ApiClient(config))

    A scope of None asks for every scope the client has.
    """

    def __init__(self, host, client_id, client_secret, scope=None, **kwargs):
        self._exchange = None
        super().__init__(host=host, **kwargs)
        self._exchange = (host, client_id, client_secret, scope)
        self._token, self._until = None, 0.0

    @property
    def access_token(self):
        if self._exchange is None:
            return None
        if self._token is None or time.time() >= self._until:
            host, client_id, client_secret, scope = self._exchange
            answer = AuthenticationApi(ApiClient(Configuration(host=host))).create_o_auth_token(
                client_id, client_secret, "client_credentials", scope)
            self._token = answer.access_token
            self._until = time.time() + answer.expires_in - 60
        return self._token

    @access_token.setter
    def access_token(self, value):
        # The token comes from the exchange; Configuration's own default
        # (None) is ignored.
        pass
