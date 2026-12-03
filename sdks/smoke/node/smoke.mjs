// The Node SDK's smoke test (task 8.6): a token through the helper, an SMS
// to a reserved test number, and the message read back, against the mock
// at VASPRO_URL.
import { MessagesApi, tokenConfiguration } from '/tmp/node/dist/index.js';

const config = tokenConfiguration({ basePath: process.env.VASPRO_URL, clientId: 'client-id', clientSecret: 'client-secret', scope: 'sms:send sms:read' });
const messages = new MessagesApi(config);
const sent = await messages.sendMessage({
  tenantId: '0192c3a1-7f00-7000-8000-0000000000a1', idempotencyKey: 'smoke-1',
  sendMessageRequest: { to: '+254700000001', senderId: 'VASPRO', text: 'Hello from the Node SDK', purpose: 'transactional' },
});
const got = await messages.getMessage({ tenantId: '0192c3a1-7f00-7000-8000-0000000000a1', messageId: sent.id });
if (!got.id) throw new Error('no message');
console.log('smoke ok', got.id);
