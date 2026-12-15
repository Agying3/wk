import test from 'node:test';
import assert from 'node:assert/strict';
import { readImportProgress, raccoonImportLimit, raccoonImportRequest, raccoonPolicyDraft, raccoonFileBody, raccoonImportStep, raccoonReceipt, readRaccoonFiles } from './raccoonImport.js';

const doc = { version: 1, realm: 'raccoon', exported_at: '2026-12-13T13:33:56+08:00', count: 1,
  accounts: [{ uid: '123', nickname: 'Example', access_token: 'synthetic', refresh_token: '', expires_at: 1799700625000,
    client_device_id: '', proxy_slot: 'slot-12', note: '', group: '出售', weight: 1, reserve_credits: null, disabled_models: [] }] };

const file = (body, name = 'fixture.json') => {
  const text = typeof body === 'string' ? body : JSON.stringify(body);
  return { name, size: new TextEncoder().encode(text).length, text: async () => text };
};

test('v1 JSON file keeps the original document and optional group override', async () => {
  const raw = '\ufeff' + JSON.stringify(doc, null, 2);
  const source = await readRaccoonFiles([file(raw)]);
  assert.deepEqual(JSON.parse(raccoonFileBody(source, [])), { document: doc, groups: [] });
  assert.deepEqual(JSON.parse(raccoonFileBody(source, ['sale'])), { document: doc, groups: ['sale'] });
  const replacement = await readRaccoonFiles([file(raw)], true);
  assert.deepEqual(JSON.parse(raccoonFileBody(replacement, [])), { document: doc, groups: [] });
});

test('single account objects and partial row errors reach the server unchanged', async () => {
  const rows = async input => JSON.parse(raccoonFileBody(await readRaccoonFiles([file(input)]), [])).accounts;
  assert.deepEqual(await rows('{"access_token":"a"}'), [{access_token:'a'}]);
  assert.deepEqual(await rows('["a",null,{"access_token":"b"}]'), ['a',null,{access_token:'b'}]);
  assert.equal((await rows(Array(100).fill('a'))).length, 100);
});

test('invalid envelope, size, count and multi-account replacement cannot be submitted', async () => {
  for (const change of [{version: 2}, {realm:'other'}, {count:2}, {accounts:[]}, {accounts:null}]) {
    await assert.rejects(readRaccoonFiles([file({...doc,...change})]));
  }
  for (const raw of ['', '[]', '{', Array(1001).fill('a'), {access_token:'x'.repeat(raccoonImportLimit)}]) {
    await assert.rejects(readRaccoonFiles([file(raw)]));
  }
  await assert.rejects(readRaccoonFiles([file({...doc,count:2,accounts:[...doc.accounts,...doc.accounts]})],true));
});

test('TXT files preserve one JWT per line, including mixed JSON batches', async () => {
  const txt = file('\ufeffaa.bb.cc\r\n  \n dd.ee.ff ', 'fixture.TXT');
  const source = await readRaccoonFiles([txt, file(doc)]);
  assert.deepEqual(JSON.parse(raccoonFileBody(source, [])).documents, [[{access_token:'aa.bb.cc'}, {access_token:'dd.ee.ff'}], doc]);
  assert.equal(source.origins.length, 3);
  await assert.rejects(readRaccoonFiles([txt], true));
  await assert.rejects(readRaccoonFiles([file('aa.bb.cc\nnot a token', 'bad.txt')]), /jwt/);
  await assert.rejects(readRaccoonFiles([file('aa.bb.cc', 'bad.json')]), /json/);
  await assert.rejects(readRaccoonFiles([file('aa.bb.cc\n'.repeat(1001), 'too-many.txt')]), /count/);
  assert.equal((await readRaccoonFiles([file('aa.bb.cc', 'one.txt')], true)).origins.length, 1);
});

test('confirmation transmits the original body and requires a valid preview ID', async () => {
  const body = raccoonFileBody(await readRaccoonFiles([file(doc)]), []);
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
  assert.equal(raccoonFileBody(await readRaccoonFiles([files[0]]), []), JSON.stringify({ document:extended,groups:[] }));
  assert.equal(raccoonFileBody(await readRaccoonFiles([files[1]], true), []), '{"accounts":[' + raw + '],"groups":[]}');
  assert.equal(raccoonImportStep(source.kind, true), '/admin/providers/raccoon/accounts/import/preview');
  assert.equal(raccoonImportStep(source.kind, false), '/admin/providers/raccoon/accounts/import');
});

test('multi-file bounds are cumulative and malformed files cannot silently disappear', async () => {
  const many = file(Array(500).fill('test'));
  assert.equal((await readRaccoonFiles([many, many])).origins.length, 1000);
  for (const files of [[], [many, many, file(doc)], [file(doc), file([])], [file(doc), file('bad')],
    [file(doc), file({...doc, count: 2})], [file({...doc, realm: 'other'})], Array(1001).fill(file(doc)),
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

test('renewal-only mode, group options and checked rows are explicit and bound to preview', async () => {
  const source = await readRaccoonFiles([file(doc)]);
  const updated = JSON.parse(raccoonFileBody(source, ['discard'], '', { updateExisting: true, label: 'ignored' }));
  assert.deepEqual(updated, { document: doc, groups: [], update_existing: true });
  const add = JSON.parse(raccoonFileBody(source, ['sale'], '', { appendGroups: true, label: ' my label ' }));
  assert.equal(add.append_groups, true);
  assert.equal(add.override_label, 'my label');
  const preview = {preview_id:'b'.repeat(64), results:[{status:'new',index:0},{status:'failed',index:1},{status:'new',index:2}]};
  const selected = raccoonImportRequest('body', preview, [2]);
  assert.equal(selected.headers['X-Raccoon-Selection'], '[2]');
  assert.equal(selected.headers['X-Raccoon-Preview'], 'selected.' + preview.preview_id);
  for (const bad of [[],[1],[2,2],[-1],[3]]) assert.throws(() => raccoonImportRequest('body', preview, bad));
});

test('JSONL and TXT account rows keep original large integers and refresh fields', async () => {
  const line = '{"uid":9007199254740993,"access_token":"fixture","refresh_token":"mock"}';
  for (const suffix of ['jsonl','txt']) {
    const src = await readRaccoonFiles([file(line+'\r\n\n'+line,'test.'+suffix)]);
    assert.equal(src.origins.length, 2);
    assert.equal(src.documents[0], '[' + line + ',' + line + ']');
  }
  await assert.rejects(readRaccoonFiles([file(line+'\n{}','bad.jsonl')]));
});

test('progress survives split UTF-8, early stop, and requires a final receipt', async () => {
  const first = { completed: 1, total: 3, success: 0 };
  const receipt = { preview: false, success: 0, results: [{ status: 'failed', groups: ['中文'] }, { status: 'skipped' }, { status: 'skipped' }] };
  const bytes = new TextEncoder().encode([first, receipt].map(v => JSON.stringify(v)).join('\n'));
  const seen = [];
  const body = new ReadableStream({ start(c) { for (const b of bytes) c.enqueue(new Uint8Array([b])); c.close(); } });
  assert.deepEqual(await readImportProgress({ body }, v => seen.push(v)), receipt);
  assert.deepEqual(seen, [first]);
  await assert.rejects(readImportProgress(new Response(JSON.stringify(first)), () => {}), /incomplete_import/);
  await assert.rejects(readImportProgress(new Response(JSON.stringify({ ...first, completed: 2 })), () => {}), /invalid_import_progress/);
});
