// The portal's TypeScript client's smoke test (task 8.6): a portal
// operation with a session token and a send with an API client's,
// against the mock at VASPRO_URL.
import { createVasproClient } from '/tmp/ts/dist/index.js';

const vaspro = createVasproClient(process.env.VASPRO_URL, () => 'sess_smoke');
const checklist = await vaspro.GET('/v1/accounts/tenants/{id}/go-live', { params: { path: { id: '0192c3a1-7f00-7000-8000-0000000000a1' } } });
if (checklist.error || !Array.isArray(checklist.data.items)) throw new Error('go-live: ' + JSON.stringify(checklist.error));
const sent = await vaspro.POST('/v1/messaging/tenants/{tenantId}/messages', {
  params: { path: { tenantId: '0192c3a1-7f00-7000-8000-0000000000a1' }, header: { 'Idempotency-Key': 'smoke-1' } },
  body: { to: '+254700000001', sender_id: 'VASPRO', text: 'Hello from the portal client', purpose: 'transactional' },
});
if (sent.error || !sent.data.id) throw new Error('send: ' + JSON.stringify(sent.error));
console.log('smoke ok', sent.data.id);
