import test from 'node:test';
import assert from 'node:assert/strict';
import { codeArtsAccountDraft, codeArtsAccountUpdate, codeArtsAccountView, codeArtsAuthorizationResult, codeArtsAuthorizeURL, codeArtsCallbackRequest, codeArtsErrorText, codeArtsKeyRequest, codeArtsLoginRequest, codeArtsModelMetadata, codeArtsModelRefreshRequest, codeArtsSession, codeArtsSnapshot, parseCodeArtsModels } from './codearts.js';

test('validates loopback authorization and strips provider prefix from model IDs', () => {
  assert.deepEqual(codeArtsLoginRequest('http://127.0.0.1:18686/oauth/callback'), { provider: 'codearts', redirect_uri: 'http://127.0.0.1:18686/oauth/callback' });
  assert.deepEqual(parseCodeArtsModels('codearts/model-a\nmodel-b, model-a'), ['model-a', 'model-b']);
  assert.throws(() => codeArtsLoginRequest('https://evil.example/oauth/callback'), /本地/);
  assert.throws(() => parseCodeArtsModels('vendor/model-a'), /斜杠/);
  assert.throws(() => parseCodeArtsModels('a'.repeat(161)), /160/);
  assert.throws(() => parseCodeArtsModels('华'.repeat(54)), /160/);
});

test('requires the same loopback callback and supports the native portal continuation', () => {
  const session = codeArtsSession({ session_id: 's1', authorize_url: 'https://codearts.huaweicloud.com/portal/authorize?x=1', expires_in: 120 }, 'http://127.0.0.1:18686/oauth/callback');
  assert.equal(codeArtsCallbackRequest(session, 'http://127.0.0.1:18686/oauth/callback?code=x').session_id, 's1');
  assert.throws(() => codeArtsCallbackRequest(session, 'http://127.0.0.1:18687/oauth/callback?code=x'), /不一致/);
  assert.deepEqual(codeArtsAuthorizationResult({ status: 'continue', next_url: 'https://codearts.huaweicloud.com/portal/authorize?next=1' }), { state: 'continue', authorize_url: 'https://codearts.huaweicloud.com/portal/authorize?next=1' });
  assert.deepEqual(codeArtsAuthorizationResult({ status: 'done', account_id: 'ca_abc' }), { state: 'done', account_id: 'ca_abc' });
});

test('sanitizes account snapshots and refuses default group or unsafe IDs', () => {
  const snapshot = codeArtsSnapshot({ enabled: true, available: false, accounts: [{ account_id: 'ca_a', enabled: true, credential_ref: 'codearts/accounts/ca_a', models: [{ id: 'm' }], groups: ['ops', 'default'], status: 'ready' }] });
  assert.equal(snapshot.accounts.length, 1); assert.deepEqual(snapshot.accounts[0].models, ['m']); assert.deepEqual(snapshot.accounts[0].groups, ['ops']);
  assert.deepEqual(codeArtsAccountUpdate({ label: 'demo', models: ['m'], groups: ['ops'] }), { label: 'demo', models: ['m'], groups: ['ops'] });
  assert.throws(() => codeArtsAccountUpdate({ groups: ['default'] }), /default/);
  assert.throws(() => codeArtsSnapshot({ accounts: [{ account_id: 'uid-old' }] }), /标识/);
});

test('maps only fixed HTTP error messages and never returns server error text', () => {
  assert.equal(codeArtsErrorText(Object.assign(new Error('AK secret'), { status: 401 })), '管理员认证已失效，请重新解锁控制台。');
  assert.doesNotMatch(codeArtsErrorText(Object.assign(new Error('refresh_token=secret'), { status: 500 })), /secret/);
});

test('new keys explicitly request codearts only and never join default', () => {
  assert.deepEqual(codeArtsKeyRequest('test', 'ca-users'), { name: 'test', group: 'ca-users', providers: ['codearts'] });
  assert.throws(() => codeArtsKeyRequest('test', 'default'), /独立分组/);
  assert.throws(() => codeArtsKeyRequest('test', ''), /独立分组/);
});

test('rejects external continuation links and expired authorization sessions', () => {
  assert.throws(() => codeArtsAuthorizeURL('https://codearts.huaweicloud.com.evil.example/portal/authorize'), /链接无效/);
  assert.throws(() => codeArtsAuthorizeURL('javascript:alert(1)'), /链接无效/);
  assert.throws(() => codeArtsAuthorizeURL('https://user:pass@codearts.huaweicloud.com/portal/authorize'), /链接无效/);
  assert.equal(codeArtsAuthorizationResult({ status: 'pending', ok: true, account_id: 'ca_a' }).state, 'pending');
  assert.throws(() => codeArtsCallbackRequest({ session_id: 's', expires_at: 1, redirect_uri: 'http://127.0.0.1:18686/oauth/callback' }, 'http://127.0.0.1:18686/oauth/callback?code=x'), /过期/);
});

test('legacy account models remain editable manual models without inventing discovery', () => {
  const account = codeArtsAccountView({ account_id: 'ca_legacy', models: ['b', { id: 'a' }, 'b'], groups: ['ca-users'] });
  assert.deepEqual(account.manual_models, ['a', 'b']);
  assert.deepEqual(account.discovered_models, []);
  const draft = codeArtsAccountDraft(account);
  assert.equal(draft.manual_models, 'a\nb');
  assert.deepEqual(codeArtsAccountUpdate(draft).models, ['a', 'b']);
});

