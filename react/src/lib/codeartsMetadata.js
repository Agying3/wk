import { providerAccountRef } from './providerAccounts.js';
import { codeArtsLoginRequest } from './codearts.js';

export const CODEARTS_METADATA_MAX_BYTES = 16 * 1024 * 1024;
const id = value => typeof value === 'string' && /^ca_[A-Za-z0-9_-]{1,128}$/.test(value);
const validLabel = value => typeof value === 'string' && new TextEncoder().encode(value).length <= 200 && !/[\x00-\x1f\x7f]/.test(value);
export const metadataErrorNames = { invalid_codearts_groups: '目标分组无效、不可用或不属于中国区。', invalid_metadata_document: '码道元数据迁移文件格式无效。', invalid_metadata_account: '码道元数据条目无效。', workbuddy_use_v1_transfer: 'WorkBuddy 凭据应使用原有加密迁移流程。', account_exists: '账号元数据已存在。', metadata_source_conflict: '来源元数据与目标已有账号冲突，需核对后处理。' };

export function codeArtsMetadataDocument(value) {
  if (!value || typeof value !== 'object' || Array.isArray(value) || value.format !== 'workbuddy2api-accounts' || value.version !== 2 || value.mode !== 'metadata' || !Array.isArray(value.accounts) || !value.accounts.length || value.accounts.length > 1000) throw new Error('码道元数据迁移文件格式无效');
  const seen = new Set();
  const accounts = value.accounts.map(item => {
    if (item?.provider !== 'codearts' || !id(item.source_account_id) || !validLabel(item.label) || item.region !== 'cn' || !Array.isArray(item.groups) || !Array.isArray(item.manual_models)) throw new Error('码道元数据条目格式无效');
    if (seen.has(item.source_account_id)) throw new Error('迁移文件包含重复账号'); seen.add(item.source_account_id);
    const groups = [...new Set(item.groups.map(group => { if (typeof group !== 'string' || !group.trim() || group.trim() === 'default' || group.length > 128) throw new Error('迁移文件包含无效分组'); return group.trim(); }))];
    const manual_models = [...new Set(item.manual_models.map(model => { if (typeof model !== 'string' || !model || new TextEncoder().encode(model).length > 160 || /[\\/\s\x00-\x1f\x7f?#]/.test(model)) throw new Error('迁移文件包含无效模型 ID'); return model; }))];
    return { provider: 'codearts', source_account_id: item.source_account_id, label: item.label, region: 'cn', groups, manual_models };
  });
  return { format: 'workbuddy2api-accounts', version: 2, mode: 'metadata', created_at: typeof value.created_at === 'string' ? value.created_at.slice(0, 48) : '', accounts };
}
export function codeArtsMetadataExportRequest(accounts) {
  const refs = [...new Map(accounts.map(value => { const ref = providerAccountRef(value); if (ref.provider !== 'codearts') throw new Error('码道元数据导出只支持码道账号'); return [ref.account_id, ref]; })).values()];
  if (!refs.length) throw new Error('请选择码道账号');
  return { path: '/admin/accounts/export/v2', options: { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ accounts: refs }) } };
}
export function codeArtsMetadataPreviewRequest(document, accounts = []) {
  const safe = codeArtsMetadataDocument(document);
  const refs = accounts.map(value => { const ref = providerAccountRef(value); if (ref.provider !== 'codearts') throw new Error('只能选择码道元数据条目'); return { provider: ref.provider, account_id: ref.account_id }; });
  return { path: '/admin/accounts/import/preview/v2', options: { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ document: safe, ...(refs.length ? { accounts: refs } : {}) }) } };
}
export function codeArtsMetadataImportRequest(document, accounts) {
  const preview = codeArtsMetadataPreviewRequest(document, accounts);
  return { path: '/admin/accounts/import/v2', options: preview.options };
}
export function codeArtsMetadataReceipt(value) {
  const rows = Array.isArray(value?.results) ? value.results.filter(row => row?.provider === 'codearts' && id(row.source_account_id)).map(row => ({ provider: 'codearts', source_account_id: row.source_account_id, account_id: id(row.account_id) ? row.account_id : '', status: ['ready', 'success', 'failed', 'skipped'].includes(row.status) ? row.status : 'failed', code: metadataErrorNames[row.code] || '结果待核对', groups: Array.isArray(row.groups) ? row.groups.filter(group => typeof group === 'string' && group !== 'default') : [], enabled: row.enabled === true, requires_authorization: row.requires_authorization === true })) : [];
  return { mode: value?.mode === 'metadata' ? 'metadata' : '', version: value?.version === 2 ? 2 : 0, credentials_excluded: value?.credentials_included === false, requires_authorization: value?.requires_authorization === true, stop: value?.stop === true, results: rows };
}
export function codeArtsStagedLoginRequest(redirectURI, accountID) {
  if (!id(accountID)) throw new Error('待授权码道账号标识无效');
  return codeArtsLoginRequest(redirectURI, accountID);
}
