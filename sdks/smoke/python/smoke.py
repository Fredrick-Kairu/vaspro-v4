# The Python SDK's smoke test (task 8.6): a token through the helper, an
# SMS to a reserved test number, and the message read back, against the
# mock at VASPRO_URL.
import os

import vaspro
from vaspro.tokens import TokenConfiguration

config = TokenConfiguration(os.environ["VASPRO_URL"], "client-id", "client-secret", "sms:send sms:read")
messages = vaspro.MessagesApi(vaspro.ApiClient(config))
sent = messages.send_message("0192c3a1-7f00-7000-8000-0000000000a1", "smoke-1", vaspro.SendMessageRequest(
    to="+254700000001", sender_id="VASPRO", text="Hello from the Python SDK", purpose=vaspro.Purpose.TRANSACTIONAL))
got = messages.get_message("0192c3a1-7f00-7000-8000-0000000000a1", sent.id)
assert got.id, "no message"
print("smoke ok", got.id)