test('normalizes discovered metadata, bounded errors and timestamps without losing a retained catalog', () => {
  const account = codeArtsAccountView({ account_id: 'ca_auto', manual_models: ['manual'], models: ['auto', 'manual'],
    discovered_models: [{ id: 'auto', context_window: 32000, max_tokens: 8192 }, { id: 'auto' }, { native_id: 'extra' }, { id: '../bad' }],
    model_discovery: { status: 'failed', last_attempt: '2026-12-09T01:00:00Z', last_success: 1796760000, next_refresh: '2026-12-09T02:00:00Z', error_code: 'refresh_token=private' } });
  assert.deepEqual(account.models, ['auto', 'extra', 'manual']);
  assert.deepEqual(account.manual_models, ['manual']);
  assert.deepEqual(account.discovered_models, [{ id: 'auto', context_length: 32000, max_output_tokens: 8192 }, { id: 'extra', context_length: 0, max_output_tokens: 0 }]);
  assert.equal(account.model_discovery.status, 'failed');
  assert.equal(account.model_discovery.last_attempt, Date.parse('2026-12-09T01:00:00Z'));
  assert.equal(account.model_discovery.last_success, 1796760000000);
  assert.equal(account.model_discovery.next_refresh, Date.parse('2026-12-09T02:00:00Z'));
  assert.equal(account.model_discovery.error_code, '');
  const partial = codeArtsModelMetadata({ model_discovery: { status: 'partial', error_code: 'partial_failure' } });
  assert.equal(partial.model_discovery.status, 'partial');
  assert.equal(partial.model_discovery.error_code, 'partial_failure');
  assert.equal(codeArtsModelMetadata({ model_discovery: { status: '' } }).model_discovery.status, 'unknown');
});

test('manual edits never copy discovered models and an empty manual list clears only manual content', () => {
  const account = codeArtsAccountView({ account_id: 'ca_auto', label: 'auto account', models: ['auto', 'manual'], manual_models: ['manual'], discovered_models: [{ id: 'auto' }], groups: ['ca-users'] });
  const draft = codeArtsAccountDraft(account);
  assert.equal(draft.manual_models, 'manual');
  assert.deepEqual(codeArtsAccountUpdate({ ...draft, manual_models: '' }).models, []);
  assert.deepEqual(account.discovered_models.map(model => model.id), ['auto']);
  const autoOnly = codeArtsAccountView({ account_id: 'ca_empty', models: ['auto'], manual_models: [], discovered_models: ['auto'] });
  assert.equal(codeArtsAccountDraft(autoOnly).manual_models, '');
  assert.deepEqual(codeArtsAccountUpdate(codeArtsAccountDraft(autoOnly)).models, []);
  // Transitional snapshots with a discovery field also avoid reclassifying
  // those IDs as manual merely because manual_models has not been backfilled.
  assert.deepEqual(codeArtsModelMetadata({ models: ['auto', 'manual'], discovered_models: ['auto'] }).manual_models, ['manual']);
});

test('manual catalog refresh is a single explicit account POST without credentials or a request body', () => {
  assert.deepEqual(codeArtsModelRefreshRequest('ca_disabled'), { path: '/admin/providers/codearts/accounts/ca_disabled/models/refresh', options: { method: 'POST' } });
  assert.throws(() => codeArtsModelRefreshRequest('../other'), /标识无效/);
});

test('missing in-flight counts stay unknown and staged OAuth retains the explicit metadata ID', () => {
  assert.equal(codeArtsAccountView({ account_id: 'ca_a' }).in_flight, null);
  assert.equal(codeArtsAccountView({ account_id: 'ca_a', in_flight: 0 }).in_flight, 0);
  assert.deepEqual(codeArtsLoginRequest('http://127.0.0.1:18686/oauth/callback', 'ca_target'), { provider: 'codearts', redirect_uri: 'http://127.0.0.1:18686/oauth/callback', metadata_id: 'ca_target' });
});
test('provider status exposes only declared parameter handling and conservative scheduling metadata', () => {
  const snapshot = codeArtsSnapshot({ accounts: [], parameter_compatibility: [{ parameter: 'max_completion_tokens', wire_parameter: 'max_tokens', handling: 'alias', token: 'private' }, { parameter: 'response_format', handling: 'rejected' }, { parameter: 'private', handling: 'token=private' }], scheduling: { bounded_queue: true, affinity: true, soft_reservation: true, temporary_borrowing: 'unavailable', borrowing_reason: 'private' } });
  assert.deepEqual(snapshot.parameter_compatibility, [{ parameter: 'max_completion_tokens', wire_parameter: 'max_tokens', handling: 'alias' }, { parameter: 'response_format', wire_parameter: '', handling: 'rejected' }]);
  assert.equal(snapshot.scheduling.temporary_borrowing, 'unavailable'); assert.doesNotMatch(JSON.stringify(snapshot), /private/);
  assert.equal(codeArtsSnapshot({ accounts: [] }).scheduling.temporary_borrowing, 'unknown');
});
