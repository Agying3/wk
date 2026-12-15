import test from 'node:test';
import assert from 'node:assert/strict';
import { CODEARTS_ACCOUNT_MAX_BYTES, CodeArtsAccountImportError, codeArtsAccountImportErrorText, codeArtsAccountImportFile, codeArtsCredentialImportReceipt, codeArtsCredentialImportRequest, codeArtsCredentialPreview } from './codeartsAccountImport.js';

const source = () => ({ format: 'agent2api-account', provider: 'codearts', id: 'SOURCE_ID_PRIVATE', label: 'SOURCE_LABEL_PRIVATE', credentials: { access_token: 'DUMMY_ACCESS_PRIVATE', refresh_token: 'DUMMY_REFRESH_PRIVATE', dpop_key: 'DUMMY_DPOP_PRIVATE' }, enabled: true, groups: ['source'], models: ['source-model'], proxy: 'DUMMY_PROXY_PRIVATE' });
const raw = () => JSON.stringify(source(), null, 2);
const metadata = () => ({ format: 'workbuddy2api-accounts', version: 2, mode: 'metadata', accounts: [{ provider: 'codearts', source_account_id: 'ca_source', label: 'metadata', region: 'cn', groups: [], manual_models: [] }] });
const preview = () => ({ provider: 'codearts', format: 'agent2api-account', mode: 'credentials', label: 'SOURCE_LABEL_PRIVATE', expires_at: '2030-01-01T00:00:00Z', enabled: false, requires_verification: true });
const receipt = () => ({ provider: 'codearts', mode: 'credentials', status: 'success', account_id: 'ca_new', enabled: false, requires_authorization: false, model_refresh_pending: true });

