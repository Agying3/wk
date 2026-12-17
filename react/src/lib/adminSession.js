import { createApiClient } from './apiClient.js';
import { createConsoleResources, resourcesForMutation } from './consoleResources.js';

export function clearLegacyCredentials(browser = globalThis) {
  for (const name of ['sessionStorage', 'localStorage']) {
    try { browser[name]?.removeItem('wb2api-api-key'); } catch { /* Storage may be disabled. */ }
  }
}

export function createAdminSession(key = '', { fetchRequest = globalThis.fetch, onUnauthorized, onReceipt } = {}) {
  const controller = new AbortController();
  const headers = key ? { Authorization: `Bearer ${key}` } : {};
  key = '';
  let resources;
  const api = createApiClient(headers, fetchRequest, { signal: controller.signal,
    onUnauthorized: () => { if (!controller.signal.aborted) onUnauthorized?.(); },
    onMutation: event => {
      if (controller.signal.aborted) return;
      // Even partial and ambiguous outcomes trigger readback, never write replay.
      if (event.receipt.management.state !== 'not_started') resources.invalidate(resourcesForMutation(event.path, event.options, resources.get('config').data));
      onReceipt?.(event.receipt);
    },
  });
  resources = createConsoleResources(api);
  return { api, headers, resources, signal: controller.signal,
    dispose() { controller.abort(); api.dispose(); Object.keys(headers).forEach(name => delete headers[name]); resources.dispose(); } };
}

export async function unlockAdmin(key, fetchRequest = globalThis.fetch, signal) {
  const value = key.trim();
  if (!value) throw new Error('请输入管理员密钥');
  const response = await fetchRequest('/admin/unlock', { method: 'POST', signal,
    headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ key: value }) });
  const body = await response.json().catch(() => ({}));
  if (!response.ok) throw new Error(typeof body.error === 'string' ? body.error : '密钥错误');
  if (signal?.aborted) throw new DOMException('Unlock cancelled', 'AbortError');
  return value;
}
