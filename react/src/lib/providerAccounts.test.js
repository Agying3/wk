import test from 'node:test';
import assert from 'node:assert/strict';
import { accountPolicyDraft, raccoonSummary, raccoonRenewalLabel, raccoonDetailSections, codeArtsDetailSections, compatibleProviderGroups, filterProviderAccounts, normalizeDiscoveredModelMetadata, providerAccountCSV, providerAccountKey, providerAccountPath, providerAccountReason, providerAccountsSnapshot, providerAccountState, providerAccountView, providerTime, runProviderAccountBatch, supportsAccountAction, workBuddyOnly } from './providerAccounts.js';

const wb = (id = 'same', extra = {}) => providerAccountView({ provider: 'workbuddy', account_id: id, enabled: true, groups: ['default'], in_flight: 0, ...extra });
const ca = (id = 'ca_same', extra = {}) => providerAccountView({ provider: 'codearts', account_id: id, enabled: false, groups: [], ...extra });
const filters = { search: '', provider: 'all', status: 'all', region: 'all', group: 'all', expiry: 'all' };
const receipt = accounts => ({ results: accounts.map(ref => ({ ...ref, status: 'success', detail: 'saved', retryable: false })) });

test('Raccoon distinguishes automatic restriction recovery from manual disable', () => {
  const a = providerAccountView({ provider: 'raccoon', account_id: 'test', enabled: false, disabled_reason: 'account_restricted', availability_reason: 'disabled', restriction_code: '200109', next_recovery_at: 1800000000 });
  assert.equal(providerAccountState(a), 'disabled');
  assert.equal(providerAccountReason(a), '上游受限（200109），等待自动检查');
  assert.match(providerAccountReason({ ...a, next_recovery_at: 0, credential_status: 'reauthorize_required' }), /需更新授权/);
  assert.equal(providerAccountReason({ ...a, disabled_reason: 'manual' }), '管理员手动停用');
});

