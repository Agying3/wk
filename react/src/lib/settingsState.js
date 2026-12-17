export const configDefaults = { checkin_hours: [9, 21], keepalive_hours: [22], region: 'cn', features: null, billing: null, upstream: null, max_request_body: null };

export function configView(body) {
  return { ...configDefaults, ...(body || {}), ...(body?.schedule || {}), region: body?.region || 'cn' };
}

const equal = (left, right) => JSON.stringify(left) === JSON.stringify(right);
export function createFieldDraft() {
  const dirty = new Set();
  return {
    changed(values) { Object.keys(values).forEach(key => dirty.add(key)); },
    sync(values = {}) { return Object.fromEntries(Object.entries(values).filter(([key]) => !dirty.has(key))); },
    saved(submitted, current) { for (const [key, value] of Object.entries(submitted)) if (equal(value, current[key])) dirty.delete(key); },
  };
}

export function settingsRequireRestart(result) {
  return result?.restart_required === true || Object.entries(result?.updated || {}).some(([key, value]) => key.endsWith('_restart_required') && value === true);
}

export function settingsSaveMessage(result, label = '配置') {
  return settingsRequireRestart(result) ? `${label}已保存，重启后生效` : `${label}已保存并即时生效`;
}

const numeric = (value, fallback) => value === null || value === undefined || value === '' ? fallback : Number(value);
export function upstreamFormValues(upstream = {}) {
  return { timeout: upstream.timeout_seconds ?? 120, streamTotal: upstream.stream_timeout_seconds ?? 0,
    streamIdle: upstream.stream_idle_seconds < 0 ? 0 : upstream.stream_idle_seconds ?? 120 };
}

export function upstreamFormPatch(values) {
  // The HTTP API accepts 0 for disabled idle checking; the server persists -1
  // and normalizes it back to 0 on GET. Never turn an explicit 0 into a default.
  return { timeout_seconds: numeric(values.timeout, 120), stream_timeout_seconds: numeric(values.streamTotal, 0), stream_idle_seconds: numeric(values.streamIdle, 120) };
}
