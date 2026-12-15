import test from 'node:test';
import assert from 'node:assert/strict';
import { raccoonImportBody, raccoonImportLimit, raccoonImportRequest, raccoonPolicyDraft, raccoonFileBody, raccoonImportStep, raccoonReceipt, readRaccoonFiles } from './raccoonImport.js';

const doc = { version: 1, realm: 'raccoon', exported_at: '2026-12-13T13:33:56+08:00', count: 1,
  accounts: [{ uid: '123', nickname: 'Example', access_token: 'synthetic', refresh_token: '', expires_at: 1799700625000,
    client_device_id: '', proxy_slot: 'slot-12', note: '', group: '出售', weight: 1, reserve_credits: null, disabled_models: [] }] };

test('file and pasted v1 exports retain the source document and optional group override', () => {
  const raw = '\ufeff' + JSON.stringify(doc, null, 2);
  assert.deepEqual(JSON.parse(raccoonImportBody(raw)), { document: doc, groups: [] });
  assert.deepEqual(JSON.parse(raccoonImportBody(raw, ['sale'])), { document: doc, groups: ['sale'] });
  assert.deepEqual(JSON.parse(raccoonImportBody(raw, ['sale'], true)), { document: doc, groups: [] });
  const duplicate = '{"uid":9007199254740993,"uid":"bad"}';
  assert.ok(raccoonImportBody(duplicate).includes(duplicate));
});
test('existing input modes and partial row errors reach the server', () => {
  const rows = input => JSON.parse(raccoonImportBody(input)).accounts;
  assert.deepEqual(rows('a\r\n \n b '), [{access_token:'a'}, {access_token:'b'}]);
  assert.deepEqual(rows('{"access_token":"a"}'), [{access_token:'a'}]);
  assert.deepEqual(rows('["a",null,{"access_token":"b"}]'), ['a',null,{access_token:'b'}]);
  assert.equal(rows('a\n'.repeat(100)).length, 100);
});
test('invalid envelope, size, count and multi-account replacement cannot be submitted', () => {
  for (const change of [{version: 2}, {realm:'other'}, {count:2}, {accounts:[]}, {accounts:null}]) {
    assert.throws(() => raccoonImportBody(JSON.stringify({...doc,...change})));
  }
  for (const raw of ['', '[]', '{', 'a\n'.repeat(101), 'x'.repeat(raccoonImportLimit)]) assert.throws(() => raccoonImportBody(raw));
  assert.throws(() => raccoonImportBody(JSON.stringify({...doc,count:2,accounts:[...doc.accounts,...doc.accounts]}),[],true));
});

test('confirmation transmits the original body and requires a valid preview ID', () => {
  const body = raccoonImportBody(JSON.stringify(doc));
  const preview_id = 'a'.repeat(64);
  assert.equal(raccoonImportRequest(body).headers['X-Raccoon-Preview'], undefined);
  const confirm = raccoonImportRequest(body, { preview_id });
  assert.equal(confirm.headers['X-Raccoon-Preview'], preview_id);
  assert.equal(confirm.body, body);
  assert.throws(() => raccoonImportRequest(body, {}));
  assert.throws(() => raccoonImportRequest(body, { preview_id: 'bad' }));
});

test('scheduling draft preserves zero and only sends local settings and revision', () => {
  const account = { policy_revision: 'v', weight: 2, reserve_credits: 0, disabled_models: ['demo'], label: 'unchanged' };
  const draft = raccoonPolicyDraft(account);
  assert.deepEqual(draft, { policy_revision: 'v', weight: 2, reserve_credits: 0, disabled_models: ['demo'] });
  draft.disabled_models.push('another');
  assert.deepEqual(account.disabled_models, ['demo']);
  assert.deepEqual(raccoonPolicyDraft({ policy_revision: 'v' }), { policy_revision: 'v', weight: 1, reserve_credits: null, disabled_models: [] });
});

const file = (body, name = 'fixture.json') => {
  const text = typeof body === 'string' ? body : JSON.stringify(body);
  return { name, size: new TextEncoder().encode(text).length, text: async () => text };
};

