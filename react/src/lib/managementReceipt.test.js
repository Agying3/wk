import test from 'node:test';
import assert from 'node:assert/strict';
import { createApiClient } from './apiClient.js';
import { businessReceipt, MANAGEMENT_RECEIPT, managementApplies, readManagementReceipt, receiptNotice, requireCompleteBusiness } from './managementReceipt.js';

test('read, unlock and relay endpoints do not expect management commit confirmation', () => {
  for (const [path, method] of [['/status', 'GET'], ['/admin/config', 'GET'], ['/admin/config', 'HEAD'], ['/admin/unlock', 'POST'], ['/v1/responses', 'POST'], ['/v1/chat/completions', 'POST']]) {
    assert.equal(managementApplies(path, method), false);
    assert.equal(readManagementReceipt(new Response('{}'), path, method).applicability, 'not_applicable');
  }
  assert.equal(managementApplies('/admin/accounts/batch', 'POST'), true);
  assert.equal(managementApplies('/admin/playground/responses', 'POST'), true);
});

test('confirmed commits and business outcomes are independent and preserve HTTP 200 stop', async () => {
  let writes = 0;
  const api = createApiClient({}, async () => { writes++; return new Response(JSON.stringify({ stop: true, results: [{ status: 'success' }, { status: 'failed' }, { status: 'skipped' }] }), { headers: { 'X-WorkBuddy-Management-Commit': 'reconciled' } }); });
  const body = await api('/admin/accounts/batch', { method: 'POST' });
  const receipt = body[MANAGEMENT_RECEIPT];
  assert.equal(receipt.management.state, 'reconciled');
  assert.equal(receipt.business.status, 'partial'); assert.equal(receipt.business.succeeded, 1); assert.equal(receipt.business.skipped, 1);
  assert.equal(body.stop, true); assert.equal(writes, 1);
  assert.match(receiptNotice(receipt), /业务仅部分完成/);
  assert.throws(() => requireCompleteBusiness(body));
});

test('old server and trailer-only commits remain unavailable rather than being treated as not started', () => {
  const response = new Response('{}', { headers: { Trailer: 'X-WorkBuddy-Management-Commit' } });
  const receipt = { management: readManagementReceipt(response, '/admin/config', 'POST'), business: businessReceipt({ ok: true }) };
  assert.equal(receipt.management.applicability, 'unavailable'); assert.equal(receipt.management.state, null);
  assert.match(receiptNotice(receipt), /确认不可见/);
  assert.doesNotMatch(receiptNotice(receipt), /尚未开始/);
});

test('NDJSON progress, final business receipt and invisible commit trailers remain separate', async () => {
  const progress = [], events = [];
  const api = createApiClient({}, async () => new Response([
    { total: 1, completed: 1, success: 1 }, { preview: false, success: 1, results: [{ status: 'success' }] },
  ].map(value => JSON.stringify(value)).join('\n'), { headers: { 'Content-Type': 'application/x-ndjson', Trailer: 'X-WorkBuddy-Management-Commit' } }), { onMutation: event => events.push(event) });
  const body = await api('/admin/accounts/import', { method: 'POST', onImportProgress: value => progress.push(value) });
  assert.equal(progress.length, 1); assert.equal(body.results.length, 1); assert.equal(events.length, 1);
  assert.equal(events[0].receipt.management.applicability, 'unavailable');
  assert.equal(events[0].receipt.business.status, 'acknowledged');
});

test('unknown commits and partial non-2xx replies preserve only validated business receipt fields', async () => {
  let receipt, calls = 0;
  const api = createApiClient({}, async () => { calls++; return new Response(JSON.stringify({ error: 'failed', completed_actions: ['groups'], failed_action: 'label', partial: true, token: 'private' }), { status: 503, headers: { 'X-WorkBuddy-Management-Commit': 'unknown' } }); }, { onMutation: event => { receipt = event.receipt; } });
  await assert.rejects(api('/admin/accounts/raccoon/a', { method: 'PATCH' }), error => error.partial === true);
  assert.equal(calls, 1); assert.equal(receipt.management.state, 'unknown'); assert.deepEqual(receipt.business.completed, ['groups']);
  assert.doesNotMatch(JSON.stringify(receipt), /private/); assert.match(receiptNotice(receipt), /只读核对/);
});

test('transport failure records uncertainty once and never retries a management write', async () => {
  let calls = 0, notices = 0, receipt;
  const api = createApiClient({}, async () => { calls++; throw new Error('offline'); }, { onMutation: event => { notices++; receipt = event.receipt; } });
  await assert.rejects(api('/admin/config', { method: 'POST' }), /offline/);
  assert.equal(calls, 1); assert.equal(notices, 1); assert.equal(receipt.management.state, 'unknown');
});
