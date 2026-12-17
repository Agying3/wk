import { savedOperatorValues } from './haozhumaFilters.js';

export const platformNames = { haozhuma: '豪猪', ecode: 'E码云', auto: '自动选择', both: '双平台轮换' };
export function readyPlatforms(hz = {}) {
  if (hz.configured_platforms) return hz.configured_platforms;
  return {
    haozhuma: !!hz.saved_platforms?.haozhuma && !!hz.sid,
    ecode: !!hz.saved_platforms?.ecode && !!hz.ecode_keyword,
  };
}
export function taskPlatformOptions(ready) {
  return [
    { value: 'auto', label: ready.haozhuma && ready.ecode ? '自动 · 豪猪优先，E码云备用' : `自动 · ${ready.ecode ? 'E码云' : '豪猪'}`, disabled: !ready.haozhuma && !ready.ecode },
    { value: 'haozhuma', label: '仅豪猪', disabled: !ready.haozhuma },
    { value: 'ecode', label: '仅 E码云', disabled: !ready.ecode },
    { value: 'both', label: '双平台轮换', disabled: !ready.haozhuma || !ready.ecode },
  ];
}
export function validTaskPlatform(current, ready) {
  return taskPlatformOptions(ready).some(x => x.value === current && !x.disabled) ? current : 'auto';
}
export function taskProgress(status) {
  const want = Number(status?.want || 0), ok = Number(status?.ok || 0);
  return { want, ok, percent: want ? Math.min(100, Math.round(ok / want * 100)) : 0 };
}
export function compatibleGroups(groups = []) { return groups.filter(g => !g.region || g.region === 'all' || g.region === 'cn'); }

// 始终串行续期；失败、空闲与启动均不丢失轮询，关闭后不再发布或排期。
export function createTaskPoller(read, publish, onError, schedule = setTimeout, cancel = clearTimeout) {
  let closed = false, timer = null, pending = false, again = false;
  async function refresh() {
    if (closed) return;
    if (pending) { again = true; return; }
    if (timer !== null) { cancel(timer); timer = null; }
    pending = true;
    let delay = 5000;
    try { const body = await read(); if (!closed) publish(body); delay = body?.running || body?.config_busy ? 2000 : 5000; }
    catch (e) { if (!closed) onError(e); delay = 3000; }
    finally {
      pending = false;
      if (!closed) { const ms = again ? 0 : delay; again = false; timer = schedule(refresh, ms); }
    }
  }
  return { refresh, close() { closed = true; if (timer !== null) cancel(timer); } };
}

// 控制台使用扁平 schedule 字段，配置接口返回嵌套对象。保留显式 false。
export function mergeSavedConfig(current, saved) {
  return { ...current, ...saved, ...(saved.schedule || {}) };
}
export const advancedSettingsDefaults = { min_balance: 2.2, consecutive_fails: 15, retry_delay_seconds: 5 };

// The drawer owns an opening snapshot, independent of later config polls or UID
// consumption. Keep only editable fields; credential values never enter it.
export function advancedSettingsBaseline(config = {}) {
  const hz = config.sms?.haozhuma || {}, ae = config.autoenroll || {};
  return {
    haozhuma: { sid: hz.sid || '', uid: hz.uid || '', uids: [...(hz.uids || [])], isp: hz.isp || '', author: hz.author || '' },
    autoenroll: Object.fromEntries(Object.entries(advancedSettingsDefaults).map(([key, fallback]) => [key, Number(ae[key] ?? fallback)])),
  };
}

export function advancedSettingsValues(baseline) {
  return { ...baseline.haozhuma, uids: [...baseline.haozhuma.uids], isp: savedOperatorValues(baseline.haozhuma.isp), ...baseline.autoenroll };
}

export function advancedSettingsPatch(values, baseline, provider = 'haozhuma') {
  const hz = baseline.haozhuma, haozhuma = {}, autoenroll = {};
  if (provider === 'haozhuma') {
    for (const key of ['sid', 'uid', 'author']) {
      if (Object.hasOwn(values, key) && (values[key] || '') !== hz[key]) haozhuma[key] = values[key] || '';
    }
    // Missing/unmounted controls are not an explicit request to clear the pool.
    if (Object.hasOwn(values, 'uids')) {
      const uids = (values.uids || []).map(value => value.trim()).filter(Boolean);
      const same = uids.length === hz.uids.length && JSON.stringify([...uids].sort()) === JSON.stringify([...hz.uids].sort());
      if (!same) { haozhuma.uids = uids; haozhuma.expected_uids = [...hz.uids]; }
    }
    if (Object.hasOwn(values, 'isp')) {
      const isp = (values.isp || []).join(',');
      if (isp !== hz.isp) haozhuma.isp = isp;
    }
  }
  for (const key of Object.keys(advancedSettingsDefaults)) {
    if (Object.hasOwn(values, key) && Number(values[key]) !== baseline.autoenroll[key]) autoenroll[key] = Number(values[key]);
  }
  return { ...(Object.keys(haozhuma).length ? { sms: { haozhuma } } : {}), ...(Object.keys(autoenroll).length ? { autoenroll } : {}) };
}

export function advancedSettingsSaveError(error) {
  return error?.status === 409
    ? '配置已变化，对接码可能已被消耗或修改。当前草稿仍保留，请先核对或复制草稿，再关闭并重新打开以读取最新配置；本次不会自动重试。'
    : error?.message || '高级设置保存失败，请核对当前配置。';
}
