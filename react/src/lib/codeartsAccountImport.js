import { CODEARTS_METADATA_MAX_BYTES, codeArtsMetadataDocument } from './codeartsMetadata.js';

export const CODEARTS_ACCOUNT_MAX_BYTES = 1024 * 1024;
const messages = {
  invalid_file: '无法读取码道账号文件。请选择元数据 v2 或 Agent2API 导出的码道完整账号 JSON；WorkBuddy 文件请使用原有入口。',
  metadata_too_large: '元数据文件不能超过 16 MiB。',
  credential_too_large: 'Agent2API 完整账号文件不能超过 1 MiB。',
  codearts_import_invalid: '完整账号文件格式或凭据字段无效，请重新导出后选择。',
  codearts_import_expired: '账号凭据已过期，请在来源重新登录并导出。',
  codearts_import_pending: '凭据保存结果待核对，请先查看账号列表中的导入账号，勿重复提交；可重新授权恢复。',
  codearts_duplicate_account: '此码道账号已存在，请核对统一账号列表，避免重复导入。',
  codearts_unavailable: '码道运行时或安全凭据后端尚未就绪。',
  codearts_login_invalid: '华为身份校验未通过，请在来源重新登录后再导出。',
  codearts_timeout: '身份校验超时，导入结果可能已变化；请先核对账号列表，不要重复提交。',
  invalid_preview: '未收到完整的离线预览回执，尚未执行导入。请核对服务版本后重新选择文件。',
  invalid_receipt: '导入回执不完整，账号可能已保存。请先核对账号列表，不要重复提交。',
};
export class CodeArtsAccountImportError extends Error {
  constructor(code) { super(messages[code] || messages.invalid_file); this.code = code; }
}
const fail = code => { throw new CodeArtsAccountImportError(code); };
const object = value => value && typeof value === 'object' && !Array.isArray(value);
const bytes = value => new TextEncoder().encode(value).length;

// Inspect only the envelope. Credential objects and source metadata are never
// projected into view state; the original text is used for the explicit POST.
export function codeArtsAccountImportFile(raw) {
  if (typeof raw !== 'string') fail('invalid_file');
  if (bytes(raw) > CODEARTS_METADATA_MAX_BYTES) fail('metadata_too_large');
  if (!raw.trim()) fail('invalid_file');
  let value; try { value = JSON.parse(raw); } catch { fail('invalid_file'); }
  if (!object(value)) fail('invalid_file');
  if (value.format === 'agent2api-account' && value.provider === 'codearts') {
    if (bytes(raw) > CODEARTS_ACCOUNT_MAX_BYTES) fail('credential_too_large');
    return { kind: 'credentials', credential_json: raw };
  }
  if (value.format === 'workbuddy2api-accounts' && value.version === 2 && value.mode === 'metadata') {
    try { return { kind: 'metadata', document: codeArtsMetadataDocument(value) }; } catch { fail('invalid_file'); }
  }
  fail('invalid_file');
}
export function codeArtsCredentialImportRequest(raw, operation) {
  if (!['preview', 'import'].includes(operation) || codeArtsAccountImportFile(raw).kind !== 'credentials') fail('invalid_file');
  return { path: '/admin/providers/codearts/accounts/import' + (operation === 'preview' ? '/preview' : ''), options: {
    method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ credential_json: raw }),
  } };
}
export function codeArtsCredentialPreview(value) {
  const expiry = typeof value?.expires_at === 'string' && /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})$/.test(value.expires_at) ? Date.parse(value.expires_at) : NaN;
  if (!object(value) || value.provider !== 'codearts' || value.format !== 'agent2api-account' || value.mode !== 'credentials' || typeof value.label !== 'string' || value.enabled !== false || value.requires_verification !== true || !Number.isFinite(expiry) || expiry <= 0) fail('invalid_preview');
  return { provider: 'codearts', format: 'agent2api-account', mode: 'credentials', enabled: false, requires_verification: true, expires_at: expiry };
}
export function codeArtsCredentialImportReceipt(value) {
  if (!object(value) || value.provider !== 'codearts' || value.mode !== 'credentials' || value.status !== 'success' || typeof value.account_id !== 'string' || !/^ca_[A-Za-z0-9_-]{1,128}$/.test(value.account_id) || value.enabled !== false || value.requires_authorization !== false || typeof value.model_refresh_pending !== 'boolean') fail('invalid_receipt');
  return { provider: 'codearts', mode: 'credentials', status: 'success', account_id: value.account_id, enabled: false, requires_authorization: false, model_refresh_pending: value.model_refresh_pending };
}
export function codeArtsAccountImportErrorText(error) {
  if (error instanceof CodeArtsAccountImportError) return messages[error.code] || messages.invalid_file;
  if (typeof error?.code === 'string' && Object.hasOwn(messages, error.code)) return messages[error.code];
  return ({ 400: messages.codearts_import_invalid, 401: '管理员认证已失效，请重新解锁控制台。', 403: '当前管理员没有导入权限。', 404: '当前服务未提供完整账号导入入口，请核对版本。', 409: '账号或导入状态已变化，请先核对账号列表。', 413: messages.credential_too_large, 429: '导入请求过于频繁，请稍后核对状态。', 503: messages.codearts_unavailable })[error?.status]
    || '导入请求未能确认完成，结果可能已变化。请先核对账号列表，不要重复提交。';
}
