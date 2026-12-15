import test from 'node:test';
import assert from 'node:assert/strict';
import { createLatestQuery, createProxyJobTracker, createScheduleDraft, growthRecoveryError, subscriptionUpdate } from './consoleState.js';

const deferred = () => {
  let resolve, reject;
  const promise = new Promise((yes, no) => { resolve = yes; reject = no; });
  return { promise, resolve, reject };
};

test('optional growth recovery diagnostics work with an empty job list and old responses', () => {
  assert.equal(growthRecoveryError({ jobs: [], recovery_error: 'offline storage unavailable' }), 'offline storage unavailable');
  assert.equal(growthRecoveryError({ phase: 'failed', recovery_error: 'offline marker failure' }), 'offline marker failure');
  assert.equal(growthRecoveryError({ jobs: [] }), '');
  assert.equal(growthRecoveryError({ recovery_error: { unexpected: true } }), '');
});

test('editing display metadata preserves a masked subscription URL while an explicit replacement is submitted', () => {
  const original = { url: 'https://example.invalid/sub?token=***', name: 'before' };
  assert.deepEqual(subscriptionUpdate({ ...original, name: 'after', interval: '3h' }, original), { name: 'after', interval: '3h' });
  assert.equal(subscriptionUpdate({ url: 'https://example.invalid/new?token=offline-replacement' }, original).url,
    'https://example.invalid/new?token=offline-replacement');
  assert.equal(original.url, 'https://example.invalid/sub?token=***');
});

test('job completion is reported once by ID and leaves another running job of the same kind visible', () => {
  const tracker = createProxyJobTracker();
  const first = { id: 'job-first', kind: 'health-run', state: 'running' };
  const second = { id: 'job-second', kind: 'health-run', state: 'running' };
  const optimistic = { [first.id]: { kind: first.kind, at: 0 } };
  assert.equal(tracker.read([first], optimistic, {}, 1).running['health-run'].id, first.id);
  assert.deepEqual(optimistic, {});
  const done = { ...first, state: 'done' };
  const result = tracker.read([done, second], optimistic, {}, 2);
  assert.deepEqual(result.completed, [done]);
  assert.equal(result.running['health-run'].id, second.id);
  assert.deepEqual(tracker.read([done, second], optimistic, {}, 3).completed, []);
  // An older concurrent response cannot resurrect a completed task's spinner.
  assert.deepEqual(tracker.read([first], optimistic, {}, 4).running, {});
  const failed = { ...second, state: 'error', note: 'offline failure' };
  assert.deepEqual(tracker.read([failed], optimistic, {}, 5).completed, [failed]);
});

test('jobs finishing before their first poll are reported; unobserved history is not replayed', () => {
  const tracker = createProxyJobTracker();
  const job = { id: 'fast', kind: 'sub-refresh', state: 'error' };
  const optimistic = { fast: { kind: job.kind, at: 100 } };
  assert.deepEqual(tracker.read([job], optimistic, {}, 101).completed, [job]);
  assert.deepEqual(tracker.read([{ ...job, id: 'history' }], optimistic, {}, 102).completed, []);
  assert.equal(tracker.read([], {}, { reassign: true }, 103).running.reassign.state, 'running');
});

test('task data belongs to the latest account even if an aborted request resolves late', async () => {
  let state, firstSignal;
  const query = createLatestQuery(next => { state = next; });
  const first = deferred();
  const requestA = query.load('account-A', signal => { firstSignal = signal; return first.promise; });
  await query.load('account-B', async () => ({ tasks: [{ task_code: 'Library_read' }] }));
  assert.equal(firstSignal.aborted, true);
  first.resolve({ tasks: [{ task_code: 'first_buddy' }] });
  await requestA;
  assert.equal(state.key, 'account-B');
  assert.equal(state.data.tasks[0].task_code, 'Library_read');
  assert.equal(state.loading, false);
});

test('late query errors and closing the drawer cannot publish over a current account', async () => {
  const states = [], old = deferred(), pending = deferred();
  const query = createLatestQuery(state => states.push(state));
  const requestA = query.load('account-A', () => old.promise);
  await query.load('account-B', async () => ({ tasks: [] }));
  old.reject(new Error('old account failed')); await requestA;
  assert.equal(states.at(-1).key, 'account-B');
  assert.equal(states.at(-1).error, '');
  const closing = query.load('account-B', () => pending.promise);
  query.cancel(); const count = states.length;
  pending.resolve({ tasks: ['must remain hidden'] }); await closing;
  assert.equal(states.length, count);
});

test('a failed key-list query remains a local error and retry restores its data', async () => {
  let state;
  const query = createLatestQuery(next => { state = next; });
  await query.load('keys', async () => { throw new Error('offline'); });
  assert.equal(state.loading, false);
  assert.equal(state.error, 'offline');
  assert.deepEqual(state.data?.keys || [], []);
  await query.load('keys', async () => ({ keys: [{ id: 'offline-key-id' }] }));
  assert.equal(state.error, '');
  assert.equal(state.data.keys[0].id, 'offline-key-id');
});

test('background schedule snapshots update untouched fields and preserve unsaved edits', () => {
  const draft = createScheduleDraft();
  const config = { checkin_hours: [9, 21], keepalive_hours: [22], travel_hours: [9], activity_hours: [10] };
  assert.equal(draft.sync(config).checkin, '9,21');
  draft.changed({ checkin: '8,20' });
  const updates = draft.sync({ ...config, checkin_hours: [7], keepalive_hours: [23] });
  assert.equal('checkin' in updates, false);
  assert.equal(updates.keepalive, '23');
  draft.saved({ checkin: '8,20' }, { checkin: '8,20' });
  assert.equal(draft.sync({ ...config, checkin_hours: [8, 20] }).checkin, '8,20');
});

test('saving a schedule cannot erase changes typed while the save request is in flight', () => {
  const draft = createScheduleDraft();
  draft.changed({ travel: '8' });
  const submitted = { travel: '8' };
  draft.changed({ travel: '9' });
  draft.saved(submitted, { travel: '9' });
  assert.equal('travel' in draft.sync({ travel_hours: [8] }), false);
});
