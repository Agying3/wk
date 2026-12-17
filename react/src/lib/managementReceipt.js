const states = new Set(['not_started', 'committed', 'reconciled', 'unknown']);
export const MANAGEMENT_RECEIPT = Symbol('managementReceipt');

export function managementApplies(path, method = 'GET') {
  const pathname = String(path).split('?')[0];
  return !['GET', 'HEAD', 'OPTIONS'].includes(method.toUpperCase())
    && pathname.startsWith('/admin/') && pathname !== '/admin/unlock';
}

export function readManagementReceipt(response, path, method) {
  if (!managementApplies(path, method)) return { applicability: 'not_applicable', state: null };
  const state = response?.headers?.get('X-WorkBuddy-Management-Commit');
  // Browsers do not expose response trailers. Absence also covers old servers;
  // neither case is evidence that an acknowledged operation did not happen.
  return states.has(state) ? { applicability: 'confirmed', state }
    : { applicability: 'unavailable', state: null };
}

export function businessReceipt(body, failed = false) {
  const actions = Array.isArray(body?.completed_actions) && body.completed_actions.length <= 1000
    && body.completed_actions.every(value => typeof value === 'string' && /^[a-z][a-z0-9_]{0,80}$/.test(value))
    ? [...body.completed_actions] : [];
  const rows = Array.isArray(body?.results) ? body.results : [];
  return { completed: actions, failedAction: typeof body?.failed_action === 'string' && /^[a-z][a-z0-9_]{0,80}$/.test(body.failed_action) ? body.failed_action : '',
    partial: body?.partial === true, stopped: body?.stop === true,
    succeeded: rows.filter(row => row?.status === 'success').length,
    failed: rows.filter(row => row?.status === 'failed').length,
    skipped: rows.filter(row => ['skipped', 'cancelled'].includes(row?.status)).length,
    status: failed || body?.error || body?.success === false ? 'failed'
      : body?.stop === true || body?.partial === true || rows.some(row => row?.status !== 'success') ? 'partial' : 'acknowledged' };
}

export function receiptNotice(receipt) {
  if (!receipt) return '';
  const { management, business } = receipt;
  const parts = [];
  if (business.completed.length) parts.push(`已完成：${business.completed.join('、')}`);
  if (business.failedAction) parts.push(`失败步骤：${business.failedAction}`);
  if (business.succeeded || business.failed || business.skipped) parts.push(`成功 ${business.succeeded}，失败 ${business.failed}，未执行 ${business.skipped}`);
  if (business.partial || business.stopped || business.status === 'partial') parts.push('业务仅部分完成');
  if (management.state === 'not_started') parts.push('业务尚未开始');
  else if (management.state === 'unknown') parts.push('管理提交结果未知，请只读核对当前状态后决定下一步');
  else if (management.applicability === 'unavailable') parts.push('管理提交确认不可见（旧服务或响应尾部）；请核对当前状态');
  else if (management.state) parts.push(`管理提交已确认（${management.state}），业务结果仍以上述回执为准`);
  if (business.status === 'failed') parts.push('业务请求未完整成功');
  return parts.join('；');
}

export function requireCompleteBusiness(body) {
  const receipt = body?.[MANAGEMENT_RECEIPT];
  if (receipt && (receipt.business.status !== 'acknowledged' || ['not_started', 'unknown'].includes(receipt.management.state))) {
    const error = new Error(receiptNotice(receipt));
    error[MANAGEMENT_RECEIPT] = receipt;
    throw error;
  }
  return body;
}
