import test from 'node:test';
import assert from 'node:assert/strict';
import { filterProviderAccounts, providerAccountView, providerAccountsSnapshot, providerAccountState, providerAccountReason, raccoonDetailSections, raccoonClaimCurrent, compatibleProviderGroups, supportsAccountAction } from './providerAccounts.js';

test('Raccoon keeps default groups and only exposes declared operations', () => {
  const account = providerAccountView({ provider: 'raccoon', account_id: 'rc_1', enabled: true, availability: 'available', groups: ['default'], in_flight: 0, balance: 0, capabilities: { actions: ['groups', 'disable'] } });
  assert.equal(account.uid, undefined);
  assert.equal(providerAccountState(account), 'healthy');
  assert.deepEqual(account.groups, ['default']);
  assert.equal(supportsAccountAction(account, 'checkin'), false);
  assert.equal(supportsAccountAction(account, 'groups'), true);
  assert.equal(raccoonDetailSections(account)[0].rows.find(r => r.key === 'balance').value, 0);
  assert.equal(compatibleProviderGroups([{name:'default',region:'all'},{name:'global',region:'global'}], [account]).length, 1);
  assert.match(providerAccountReason({...account, availability_reason:'catalog_required'}), /模型目录/);
});
test('optional Raccoon provider preserves old snapshots and independent failures', () => {
  const providers = { workbuddy:{available:true}, codearts:{available:true} };
  assert.equal(providerAccountsSnapshot({accounts:[],providers}).partial,false);
  const snapshot = providerAccountsSnapshot({accounts:[],providers:{...providers,raccoon:{error:{code:'offline'}}}});
  assert.equal(snapshot.partial,true);
  assert.equal(snapshot.providers.workbuddy.available,true);
});

test('Raccoon account details show scheduling settings and reserve status', () => {
  const account = { provider: 'raccoon', groups: [], weight: 2, reserve_credits: 0, disabled_models: ['demo'], availability_reason: 'reserve_credits' };
  const rows = raccoonDetailSections(account)[0].rows;
  assert.equal(rows.find(r => r.key === 'weight').value, 2);
  assert.equal(rows.find(r => r.key === 'reserve_credits').value, 0);
  assert.equal(rows.find(r => r.key === 'disabled_models').value, 'raccoon/demo');
  assert.match(providerAccountReason(account), /保留积分/);
});

test('Raccoon profile search and unknown spend preserve the internal ID', () => {
  const a = providerAccountView({ provider: 'raccoon', account_id: 'rc_1', export_uid: '123456', balance: 10, effective_credits: null, unknown_charges: 1 });
  const rows = raccoonDetailSections(a)[0].rows;
  assert.equal(rows.find(r => r.key === 'effective').value, '未知');
  assert.equal(rows.find(r => r.key === 'unknown').value, 1);
  assert.equal(filterProviderAccounts([a], { search: '123456', status: 'all', region: 'all', group: 'all', expiry: 'all' })[0].account_id, 'rc_1');
});

test('Raccoon snapshots distinguish stale, missing, zero and false', () => {
  const a = { groups: [], daily_claim: { status: 'claimed', points: 0 }, claim_at: Math.floor(Date.now() / 1000), trusted_device: false, session_at: 1, bills_at: 1, bills: [] };
  const view = input => Object.fromEntries(raccoonDetailSections(input)[0].rows.map(row => [row.key, row.value]));
  assert.match(view(a).claim, /已领取 · 0/);
  assert.match(view(a).session, /非受信任/);
  assert.equal(view(a).bills, '暂无流水');
  assert.equal(view({ groups: [] }).bills, '未采集');
  assert.match(view({ ...a, refresh_errors: { tasks: 'error' } }).claim, /重新采集/);
  const midnight = Date.parse('2026-12-13T00:00:00+08:00');
  assert.equal(raccoonClaimCurrent({ claim_at: midnight / 1000 - 1 }, midnight), false);
  assert.equal(raccoonClaimCurrent({ claim_at: midnight / 1000 }, midnight), true);
});

test('optional resource denial leaves Raccoon credentials ready', () => {
  const account = { groups: [], credential_status: 'ready', refresh_error: 'resource_forbidden', refresh_errors: { usage: 'resource_forbidden' }, bills_at: 1 };
  const rows = Object.fromEntries(raccoonDetailSections(account)[0].rows.map(row => [row.key, row.value]));
  assert.equal(rows.auth, '已验证');
  assert.match(rows.status, /资源的权限/);
  assert.match(rows.bills_at, /上次结果/);
});
