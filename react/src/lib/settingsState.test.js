import test from 'node:test';
import assert from 'node:assert/strict';
import { settingsRequireRestart, settingsSaveMessage, upstreamFormPatch, upstreamFormValues } from './settingsState.js';

test('save feedback follows both the top-level restart flag and updated field-specific flags', () => {
  for (const result of [{ restart_required: true }, { updated: { autoenroll_growth_tasks_restart_required: true } }, { updated: { autoenroll_restart_required: true } }, { updated: { haozhuma_fetch_restart_required: true } }, { updated: { request_log_retention_restart_required: true } }]) {
    assert.equal(settingsRequireRestart(result), true);
    assert.match(settingsSaveMessage(result, '排程开关'), /重启后生效/);
    assert.doesNotMatch(settingsSaveMessage(result), /即时生效/);
  }
  for (const result of [{}, { restart_required: false, updated: { schedule_restart_required: false } }, { updated: { response_history_remote_pending: true } }, { updated: { schedule_restart_required: 'true' } }]) {
    assert.equal(settingsRequireRestart(result), false);
  }
  assert.equal(settingsSaveMessage({}, '费率'), '费率已保存并即时生效');
});

test('an explicit zero idle timeout survives form submission and stored -1 reads as disabled', () => {
  assert.deepEqual(upstreamFormPatch({ timeout: 120, streamTotal: 0, streamIdle: 0 }), { timeout_seconds: 120, stream_timeout_seconds: 0, stream_idle_seconds: 0 });
  assert.equal(upstreamFormValues({ stream_idle_seconds: -1 }).streamIdle, 0);
  assert.equal(upstreamFormPatch(upstreamFormValues({ stream_idle_seconds: -1 })).stream_idle_seconds, 0);
  assert.equal(upstreamFormPatch(upstreamFormValues({ stream_idle_seconds: 0 })).stream_idle_seconds, 0);
  assert.equal(upstreamFormPatch({ streamIdle: '0' }).stream_idle_seconds, 0);
  assert.equal(upstreamFormPatch({ streamIdle: null }).stream_idle_seconds, 120);
  assert.equal(upstreamFormPatch({ streamIdle: 30 }).stream_idle_seconds, 30);
});