test('multi-file v1, account and array inputs keep order, private file names, exact numbers and duplicate keys', async () => {
  const extended = { ...doc, accounts: [{ ...doc.accounts[0], phone: '00000000000', device_state: 'test-state', points: 1234 }] };
  const raw = '{"uid":9007199254740993,"uid":"duplicate"}';
  const files = [file('\ufeff' + JSON.stringify(extended)), file(raw), file(['a', 'b'])];
  const source = await readRaccoonFiles(files);
  assert.deepEqual(source.origins, [{ file: 1, row: 1 }, { file: 2, row: 1 }, { file: 3, row: 1 }, { file: 3, row: 2 }]);
  const body = raccoonFileBody(source, ['sale']);
  assert.ok(body.includes(raw));
  assert.ok(!body.includes('fixture.json'));
  assert.deepEqual(JSON.parse(body), { documents: [extended, [JSON.parse(raw)], ['a', 'b']], groups: ['sale'] });
  assert.equal(raccoonFileBody(await readRaccoonFiles([files[0]]), []), raccoonImportBody(JSON.stringify(extended)));
  assert.equal(raccoonFileBody(await readRaccoonFiles([files[1]], true), []), raccoonImportBody(raw, [], true));
  assert.equal(raccoonImportStep(source.kind, true), '/admin/providers/raccoon/accounts/import/preview');
  assert.equal(raccoonImportStep(source.kind, false), '/admin/providers/raccoon/accounts/import');
});

test('multi-file bounds are cumulative and malformed files cannot silently disappear', async () => {
  const many = file(Array(50).fill('test'));
  assert.equal((await readRaccoonFiles([many, many])).origins.length, 100);
  for (const files of [[], [many, many, file(doc)], [file(doc), file([])], [file(doc), file('bad')],
    [file(doc), file({...doc, count: 2})], [file({...doc, realm: 'other'})], Array(101).fill(file(doc)),
    [{...file(doc), size: raccoonImportLimit}, file(doc)]]) {
    await assert.rejects(readRaccoonFiles(files));
  }
  await assert.rejects(readRaccoonFiles([file(doc), file(doc)], true));
  await assert.rejects(readRaccoonFiles([many], true));
});

test('one picker routes encrypted and metadata bundles separately and preserves their confirmation contracts', async () => {
  const bundle = { format: 'workbuddy2api-raccoon', version: 1, salt: 's', nonce: 'n', ciphertext: 'fixture' };
  const meta = { format: 'workbuddy2api-accounts', version: 2, mode: 'metadata', accounts: [{provider:'raccoon',source_account_id:'rc_fixture'}] };
  const encrypted = await readRaccoonFiles([file(bundle)]);
  assert.equal(encrypted.kind, 'encrypted');
  assert.deepEqual(JSON.parse(raccoonFileBody(encrypted, ['sale'], 'fixture password')), { bundle, groups: ['sale'], password: 'fixture password' });
  assert.equal(raccoonImportStep(encrypted.kind, true), '/admin/providers/raccoon/accounts/transfer/preview');
  assert.equal(raccoonImportStep(encrypted.kind, false), '/admin/providers/raccoon/accounts/transfer/import');
  const metadata = await readRaccoonFiles([file(meta)]);
  assert.deepEqual(JSON.parse(raccoonFileBody(metadata, ['ignored'])), {document:meta});
  assert.equal(raccoonImportStep(metadata.kind, true), '/admin/accounts/import/preview/v2');
  assert.equal(raccoonImportStep(metadata.kind, false), '/admin/accounts/import/v2');
  const reply = { version:2, mode:'metadata', results:[{status:'ready',source_account_id:'rc_fixture'},{status:'failed'}] };
  const preview = raccoonReceipt(reply, metadata.kind, true);
  assert.equal(preview.success, 1);
  assert.equal(preview.results[0].account_id, 'rc_fixture');
  assert.equal(raccoonReceipt({...reply,results:[{status:'success'}]},metadata.kind,false).success,1);
  assert.throws(() => raccoonReceipt({preview:true,results:[{}]}, 'encrypted', true));
  for (const item of [bundle, meta]) {
    await assert.rejects(readRaccoonFiles([file(doc), file(item)]));
    await assert.rejects(readRaccoonFiles([file(item)], true));
  }
  await assert.rejects(readRaccoonFiles([file({...meta,accounts:[{provider:'codearts'}]})]));
  await assert.rejects(readRaccoonFiles([file({...bundle, nonce:''})]));
});
