import { readImportProgress } from './raccoonImport.js';
import { businessReceipt, MANAGEMENT_RECEIPT, managementApplies, readManagementReceipt } from './managementReceipt.js';

const actionName = value => typeof value === 'string' && /^[a-z][a-z0-9_]{0,80}$/.test(value);

// Retain only receipt fields understood by the console, never the raw body.
function copyPartialReceipt(error, body) {
  if (Array.isArray(body?.completed_actions) && body.completed_actions.length <= 1000
      && body.completed_actions.every(actionName)) {
    error.completed_actions = [...body.completed_actions];
  }
  if (actionName(body?.failed_action)) error.failed_action = body.failed_action;
  if (typeof body?.partial === 'boolean') error.partial = body.partial;
}

export function apiError(body, status) {
  const error = Error(body?.error?.message || body?.error || `${status}`);
  error.status = status;
  error.code = typeof body?.error?.code === 'string' && /^[a-z][a-z0-9_]{0,80}$/.test(body.error.code) ? body.error.code : '';
  error.retryable = body?.retryable === true;
  error.reason = body?.reason || '';
  error.jobID = typeof body?.job_id === 'string' ? body.job_id : '';
  error.existing = body?.existing === true;
  error.existingUid = body?.uid || '';
  error.existingNickname = body?.nickname || '';
  error.existingDisabled = body?.disabled === true;
  copyPartialReceipt(error, body);
  return error;
}

// Credentials live in this in-memory client. Each call is sent exactly once;
// retryable and partial receipts never authorize replaying a management write.
export function createApiClient(headers = {}, fetchRequest = globalThis.fetch, lifecycle = {}) {
  const credentialHeaders = { ...headers };
  let disposed = false;
  const api = async (path, options = {}) => {
    const { onImportProgress, ...requestOptions } = options;
    const method = (options.method || 'GET').toUpperCase();
    const applies = managementApplies(path, method);
    const assertActive = () => {
      if (disposed || lifecycle.signal?.aborted || options.signal?.aborted) throw new DOMException('Request superseded', 'AbortError');
    };
    assertActive();
    const signal = lifecycle.signal ? options.signal ? AbortSignal.any([lifecycle.signal, options.signal]) : lifecycle.signal : options.signal;
    let response, body, receipt;
    try {
      response = await fetchRequest(path, {
        ...requestOptions, ...(signal ? { signal } : {}), headers: { ...credentialHeaders, ...(options.headers || {}) },
      });
      assertActive();
      receipt = { management: readManagementReceipt(response, path, method), business: null };
      if (response.ok && onImportProgress && response.headers.get('content-type')?.startsWith('application/x-ndjson')) {
        body = await readImportProgress(response, progress => { assertActive(); onImportProgress(progress); });
      } else body = await response.json().catch(() => ({}));
      assertActive();
      receipt.business = businessReceipt(body, !response.ok);
      if (body && typeof body === 'object') Object.defineProperty(body, MANAGEMENT_RECEIPT, { value: receipt });
      if (applies) lifecycle.onMutation?.({ path, options, receipt });
      if (!response.ok) {
        const error = apiError(body, response.status);
        error[MANAGEMENT_RECEIPT] = receipt;
        if (response.status === 401) lifecycle.onUnauthorized?.();
        throw error;
      }
      return body;
    } catch (error) {
      if (applies && !receipt?.business && !disposed && !lifecycle.signal?.aborted) lifecycle.onMutation?.({ path, options,
        receipt: { management: receipt?.management || { applicability: 'unavailable', state: 'unknown' }, business: businessReceipt(null, true) } });
      throw error;
    }
  };
  api.dispose = () => { disposed = true; Object.keys(credentialHeaders).forEach(key => delete credentialHeaders[key]); };
  return api;
}
