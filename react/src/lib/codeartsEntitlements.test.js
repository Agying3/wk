import test from 'node:test';
import assert from 'node:assert/strict';
import { codeArtsEntitlementRequest, codeArtsEntitlementSettings, codeArtsEntitlementView, rewardPermission } from './codeartsEntitlements.js';

const envelope = entitlements => ({ provider: 'codearts', account_id: 'ca_a', entitlements });
const view = extra => codeArtsEntitlementView(envelope({ status: 'ready', ...extra }), 'ca_a');
test('only explicit refresh, claim and confirm construct POST requests with empty objects', () => {
  assert.deepEqual(codeArtsEntitlementRequest('ca_a', 'read'), { path: '/admin/providers/codearts/accounts/ca_a/entitlements', options: { cache: 'no-store' } });
  for (const [kind, suffix] of [['refresh', 'entitlements/refresh'], ['benefit', 'benefit/claim'], ['claim', 'activities/42/claim'], ['confirm', 'activities/42/confirm']]) {
    const request = codeArtsEntitlementRequest('ca_a', kind, 42); assert.equal(request.path, '/admin/providers/codearts/accounts/ca_a/' + suffix); assert.equal(request.options.method, 'POST'); assert.equal(request.options.body, '{}');
  }
  for (const id of [0, -1, '42', NaN, Number.MAX_SAFE_INTEGER + 1]) assert.throws(() => codeArtsEntitlementRequest('ca_a', 'claim', id));
});
test('unknown amounts stay null and explicit zero remains a measured zero in separate buckets', () => {
  const state = view({ snapshot: { source: 'statistics', fetched_at: '2030-01-01T00:00:00Z', end_date: '2030-12-31', reset_at: null, credit_buckets: [{ kind: 'total', unit: 'credits', total: 100, used: 100, remaining: 0, expiring: null }, { kind: 'bonus', unit: 'credits', total: null, remaining: null }], token_usage: { unit: 'tokens', total: 200, used: 0, remaining: null } } });
  assert.equal(state.snapshot.credit_buckets[0].remaining, 0); assert.equal(state.snapshot.credit_buckets[1].remaining, null); assert.equal(state.snapshot.token_usage.used, 0);
  assert.equal(state.snapshot.reset_at, null); assert.equal(state.snapshot.end_date, '2030-12-31');
  assert.equal('credits' in state.snapshot, false);
});
test('stale snapshot is retained and errors use only a fixed safe map', () => {
  const state = view({ status: 'stale', error_code: 'access_token=private', snapshot: { credit_buckets: [{ kind: 'basic', remaining: 7 }] }, last_task: { kind: 'claim', campaign_id: 1, status: 'unknown', error_code: 'refresh_token=private', claim: { token: 'private' } } });
  assert.equal(state.snapshot.credit_buckets[0].remaining, 7); assert.equal(state.error_code, 'collection_failed'); assert.equal(state.last_task.status, 'unknown'); assert.doesNotMatch(JSON.stringify(state), /private/);
});
test('readback rejects account mismatches and defaults periodic settings off', () => {
  assert.throws(() => codeArtsEntitlementView(envelope({}), 'ca_other'));
  assert.deepEqual(view({}).settings, { enabled: false, auto_claim: false, interval_seconds: 3600 });
});
test('unknown or verification-required write results never unlock another claim or confirmation', () => {
  for (const status of ['unknown', 'verification_required', 'sending', 'checking', 'running']) {
    const state = view({ activities: { activities: [{ campaign_id: 42, claimable: true }] }, tasks: { 'claim/42': { kind: 'claim', campaign_id: 42, status } } });
    assert.equal(rewardPermission(state, 'claim', 42).allowed, false); assert.equal(rewardPermission(state, 'confirm', 42).allowed, false);
  }
});
test('an explicit awaiting-confirmation receipt permits confirmation but forbids a duplicate claim', () => {
  const state = view({ activities: { activities: [{ campaign_id: 42, claimable: true }] }, tasks: { 'claim/42': { kind: 'claim', campaign_id: 42, status: 'awaiting_confirmation', claim: { requires_confirmation: true } } } });
  assert.equal(rewardPermission(state, 'claim', 42).allowed, false); assert.equal(rewardPermission(state, 'confirm', 42).allowed, true);
  state.tasks['claim/42'].requires_confirmation = null; assert.equal(rewardPermission(state, 'confirm', 42).allowed, false);
});
test('last-task fallback preserves uncertainty even if an older response omits tasks', () => {
  const state = view({ activities: { activities: [{ campaign_id: 42, claimable: true }] }, last_task: { kind: 'claim', campaign_id: 42, status: 'unknown' } });
  assert.equal(rewardPermission(state, 'claim', 42).allowed, false);
});
test('gateway next-claim window does not populate or imply upstream reset time', () => {
  const state = view({ snapshot: { reset_at: null }, activities: { activities: [{ campaign_id: 42, claimable: true }] }, tasks: { 'claim/42': { kind: 'claim', campaign_id: 42, status: 'claimed', next_claim_not_before: 1900000000 } } });
  assert.equal(rewardPermission(state, 'claim', 42, 1899999999999).allowed, false); assert.equal(state.snapshot.reset_at, null);
});
test('benefit and ordinary activity claims remain independent, and unknown qualification is not allowed', () => {
  const state = view({ activities: { activities: [{ campaign_id: 42, claimable: null }] }, tasks: { 'benefit/0': { kind: 'benefit', status: 'claimed' } } });
  assert.equal(rewardPermission(state, 'benefit').allowed, false); assert.equal(rewardPermission(state, 'claim', 42).allowed, false);
  state.activities[0].claimable = true; assert.equal(rewardPermission(state, 'claim', 42).allowed, true);
});
test('settings validate exact booleans and bounded integer periods without enabling defaults', () => {
  assert.deepEqual(codeArtsEntitlementSettings({ enabled: false, auto_claim: false, interval_seconds: 3600, private: 'drop' }), { enabled: false, auto_claim: false, interval_seconds: 3600 });
  for (const interval_seconds of [null, 59, 86401, 60.5, '3600']) assert.throws(() => codeArtsEntitlementSettings({ enabled: true, auto_claim: false, interval_seconds }));
});
