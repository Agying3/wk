import test from 'node:test';
import assert from 'node:assert/strict';
import { createApiClient } from './apiClient.js';

const json = (body, status = 200) => new Response(JSON.stringify(body), {
  status, headers: { 'Content-Type': 'application/json' },
});

test('client preserves paths, options, cancellation and per-call header precedence', async () => {
  const calls = [], controller = new AbortController();
  const headers = { Authorization: 'Bearer fixture', 'X-Default': 'default' };
  const api = createApiClient(headers, async (...args) => { calls.push(args); return json({ ok: true }); });
  headers.Authorization = 'changed outside client';
  const options = { method: 'PATCH', body: '{}', signal: controller.signal,
    headers: { 'Content-Type': 'application/json', 'X-Default': 'override' } };
  assert.deepEqual(await api('/admin/accounts/fixture', options), { ok: true });
  assert.equal(calls.length, 1);
  assert.equal(calls[0][0], '/admin/accounts/fixture');
  assert.equal(calls[0][1].method, 'PATCH');
  assert.equal(calls[0][1].body, '{}');
  assert.equal(calls[0][1].signal, controller.signal);
  assert.deepEqual(calls[0][1].headers, { Authorization: 'Bearer fixture', 'X-Default': 'override', 'Content-Type': 'application/json' });
  assert.deepEqual(options.headers, { 'Content-Type': 'application/json', 'X-Default': 'override' });
});

test('legacy error fields and HTTP 401 remain available to existing callers', async () => {
  const api = createApiClient({}, async () => json({ error: { message: 'unauthorized', code: 'admin_required' },
    retryable: true, reason: 'session', job_id: 'fixture-job', existing: true, uid: 'fixture-uid',
    nickname: 'fixture-name', disabled: true }, 401));
  await assert.rejects(api('/admin/config'), error => {
    assert.equal(error.message, 'unauthorized');
    assert.equal(error.status, 401);
    assert.equal(error.code, 'admin_required');
    assert.equal(error.retryable, true);
    assert.equal(error.reason, 'session');
    assert.equal(error.jobID, 'fixture-job');
    assert.equal(error.existing, true);
    assert.equal(error.existingUid, 'fixture-uid');
    assert.equal(error.existingNickname, 'fixture-name');
    assert.equal(error.existingDisabled, true);
    return true;
  });
});

test('a retryable partial write preserves its receipt and is never replayed', async () => {
  let calls = 0;
  const body = { error: 'label_failed', retryable: true, completed_actions: ['disable', 'groups'],
    failed_action: 'label', partial: true, raw_secret: 'must not be retained' };
  const api = createApiClient({}, async () => { calls++; return json(body, 503); });
  await assert.rejects(api('/admin/accounts/raccoon/fixture', { method: 'PATCH', body: '{}' }), error => {
    assert.equal(error.message, 'label_failed');
    assert.deepEqual(error.completed_actions, ['disable', 'groups']);
    assert.equal(error.failed_action, 'label');
    assert.equal(error.partial, true);
    assert.equal(error.raw_secret, undefined);
    assert.equal(error.body, undefined);
    return true;
  });
  assert.equal(calls, 1);
});

test('partial receipt fields require bounded action identifiers and a real boolean', async () => {
  const bodies = [
    { completed_actions: ['disable', { token: 'private' }], failed_action: '../private', partial: 'true' },
    { completed_actions: Array(1001).fill('disable'), failed_action: 'x'.repeat(82), partial: null },
  ];
  for (const body of bodies) {
    const api = createApiClient({}, async () => json({ error: { code: 'INVALID-CODE' }, ...body }, 500));
    await assert.rejects(api('/admin/accounts/fixture'), error => {
      assert.equal(error.code, '');
      assert.equal(error.completed_actions, undefined);
      assert.equal(error.failed_action, undefined);
      assert.equal(error.partial, undefined);
      return true;
    });
  }
  const api = createApiClient({}, async () => json({ completed_actions: [], partial: false }, 409));
  await assert.rejects(api('/admin/accounts/fixture'), error => {
    assert.deepEqual(error.completed_actions, []);
    assert.equal(error.partial, false);
    return true;
  });
});

test('HTTP 200 stop and partial business receipts stay visible without reinterpretation', async () => {
  const receipt = { stop: true, completed_actions: ['disable'], failed_action: 'label', partial: true };
  let calls = 0;
  const api = createApiClient({}, async () => { calls++; return json(receipt); });
  assert.deepEqual(await api('/admin/accounts/batch', { method: 'POST' }), receipt);
  assert.equal(calls, 1);
});

test('NDJSON progress uses the original parser and requires a final business receipt', async () => {
  const progress = { completed: 1, total: 2, success: 1 };
  const receipt = { preview: false, success: 1, stop: true, results: [{ status: 'success' }, { status: 'skipped' }] };
  const seen = [], requests = [];
  const response = data => new Response(data, { headers: { 'Content-Type': 'application/x-ndjson; charset=utf-8' } });
  const api = createApiClient({}, async (_path, options) => {
    requests.push(options);
    return response([progress, receipt].map(row => JSON.stringify(row)).join('\n'));
  });
  assert.deepEqual(await api('/admin/accounts/import', { method: 'POST', onImportProgress: value => seen.push(value) }), receipt);
  assert.deepEqual(seen, [progress]);
  assert.equal(Object.hasOwn(requests[0], 'onImportProgress'), false);
  const incomplete = createApiClient({}, async () => response(JSON.stringify(progress)));
  await assert.rejects(incomplete('/admin/accounts/import', { onImportProgress: () => {} }), /incomplete_import/);
});

test('non-2xx NDJSON content type still preserves structured errors and partial receipt', async () => {
  let progressCalls = 0;
  const api = createApiClient({}, async () => new Response(JSON.stringify({ error: 'failed', partial: true,
    completed_actions: ['disable'], failed_action: 'groups' }), {
    status: 503, headers: { 'Content-Type': 'application/x-ndjson' },
  }));
  await assert.rejects(api('/admin/accounts/import', { onImportProgress: () => { progressCalls++; } }), error => {
    assert.equal(error.status, 503);
    assert.equal(error.partial, true);
    assert.deepEqual(error.completed_actions, ['disable']);
    return true;
  });
  assert.equal(progressCalls, 0);
});

test('malformed JSON preserves legacy success fallback and numeric HTTP error', async () => {
  assert.deepEqual(await createApiClient({}, async () => new Response('not-json'))('/status'), {});
  await assert.rejects(createApiClient({}, async () => new Response('not-json', { status: 502 }))('/status'),
    error => error.status === 502 && error.message === '502');
});

test('transport and cancellation errors propagate unchanged without replaying writes', async () => {
  for (const error of [new Error('disconnected'), Object.assign(new Error('cancelled'), { name: 'AbortError' })]) {
    let calls = 0;
    const api = createApiClient({}, async () => { calls++; throw error; });
    await assert.rejects(api('/admin/config', { method: 'POST', body: '{}' }), value => value === error);
    assert.equal(calls, 1);
  }
});
