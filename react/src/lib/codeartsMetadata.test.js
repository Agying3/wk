import test from 'node:test';
import assert from 'node:assert/strict';
import { codeArtsMetadataDocument, codeArtsMetadataExportRequest, codeArtsMetadataImportRequest, codeArtsMetadataPreviewRequest, codeArtsMetadataReceipt, codeArtsStagedLoginRequest } from './codeartsMetadata.js';

const entry = { provider: 'codearts', source_account_id: 'ca_source', label: 'source', region: 'cn', groups: ['ca-users'], manual_models: ['native-model'] };
const document = () => ({ format: 'workbuddy2api-accounts', version: 2, mode: 'metadata', created_at: '2030-01-01T00:00:00Z', accounts: [{ ...entry, groups: [...entry.groups], manual_models: [...entry.manual_models] }] });
test('v2 metadata allowlist excludes every credential, permission cache and local reference', () => {
  const source = document(); source.token = 'private'; Object.assign(source.accounts[0], { credential_ref: 'private', access_token: 'private', refresh_token: 'private', discovered_models: [{ id: 'private' }], enabled: true });
  const safe = codeArtsMetadataDocument(source);
  assert.doesNotMatch(JSON.stringify(safe), /private|credential_ref|discovered_models|enabled/); assert.deepEqual(safe.accounts[0], entry);
});
test('v1 WorkBuddy and malformed v2 documents cannot enter CodeArts metadata routes', () => {
  for (const value of [{ ...document(), version: 1 }, { ...document(), mode: 'credentials' }, { ...document(), accounts: [] }, { ...document(), accounts: [{ ...entry, provider: 'workbuddy' }] }, { ...document(), accounts: [entry, entry] }, { ...document(), accounts: [{ ...entry, groups: ['default'] }] }, { ...document(), accounts: [{ ...entry, manual_models: ['vendor/model'] }] }]) assert.throws(() => codeArtsMetadataDocument(value));
});
test('metadata export includes only explicit CodeArts account refs', () => {
  const request = codeArtsMetadataExportRequest([{ provider: 'codearts', account_id: 'ca_source', credential_ref: 'private' }]);
  assert.equal(request.path, '/admin/accounts/export/v2'); assert.deepEqual(JSON.parse(request.options.body), { accounts: [{ provider: 'codearts', account_id: 'ca_source' }] });
  assert.throws(() => codeArtsMetadataExportRequest([{ provider: 'workbuddy', account_id: 'ca_source' }]));
});
test('preview and import stay separate and selection refers to source account ID', () => {
  const refs = [{ provider: 'codearts', account_id: 'ca_source' }], source = document();
  const preview = codeArtsMetadataPreviewRequest(source), apply = codeArtsMetadataImportRequest(source, refs);
  assert.equal(preview.path, '/admin/accounts/import/preview/v2'); assert.equal(apply.path, '/admin/accounts/import/v2');
  assert.equal('accounts' in JSON.parse(preview.options.body), false); assert.deepEqual(JSON.parse(apply.options.body).accounts, refs);
});
test('receipts report staged target ID and never include secret errors', () => {
  const receipt = codeArtsMetadataReceipt({ version: 2, mode: 'metadata', credentials_included: false, requires_authorization: true, results: [{ provider: 'codearts', source_account_id: 'ca_source', account_id: 'ca_target', status: 'success', enabled: false, requires_authorization: true, token: 'private', code: 'secret=private' }] });
  assert.equal(receipt.credentials_excluded, true); assert.equal(receipt.results[0].account_id, 'ca_target'); assert.equal(receipt.results[0].enabled, false); assert.doesNotMatch(JSON.stringify(receipt), /private/);
});
test('staged metadata login binds authorization without altering ordinary login', () => {
  assert.deepEqual(codeArtsStagedLoginRequest('http://127.0.0.1:18686/oauth/callback', 'ca_target'), { provider: 'codearts', redirect_uri: 'http://127.0.0.1:18686/oauth/callback', metadata_id: 'ca_target' });
  assert.throws(() => codeArtsStagedLoginRequest('http://127.0.0.1:18686/oauth/callback', '../target'));
});
test('metadata label bounds match the backend byte limit for multilingual labels', () => {
  assert.equal(codeArtsMetadataDocument({ ...document(), accounts: [{ ...entry, label: 'a'.repeat(200) }] }).accounts[0].label.length, 200);
  assert.throws(() => codeArtsMetadataDocument({ ...document(), accounts: [{ ...entry, label: '华'.repeat(67) }] }));
});
