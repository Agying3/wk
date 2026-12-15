import test from 'node:test';
import assert from 'node:assert/strict';
import { codeArtsDestinationURL, codeArtsHandoffAbortRequest, codeArtsHandoffReclaimRequest, codeArtsHandoffRequest, codeArtsHandoffRotateRequest, codeArtsHandoffStatusRequest, codeArtsHandoffView, codeArtsReceiveTicketRequest, codeArtsReceiveTicketView } from './codeartsHandoff.js';
const handoffID = 'cah_' + 'a'.repeat(40), token = 'ht_' + 'b'.repeat(40);
test('handoff destinations permit HTTPS roots and loopback HTTP only', () => {
  for (const value of ['https://destination.test/', 'http://127.0.0.1:18686/', 'http://[::1]:18686/']) assert.ok(codeArtsDestinationURL(value));
  for (const value of ['http://public.test/', 'https://user:pass@destination.test/', 'https://destination.test/a', 'https://destination.test/?key=x', 'javascript:alert(1)']) assert.throws(() => codeArtsDestinationURL(value));
});
test('receive-ticket settings bind independent groups and do not permit unbounded lifetime', () => {
  const request = codeArtsReceiveTicketRequest(['ca-users'], 600);
  assert.equal(request.path, '/admin/providers/codearts/handoffs/receive-tickets'); assert.deepEqual(JSON.parse(request.options.body), { groups: ['ca-users'], expires_in_seconds: 600 });
  for (const seconds of [59, 3601, 600.5]) assert.throws(() => codeArtsReceiveTicketRequest(['ca-users'], seconds));
  assert.throws(() => codeArtsReceiveTicketRequest(['default'], 600));
});
test('handoff request uses source account endpoint and frozen same-ticket payload', () => {
  const request = codeArtsHandoffRequest('ca_source', 'https://destination.test/', handoffID, token);
  assert.equal(request.path, '/admin/providers/codearts/accounts/ca_source/handoffs'); assert.deepEqual(JSON.parse(request.options.body), { destination_url: 'https://destination.test', handoff_id: handoffID, token });
  const first = request.options.body; assert.equal(first, request.options.body); assert.throws(() => codeArtsHandoffRequest('u1', 'https://destination.test', handoffID, token));
  assert.throws(() => codeArtsHandoffRequest('ca_source', 'https://destination.test', handoffID, 'unbounded-arbitrary-token'));
});
test('read-only status projection excludes transfer tokens and rejects other handoff identity', () => {
  const result = codeArtsHandoffView({ handoff_id: handoffID, account_id: 'ca_source', phase: 'unknown', state: 'token=private', credential: { refresh_token: 'private' }, token: 'private' }, handoffID);
  assert.equal(result.phase, 'unknown'); assert.doesNotMatch(JSON.stringify(result), /private/);
  assert.throws(() => codeArtsHandoffView({ handoff_id: 'cah_' + 'b'.repeat(40) }, handoffID));
  const request = codeArtsHandoffStatusRequest(handoffID); assert.equal(request.options.method, undefined); assert.equal(request.options.cache, 'no-store');
});
test('ticket token is present only in its one-time response view and rotation retains same ID', () => {
  const result = codeArtsReceiveTicketView({ handoff_id: handoffID, state: 'waiting', token, expires_at: '2030-01-01T00:00:00Z' });
  assert.equal(result.token, token); assert.equal(result.phase, 'waiting');
  const rotation = codeArtsHandoffRotateRequest(handoffID, 600); assert.equal(rotation.path, '/admin/providers/codearts/handoffs/' + handoffID + '/rotate-ticket'); assert.deepEqual(JSON.parse(rotation.options.body), { expires_in_seconds: 600 });
});
test('pre-send abort is an explicit empty-body request and exposes no token', () => {
  const request = codeArtsHandoffAbortRequest(handoffID);
  assert.equal(request.path, '/admin/providers/codearts/handoffs/' + handoffID + '/abort');
  assert.equal(request.options.method, 'POST'); assert.deepEqual(JSON.parse(request.options.body), {});
  const view = codeArtsHandoffView({ handoff_id: handoffID, phase: 'aborted', state: 'aborted', can_abort: false });
  assert.equal(view.phase_label, '交接已取消'); assert.equal(view.can_abort, false);
});
test('reclaim uses the same destination, identity and in-memory ticket with no extra fields', () => {
  const destination = codeArtsHandoffRequest('ca_source', 'https://destination.test/', handoffID, token);
  const original = destination.options.body, request = codeArtsHandoffReclaimRequest(handoffID, destination);
  assert.equal(request.path, '/admin/providers/codearts/handoffs/' + handoffID + '/reclaim');
  assert.equal(request.options.method, 'POST'); assert.equal(request.options.body, original);
  assert.deepEqual(JSON.parse(request.options.body), { destination_url: 'https://destination.test', handoff_id: handoffID, token });
  assert.equal(destination.options.body, original); assert.equal('token' in request, false);
});
test('reclaim rejects a changed identity, invalid token or unprotected destination before sending', () => {
  const destination = { destination_url: 'https://destination.test', handoff_id: handoffID, token };
  assert.throws(() => codeArtsHandoffReclaimRequest('cah_' + 'c'.repeat(40), destination));
  assert.throws(() => codeArtsHandoffReclaimRequest(handoffID, { ...destination, token: 'arbitrary-token' }));
  assert.throws(() => codeArtsHandoffReclaimRequest(handoffID, { ...destination, destination_url: 'http://public.test' }));
  assert.throws(() => codeArtsHandoffReclaimRequest(handoffID, null));
});
test('reclaim requires an explicit source grant and known non-retired source without broadening abort', () => {
  const status = { handoff_id: handoffID, role: 'source', phase: 'sending', can_abort: false, can_reclaim: true, source_retired: false, token: 'private' };
  for (const phase of ['sending', 'reclaiming', 'unknown_future_recovery']) {
    const view = codeArtsHandoffView({ ...status, phase });
    assert.equal(view.can_reclaim, true); assert.equal(view.can_abort, false); assert.doesNotMatch(JSON.stringify(view), /private/);
  }
  for (const changes of [{ role: 'target' }, { role: undefined }, { source_retired: true }, { source_retired: undefined }, { source_retired: 'false' }, { can_reclaim: false }, { can_reclaim: undefined }]) assert.equal(codeArtsHandoffView({ ...status, ...changes }).can_reclaim, false);
});