test('file detection keeps credential text exact without promoting source fields into view metadata', () => {
  const text = raw(), result = codeArtsAccountImportFile(text);
  assert.deepEqual(Object.keys(result), ['kind', 'credential_json']); assert.equal(result.kind, 'credentials'); assert.equal(result.credential_json, text);
  const safe = codeArtsAccountImportFile(JSON.stringify(metadata())); assert.equal(safe.kind, 'metadata'); assert.equal('credential_json' in safe, false);
});
test('credential and metadata size limits stay separate and count UTF-8 bytes', () => {
  const envelope = source(), base = JSON.stringify({ ...envelope, padding: '' });
  assert.equal(codeArtsAccountImportFile(JSON.stringify({ ...envelope, padding: 'a'.repeat(CODEARTS_ACCOUNT_MAX_BYTES - base.length) })).kind, 'credentials');
  assert.throws(() => codeArtsAccountImportFile(JSON.stringify({ ...envelope, padding: 'a'.repeat(CODEARTS_ACCOUNT_MAX_BYTES) })), /1 MiB/);
  assert.throws(() => codeArtsAccountImportFile(JSON.stringify({ ...envelope, padding: '华'.repeat(CODEARTS_ACCOUNT_MAX_BYTES / 2) })), /1 MiB/);
  assert.equal(codeArtsAccountImportFile(JSON.stringify({ ...metadata(), padding: 'a'.repeat(CODEARTS_ACCOUNT_MAX_BYTES) })).kind, 'metadata');
  assert.throws(() => codeArtsAccountImportFile(' '.repeat(16 * CODEARTS_ACCOUNT_MAX_BYTES + 1)), /16 MiB/);
});
test('unsupported envelopes and malformed credential JSON produce fixed safe errors', () => {
  for (const value of ['', 'secret invalid json', 'null', '[]', JSON.stringify({ ...source(), provider: 'workbuddy' }), JSON.stringify({ ...source(), format: 'unknown' }), JSON.stringify({ ...metadata(), version: 1 })]) {
    assert.throws(() => codeArtsAccountImportFile(value), CodeArtsAccountImportError);
    try { codeArtsAccountImportFile(value); } catch (error) { assert.doesNotMatch(codeArtsAccountImportErrorText(error), /PRIVATE|secret invalid/); }
  }
});
test('credential preview and import use distinct explicit endpoints and only original text in the body', () => {
  const text = raw();
  for (const operation of ['preview', 'import']) {
    const request = codeArtsCredentialImportRequest(text, operation);
    assert.equal(request.path, '/admin/providers/codearts/accounts/import' + (operation === 'preview' ? '/preview' : ''));
    assert.equal(request.options.method, 'POST'); assert.deepEqual(JSON.parse(request.options.body), { credential_json: text });
  }
  assert.throws(() => codeArtsCredentialImportRequest(text, 'retry'));
  assert.throws(() => codeArtsCredentialImportRequest(JSON.stringify(metadata()), 'import'));
});
test('offline preview returns only safe expiry and fixed state, never source label or ID', () => {
  const result = codeArtsCredentialPreview({ ...preview(), id: 'SOURCE_ID_PRIVATE', token: 'DUMMY_ACCESS_PRIVATE', error: 'PRIVATE' });
  assert.deepEqual(result, { provider: 'codearts', format: 'agent2api-account', mode: 'credentials', enabled: false, requires_verification: true, expires_at: Date.parse('2030-01-01T00:00:00Z') });
  assert.doesNotMatch(JSON.stringify(result), /PRIVATE|label|token/);
});
test('preview rejects wrong provider, readiness claims and malformed timestamps', () => {
  for (const patch of [{ provider: 'workbuddy' }, { format: 'other' }, { mode: 'metadata' }, { enabled: true }, { requires_verification: false }, { label: null }, { expires_at: 'PRIVATE' }, { expires_at: null }]) assert.throws(() => codeArtsCredentialPreview({ ...preview(), ...patch }), /预览回执/);
});
test('import receipt is an explicit new disabled account and filters all extra secret fields', () => {
  const result = codeArtsCredentialImportReceipt({ ...receipt(), label: 'SOURCE_LABEL_PRIVATE', credential: source(), access_token: 'DUMMY_ACCESS_PRIVATE' });
  assert.deepEqual(result, receipt()); assert.doesNotMatch(JSON.stringify(result), /PRIVATE|\"credential\"|label/);
  assert.equal(codeArtsCredentialImportReceipt({ ...receipt(), model_refresh_pending: false }).model_refresh_pending, false);
});
test('partial, other-account and auto-enable receipts require manual list reconciliation', () => {
  for (const value of [null, {}, { ...receipt(), provider: 'workbuddy' }, { ...receipt(), status: 'pending' }, { ...receipt(), account_id: 'SOURCE_ID_PRIVATE' }, { ...receipt(), account_id: ['ca_new'] }, { ...receipt(), enabled: true }, { ...receipt(), requires_authorization: true }, { ...receipt(), model_refresh_pending: null }]) assert.throws(() => codeArtsCredentialImportReceipt(value), /核对账号列表/);
});
test('error codes map only fixed messages and never echo upstream bodies or exception text', () => {
  for (const code of ['codearts_import_invalid', 'codearts_import_expired', 'codearts_import_pending', 'codearts_duplicate_account', 'codearts_unavailable', 'codearts_login_invalid', 'codearts_timeout']) assert.doesNotMatch(codeArtsAccountImportErrorText(Object.assign(new Error('DUMMY_ACCESS_PRIVATE'), { code })), /PRIVATE/);
  assert.match(codeArtsAccountImportErrorText({ code: 'codearts_import_pending', status: 503, account_id: 'DUMMY_ACCESS_PRIVATE' }), /凭据保存结果待核对/);
  assert.match(codeArtsAccountImportErrorText({ code: 'codearts_duplicate_account' }), /已存在/);
  assert.match(codeArtsAccountImportErrorText({ status: 413 }), /1 MiB/);
  assert.doesNotMatch(codeArtsAccountImportErrorText({ code: 'DUMMY_ACCESS_PRIVATE', status: 500, message: 'DUMMY_REFRESH_PRIVATE' }), /PRIVATE/);
});
