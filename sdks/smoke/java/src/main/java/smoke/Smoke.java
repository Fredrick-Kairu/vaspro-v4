// The Java SDK's smoke test (task 8.6): a token through the helper, an SMS
// to a reserved test number, and the message read back, against the mock
// at VASPRO_URL.
package smoke;

import io.vaspro.client.ApiClient;
import io.vaspro.client.TokenSource;
import io.vaspro.client.api.MessagesApi;
import io.vaspro.client.model.Message;
import io.vaspro.client.model.Purpose;
import io.vaspro.client.model.SendMessageRequest;

public final class Smoke {
  public static void main(String[] args) throws Exception {
    String base = System.getenv("VASPRO_URL");
    ApiClient api = new ApiClient();
    api.updateBaseUri(base);
    api.setRequestInterceptor(new TokenSource(base, "client-id", "client-secret", "sms:send sms:read"));
    MessagesApi messages = new MessagesApi(api);
    Message sent = messages.sendMessage("0192c3a1-7f00-7000-8000-0000000000a1", "smoke-1", new SendMessageRequest()
        .to("+254700000001").senderId("VASPRO").text("Hello from the Java SDK").purpose(Purpose.TRANSACTIONAL));
    Message got = messages.getMessage("0192c3a1-7f00-7000-8000-0000000000a1", sent.getId());
    if (got.getId() == null || got.getId().isEmpty()) {
      throw new IllegalStateException("no message");
    }
    System.out.println("smoke ok " + got.getId());
  }
}