test('composite account identities never collide and provider must be explicit', () => {
  const a = wb('ca_same'), b = ca('ca_same');
  assert.notEqual(a.key, b.key);
  assert.deepEqual([a.uid, b.uid], ['ca_same', undefined]);
  assert.equal(providerAccountPath(a), '/admin/accounts/workbuddy/ca_same');
  assert.equal(providerAccountPath(b), '/admin/accounts/codearts/ca_same');
  assert.throws(() => providerAccountKey({ account_id: 'ca_same' }));
  assert.throws(() => providerAccountKey({ provider: 'other', account_id: 'ca_same' }));
  assert.equal(providerAccountPath(wb('a/b?')), '/admin/accounts/workbuddy/a%2Fb%3F');
});
test('unknown in-flight and failed membership do not become zero or default', () => {
  for (const value of [null, undefined, -1, '0', NaN, 1.5]) assert.equal(ca('ca_a', { in_flight: value }).in_flight, null);
  assert.equal(ca('ca_a', { in_flight: 0 }).in_flight, 0);
  assert.equal(ca('ca_a', { in_flight: 3 }).in_flight, 3);
  assert.deepEqual(ca('ca_a', { groups: ['default', 'ca-users'] }).groups, ['ca-users']);
  assert.deepEqual(wb('u', { groups: null, groups_error: 'group_store_unavailable' }).groups, []);
  assert.equal(wb('u', { groups: null }).groups_known, false);
});
test('one provider failure preserves other rows and renders no raw error body', () => {
  const body = providerAccountsSnapshot({ accounts: [wb('u')], providers: { workbuddy: { configured: true, available: true }, codearts: { configured: true, available: false, error: { code: 'secret-token', message: 'private' } } }, partial: true });
  assert.equal(body.accounts.length, 1); assert.equal(body.providers.codearts.failed, true); assert.equal(body.providers.codearts.enabled, true);
  assert.doesNotMatch(JSON.stringify(body.providers), /secret|private/);
  assert.throws(() => providerAccountsSnapshot({ accounts: [wb('u'), wb('u')], providers: {} }));
});
test('CodeArts availability is authoritative and disabled accounts stay disabled', () => {
  for (const [availability, expected] of [['available', 'healthy'], ['cooldown', 'cooling'], ['model_blocked', 'model_cooling'], ['unavailable', 'unavailable'], ['', 'unknown']]) assert.equal(providerAccountState(ca('ca_a', { enabled: true, state: 'ready', availability })), expected);
  assert.equal(providerAccountState(ca('ca_a', { availability: 'available' })), 'disabled');
  assert.doesNotMatch(providerAccountReason(ca('ca_a', { availability_reason: 'refresh_token=secret' })), /secret/);
});
test('actions retain WB-only operations while CA uses backend capabilities', () => {
  const a = wb('u', { capabilities: { actions: ['enable', 'disable'] } });
  assert.equal(supportsAccountAction(a, 'checkin'), true);
  assert.equal(supportsAccountAction(ca('ca_a', { capabilities: { actions: ['enable'], manual_models: true } }), 'models'), true);
  assert.equal(supportsAccountAction(ca(), 'checkin'), false);
  assert.equal(workBuddyOnly([a, ca()]), false); assert.equal(workBuddyOnly([]), false); assert.equal(workBuddyOnly([a]), true);
});
test('provider filters and group compatibility never infer CA default membership', () => {
  const accounts = [wb('u'), ca('ca_a'), ca('ca_b', { groups: ['ca-users'] }), ca('ca_c', { groups: null })];
  assert.deepEqual(filterProviderAccounts(accounts, { ...filters, provider: 'codearts', group: '__unassigned' }).map(a => a.account_id), ['ca_a']);
  assert.deepEqual(filterProviderAccounts(accounts, { ...filters, group: 'default' }).map(a => a.account_id), ['u']);
  const groups = [{ name: 'default', region: 'all' }, { name: 'cn', region: 'cn' }, { name: 'global', region: 'global' }, { name: 'all', region: 'all' }];
  assert.deepEqual(compatibleProviderGroups(groups, accounts.slice(0, 2)).map(g => g.name), ['cn', 'all']);
  assert.deepEqual(compatibleProviderGroups(groups, [wb('g', { region: 'global' })]).map(g => g.name), ['default', 'global', 'all']);
});
test('mixed batches freeze targets, deduplicate composite refs and send one hundred per chunk', async () => {
  const refs = Array.from({ length: 101 }, (_, n) => ({ provider: n % 2 ? 'codearts' : 'workbuddy', account_id: 'ca_' + n }));
  refs.push({ ...refs[0] }); const calls = [];
  const rows = await runProviderAccountBatch(refs, async chunk => { calls.push(chunk); refs.push({ provider: 'workbuddy', account_id: 'later' }); return receipt(chunk); });
  assert.deepEqual(calls.map(chunk => chunk.length), [100, 1]); assert.equal(rows.length, 101); assert.equal(rows.some(row => row.account_id === 'later'), false);
});
test('ambiguous or cross-provider receipts stop later writes with no automatic replay', async () => {
  const refs = Array.from({ length: 101 }, (_, n) => ({ provider: 'codearts', account_id: 'ca_' + n }));
  for (const mode of ['network', 'cross-provider', 'missing']) {
    let calls = 0;
    const rows = await runProviderAccountBatch(refs, async chunk => { calls++; if (mode === 'network') throw new Error('secret'); const response = receipt(chunk); if (mode === 'missing') response.results.pop(); else response.results[0].provider = 'workbuddy'; return response; });
    assert.equal(calls, 1); assert.equal(rows.filter(row => row.status === 'failed').length, 100); assert.equal(rows.at(-1).status, 'cancelled'); assert.doesNotMatch(JSON.stringify(rows), /secret/);
  }
});
test('batch cancellation drains a submitted chunk and does not send remaining refs', async () => {
  let stop = false, calls = 0;
  const rows = await runProviderAccountBatch(Array.from({ length: 102 }, (_, i) => ({ provider: 'workbuddy', account_id: 'u' + i })), async refs => { calls++; stop = true; return receipt(refs); }, { cancelled: () => stop });
  assert.equal(calls, 1); assert.equal(rows.filter(row => row.status === 'cancelled').length, 2);
});
test('server stop receipts preserve mixed-provider success and identify unattempted accounts', async () => {
  const refs = Array.from({ length: 101 }, (_, i) => ({ provider: i % 2 ? 'codearts' : 'workbuddy', account_id: 'ca_' + i }));
  let calls = 0; const reported = [];
  const rows = await runProviderAccountBatch(refs, async chunk => {
    calls++;
    return { stop: true, results: chunk.map((ref, i) => ({ ...ref, status: i === 0 ? 'success' : i === 1 ? 'failed' : 'skipped', detail: i === 0 ? 'saved' : i === 1 ? 'account_store_unavailable' : 'batch_stopped', code: i === 0 ? '' : i === 1 ? 'account_store_unavailable' : 'batch_stopped', retryable: i > 0 })) };
  }, { onResult: row => reported.push(row) });
  assert.equal(calls, 1); assert.equal(rows.length, 101); assert.deepEqual(reported, rows);
  assert.equal(rows[0].status, 'success'); assert.equal(rows[0].detail, 'saved');
  assert.equal(rows[1].status, 'failed'); assert.equal(rows[1].code, 'account_store_unavailable');
  assert.equal(rows.filter(row => row.status === 'failed').length, 1);
  assert.equal(rows.filter(row => row.status === 'cancelled').length, 99);
  assert.equal(rows[2].code, 'batch_stopped'); assert.equal(rows[2].retryable, true);
  assert.equal(rows[2].key, providerAccountKey(refs[2])); assert.match(rows[2].detail, /未执行/);
  assert.equal(rows.at(-1).detail, '未提交');
});
test('safe detail sections never enumerate credential or arbitrary error payloads', () => {
  const account = ca('ca_a', { credential_status: 'ready', refresh_status: 'idle' });
  const sections = codeArtsDetailSections({ access_token: 'private', unknown: 'private', credential: { refresh_token: 'private' }, last_error: { detail: 'private' } }, account);
  assert.doesNotMatch(JSON.stringify(sections), /private/);
  assert.match(providerAccountCSV([ca('ca_a', { name: '=formula' })]), /'=formula/);
});
test('model capabilities keep three states and unknown current pricing without deriving ratios', () => {
  const models = normalizeDiscoveredModelMetadata([{ id: 'Vision', context_window: 32000, max_tokens: 2048, metadata_observed_at: '2030-01-01T00:00:00Z', capabilities: { images: { state: 'supported', source: 'builtin.supports_images', observed_at: '2030-01-01T00:00:00Z' }, audio: { state: 'invented' } }, pricing: { source: 'builtin', current_rate_confirmed: false, credit: [{ ratio_display: '0.2', time_slot_id: 'off_peak' }], time_slots: { off_peak: { timezone: 'Asia/Shanghai', schedule: '0 22 * * *', duration: 8, timeunit: 'hour', default: false } } } }]);
  assert.equal(models[0].capabilities.images.state, 'supported'); assert.equal(models[0].capabilities.audio.state, 'unknown'); assert.equal(models[0].capabilities.tools.state, 'unknown');
  assert.equal(models[0].pricing.current_rate_confirmed, false); assert.equal(models[0].pricing.current_ratio_display, ''); assert.equal(models[0].pricing.credit[0].ratio_display, '0.2');
  assert.equal(models[0].max_tokens, 2048);
});
test('zero and Go zero timestamps remain unknown', () => {
  for (const value of [null, undefined, '', 0, -1, '0001-01-01T00:00:00Z', 'bad']) assert.equal(providerTime(value), null);
  assert.equal(providerTime(1900000000), 1900000000000);
});

test('Raccoon renewal capabilities and recovery diagnostics are independent', () => {
  const base = {provider:'raccoon',account_id:'test',enabled:true,groups:[],renewable:true,capabilities:{actions:['keepalive']}};
  const a = providerAccountView(base);
  assert.equal(supportsAccountAction(a,'keepalive'),true);
  assert.equal(supportsAccountAction(a,'checkin'),false);
  const detail = changes => Object.fromEntries(raccoonDetailSections({...a,...changes})[0].rows.map(({key,value}) => [key,value]));
  assert.match(detail({}).renewal, /10 分钟/);
  assert.match(detail({renew_error:'refresh_uncertain'}).renewal, /停止重试/);
  assert.match(detail({renewable:false}).renewal, /手动更新/);
  assert.match(detail({enabled:false}).renewal, /暂停/);
  assert.match(detail({recovery_error:'invalid_request',recovery_status:422}).recovery, /422/);
});

test('Raccoon renewal filters never include WorkBuddy or CodeArts', () => {
  const base = {provider:'raccoon',account_id:'one',enabled:true,groups:[]};
  const plain = providerAccountView(base);
  const rotating = providerAccountView({...base,account_id:'two',renewable:true});
  const rejected = providerAccountView({...base,account_id:'three',renewable:true,renew_error:'refresh_rejected'});
  const list = [wb(),ca(),plain,rotating,rejected];
  assert.equal(raccoonRenewalLabel(plain),'仅手动更新');
  assert.equal(raccoonRenewalLabel(rotating),'自动续期');
  assert.equal(raccoonRenewalLabel(rejected),'需更新授权');
  assert.deepEqual(filterProviderAccounts(list,{...filters,expiry:'rc_manual'}),[plain,rejected]);
  assert.deepEqual(filterProviderAccounts(list,{...filters,expiry:'rc_supplied'}),[rotating,rejected]);
});

test('Raccoon summary separates providers, missing balances, pending charges and exhaustion', () => {
  const base = { provider: 'raccoon', enabled: true, available: true, effective_credits: 6, balance_at: 1 };
  assert.deepEqual(raccoonSummary([wb(), ca(), base, { ...base, effective_credits: 0 },
    { ...base, balance_at: 0 }, { ...base, unknown_charges: 3 }, { ...base, exhausted: true, enabled: false }]),
    { total: 5, available: 4, known: 2, points: 6, uncollected: 1, uncertain: 1, unknownCharges: 3, pendingBalance: 1 });
});

test('blocked and disabled auto renewal are never reported as automatic', () => {
  const base = { provider: 'raccoon', account_id: 'one', enabled: true, renewable: true, groups: [] };
  const blocked = providerAccountView({ ...base, credential_status: 'reauthorize_required', expires_at: 1, renew_blocked: true });
  const manual = providerAccountView({ ...base, auto_renew_enabled: false });
  assert.equal(raccoonRenewalLabel(blocked), '需核对授权');
  assert.equal(raccoonRenewalLabel(manual), '仅手动续期');
  assert.deepEqual(filterProviderAccounts([blocked,manual],{...filters,expiry:'rc_manual'}),[blocked,manual]);
});

test('Raccoon status distinguishes a queued renewal from manual reauthorization', () => {
  const base = { provider: 'raccoon', account_id: 'one', enabled: true, renewable: true, groups: [], credential_status: 'reauthorize_required', availability_reason: 'authorization_required' };
  const pending = providerAccountView({ ...base, renew_blocked: false, renew_pending: true });
  assert.equal(providerAccountReason(pending), '等待续期');
  assert.match(providerAccountReason({ ...pending, renew_blocked: true }), /检查设备/);
  assert.notEqual(providerAccountReason({ ...pending, auto_renew_enabled: false }), '等待续期');
});

test('a rejected paid request does not turn a positive snapshot into a known zero', () => {
  const pending = { provider: 'raccoon', enabled: true, available: true, balance_at: 1, exhausted: true, balance: 37, effective_credits: null, balance_unconfirmed: true };
  const confirmed = { ...pending, balance: 0, effective_credits: 0, balance_unconfirmed: false };
  const old = { ...pending, balance_unconfirmed: undefined, effective_credits: 37 };
  assert.equal(raccoonSummary([pending]).known, 0);
  assert.equal(raccoonSummary([old]).pendingBalance, 1);
  const summary = raccoonSummary([pending, confirmed, { ...confirmed, exhausted: false, balance: 4, effective_credits: 4 }]);
  assert.equal(summary.known, 2);
  assert.equal(summary.points, 4);
  assert.equal(summary.pendingBalance, 1);
  assert.equal(summary.available, 3);
});

test('WorkBuddy uses explicit action grants, separate reasons and versioned policy drafts', () => {
  const a = wb('w', { enabled: false, disabled_reason: 'import_pending', capabilities: { actions: ['clear-local'], online_actions: true }, policy_revision: 'one', disabled_models: ['a'] });
  assert.equal(supportsAccountAction(a, 'keepalive'), false);
  assert.equal(supportsAccountAction(a, 'clear-local'), true);
  assert.equal(supportsAccountAction(a, 'clear-cooldown'), false);
  assert.equal(providerAccountReason(a), '导入后等待启用');
  assert.equal(providerAccountState(wb('w', { availability_reason: 'reserve_credits' })), 'unavailable');
  const draft = accountPolicyDraft(a);
  assert.deepEqual(draft, { policy_revision: 'one', weight: 1, reserve_credits: null, disabled_models: ['a'] });
  draft.disabled_models.push('b');
  assert.deepEqual(a.disabled_models, ['a']);
});
