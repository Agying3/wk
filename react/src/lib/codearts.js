// CodeArts controls use the existing authenticated API helper. These functions
// only prepare explicit operator actions; none of them contacts an upstream.
export const CODEARTS_PROVIDER = 'codearts';
export const CODEARTS_REDIRECT_URI = 'http://127.0.0.1:18686/oauth/callback';

export class CodeArtsInputError extends Error {}

const invalid = message => { throw new CodeArtsInputError(message); };
const text = value => typeof value === 'string' ? value : '';
const unique = values => [...new Set(values)];

export function parseCodeArtsModels(value) {
  const raw = Array.isArray(value) ? value : text(value).split(/[\n,，]+/);
  const models = raw.map(item => text(item).trim()).filter(Boolean).map(item => item.replace(/^codearts\//, ''));
  if (models.length > 200 || models.some(item => !item || new TextEncoder().encode(item).length > 160 || /[\/\\\s\x00-\x1f\x7f?#]/.test(item))) {
    invalid('模型格式不正确：每行一个原生模型 ID，不含斜杠且不超过 160 字节，最多 200 个。');
  }
  return unique(models).sort();
}

function loopbackURL(value) {
  let parsed;
  try { parsed = new URL(text(value).trim()); } catch { invalid('请填写完整的本地回调链接。'); }
  if (parsed.protocol !== 'http:' || !['127.0.0.1', 'localhost', '[::1]'].includes(parsed.hostname)
    || !parsed.port || parsed.username || parsed.password || parsed.hash || parsed.pathname !== '/oauth/callback') {
    invalid('回调地址必须为带端口的本地 HTTP /oauth/callback 地址。');
  }
  return parsed;
}

export function codeArtsLoginRequest(redirectURI, metadataID = '') {
  const redirect = loopbackURL(redirectURI);
  if (redirect.search) invalid('授权回调地址不能包含查询参数。');
  const request = { provider: CODEARTS_PROVIDER, redirect_uri: redirect.href };
  if (metadataID) {
    if (!accountID(metadataID)) invalid('待授权码道账号标识无效。');
    request.metadata_id = metadataID;
  }
  return request;
}

export function codeArtsCallbackRequest(session, callbackURL) {
  if (!session?.session_id) invalid('请先生成码道授权链接。');
  if (session.expires_at && session.expires_at <= Date.now()) invalid('授权会话已过期，请重新生成链接。');
  const callback = loopbackURL(callbackURL);
  const redirect = loopbackURL(session.redirect_uri);
  if (callback.origin !== redirect.origin || callback.pathname !== redirect.pathname) {
    invalid('回调地址与本次授权不一致，请粘贴本次浏览器返回的完整链接。');
  }
  if (!callback.searchParams.get('code') && !(callback.searchParams.get('secret') && callback.searchParams.get('redirect'))) {
    invalid('回调链接缺少授权结果，请复制浏览器地址栏的完整链接。');
  }
  return { provider: CODEARTS_PROVIDER, session_id: session.session_id, callback_url: callback.href };
}

export function codeArtsAuthorizeURL(value) {
  let parsed;
  try { parsed = new URL(text(value)); } catch { invalid('服务返回的授权链接无效，请重新发起授权。'); }
  if (parsed.protocol !== 'https:' || parsed.hostname !== 'codearts.huaweicloud.com'
    || parsed.port || parsed.username || parsed.password || parsed.hash || !parsed.pathname.startsWith('/portal/')) {
    invalid('服务返回的授权链接无效，请重新发起授权。');
  }
  return parsed.href;
}

export function codeArtsSession(body, redirectURI, now = Date.now()) {
  if (!body || typeof body.session_id !== 'string' || !body.session_id || body.session_id.length > 256) {
    invalid('服务未返回有效的授权会话，请重新发起授权。');
  }
  let expires = codeArtsDeadline(body.expires_at);
  if (!expires && Number(body.expires_in) > 0) expires = now + Number(body.expires_in) * 1000;
  return { session_id: body.session_id, authorize_url: codeArtsAuthorizeURL(body.authorize_url),
    redirect_uri: codeArtsLoginRequest(redirectURI).redirect_uri, expires_at: expires };
}

export function codeArtsDeadline(value) {
  if (typeof value === 'number') return Number.isFinite(value) && value > 0 ? (value < 1e12 ? value * 1000 : value) : 0;
  const result = Date.parse(text(value));
  return Number.isFinite(result) && result > 0 ? result : 0;
}

// Never display error.message: an upstream error might contain a callback URL,
// authentication material, or a request dump. Only fixed messages are shown.
export function codeArtsErrorText(error) {
  if (error instanceof CodeArtsInputError) return error.message;
  return ({ 400: '请求格式或授权回调不正确，请核对后重试。',
    401: '管理员认证已失效，请重新解锁控制台。', 403: '当前管理员没有此操作权限。',
    404: '当前服务未提供此码道入口，或账号及会话已不存在。',
    409: '账号或授权状态已变化，请刷新核对；不要重复提交同一授权结果。',
    410: '授权会话已过期，请重新发起授权。',
    429: '请求过于频繁，请稍后重试。',
    503: '码道运行时或安全凭据后端尚未就绪，请检查服务配置。' })[error?.status]
    || '请求未能完成，结果可能已变化。请先刷新状态，不要重复提交授权或修改。';
}

const accountID = value => /^ca_[a-zA-Z0-9_-]{1,128}$/.test(text(value)) ? value : '';
const groupNames = value => unique((Array.isArray(value) ? value : []).filter(item => typeof item === 'string' && item && item !== 'default'));
const nativeModelID = value => {
  const id = text(typeof value === 'string' ? value : value?.id || value?.native_id).trim().replace(/^codearts\//, '');
  return id && new TextEncoder().encode(id).length <= 160 && !/[\/\\\s\x00-\x1f\x7f?#]/.test(id) ? id : '';
};
const modelIDs = value => unique((Array.isArray(value) ? value : []).map(nativeModelID).filter(Boolean)).sort();
const positiveNumber = value => Number.isFinite(value) && value > 0 ? value : 0;

// New servers distinguish manual overrides from discovered models. A supplied
// empty manual list stays empty, even when the effective catalog is populated.
export function codeArtsModelMetadata(value) {
  const discovered = new Map();
  for (const model of Array.isArray(value?.discovered_models) ? value.discovered_models : []) {
    const id = nativeModelID(model);
    if (!id || discovered.has(id)) continue;
    discovered.set(id, { id,
      context_length: positiveNumber(model?.context_length ?? model?.context_window),
      max_output_tokens: positiveNumber(model?.max_output_tokens ?? model?.max_tokens) });
  }
  const discoveredModels = [...discovered.values()].sort((a, b) => a.id.localeCompare(b.id));
  const effective = modelIDs(value?.models);
  const manual = Array.isArray(value?.manual_models) ? modelIDs(value.manual_models)
    : Object.hasOwn(value || {}, 'discovered_models') ? effective.filter(id => !discovered.has(id)) : effective;
  const rawDiscovery = value?.model_discovery || {};
  const status = ['pending', 'running', 'refreshing', 'success', 'ready', 'partial', 'failed', 'error', 'disabled', 'unknown'].includes(rawDiscovery.status) ? rawDiscovery.status : 'unknown';
  const errorCode = ['partial_failure', 'discovery_failed', 'timeout', 'canceled', 'credential_unavailable', 'dpop_binding', 'auth_error', 'credential_error', 'refresh_uncertain', 'model_discovery_failed', 'transport_error', 'rate_limited', 'forbidden', 'unavailable'].includes(rawDiscovery.error_code) ? rawDiscovery.error_code : '';
  return { models: unique([...effective, ...manual, ...discovered.keys()]).sort(), manual_models: manual, discovered_models: discoveredModels,
    model_discovery: { status, last_attempt: codeArtsDeadline(rawDiscovery.last_attempt), last_success: codeArtsDeadline(rawDiscovery.last_success),
      next_refresh: codeArtsDeadline(rawDiscovery.next_refresh), error_code: errorCode } };
}

export function codeArtsAccountDraft(account) {
  const metadata = codeArtsModelMetadata(account);
  return { account_id: account.account_id, label: text(account.label), groups: [...(account.groups || [])],
    originalGroups: [...(account.groups || [])], originalLabel: text(account.label).trim(), originalModels: [...metadata.manual_models],
    manual_models: metadata.manual_models.join('\n') };
}

export function codeArtsAccountView(value) {
  const id = accountID(value?.account_id);
  if (!id) return null;
  const models = codeArtsModelMetadata(value);
  const knownStatus = ['ready', 'disabled', 'refreshing', 'refresh_uncertain', 'refresh_rejected', 'reauthorize_required', 'credential_unavailable', 'credential_error', 'pending_credential', 'unknown'];
  const status = value.status || value.state;
  return { account_id: id, label: text(value.label), enabled: value.enabled === true, source_ref: accountID(value.source_ref) || '',
    ...models, groups: groupNames(value.groups), expires_at: codeArtsDeadline(value.expires_at),
    credential_ref: /^codearts\/[a-zA-Z0-9_/-]{1,200}$/.test(text(value.credential_ref)) ? value.credential_ref : '',
    status: knownStatus.includes(status) ? status : 'unknown', in_flight: typeof value.in_flight === 'number' && Number.isInteger(value.in_flight) && value.in_flight >= 0 ? value.in_flight : null };
}

export function codeArtsSnapshot(body) {
  if (!body || !Array.isArray(body.accounts)) invalid('服务未返回有效的码道账号列表，请刷新核对。');
  const accounts = body.accounts.map(codeArtsAccountView);
  if (accounts.some(account => !account)) invalid('服务返回的码道账号标识无效，请核对版本兼容性。');
  const parameter_compatibility = Array.isArray(body.parameter_compatibility) ? body.parameter_compatibility.filter(rule => /^[a-z_]{1,64}$/.test(text(rule?.parameter)) && ['forwarded', 'alias', 'rejected'].includes(rule?.handling)).map(rule => ({ parameter: rule.parameter, wire_parameter: /^[a-z_]{1,64}$/.test(text(rule.wire_parameter)) ? rule.wire_parameter : '', handling: rule.handling })) : [];
  const scheduling = { bounded_queue: body.scheduling?.bounded_queue === true, affinity: body.scheduling?.affinity === true, soft_reservation: body.scheduling?.soft_reservation === true, temporary_borrowing: body.scheduling?.temporary_borrowing === 'unavailable' ? 'unavailable' : 'unknown' };
  return { enabled: body.enabled === true, available: body.available === true, accounts, parameter_compatibility, scheduling };
}

export function codeArtsAccountUpdate(values) {
  const label = text(values.label).trim();
  if (new TextEncoder().encode(label).length > 200 || /[\x00-\x1f\x7f]/.test(label)) invalid('账号备注最多 200 字节，不能包含控制字符。');
  const groups = groupNames(values.groups);
  if (Array.isArray(values.groups) && values.groups.includes('default')) invalid('码道账号不能加入旧 default 分组，请选择独立分组。');
  const manual = Object.hasOwn(values, 'manual_models') ? values.manual_models : values.models;
  return { label, models: parseCodeArtsModels(manual), groups };
}

// Preserve the full legacy update helper while sending only fields actually
// changed by the combined editor. A label-only edit must not replace catalogs.
export function codeArtsAccountChanges(values) {
  const patch = codeArtsAccountUpdate(values);
  const same = (left, right) => JSON.stringify([...left].sort()) === JSON.stringify([...right].sort());
  const changedGroups = !same(patch.groups, values.originalGroups || []);
  if (!changedGroups) delete patch.groups;
  if (Array.isArray(values.originalModels) && same(patch.models, values.originalModels)) delete patch.models;
  if (typeof values.originalLabel === 'string' && patch.label === values.originalLabel) delete patch.label;
  return { patch, changedGroups };
}

export function codeArtsAccountPath(id) {
  if (!accountID(id)) invalid('账号标识无效，请刷新列表。');
  return `/admin/providers/codearts/accounts/${encodeURIComponent(id)}`;
}

export function codeArtsModelRefreshRequest(id) {
  return { path: `${codeArtsAccountPath(id)}/models/refresh`, options: { method: 'POST' } };
}

export function codeArtsKeyRequest(name, group) {
  const label = text(name).trim();
  const target = text(group).trim();
  if (!target || target === 'default') invalid('请先选择码道独立分组。');
  if (label.length > 128 || target.length > 128 || /[\x00-\x1f\x7f]/.test(label + target)) invalid('密钥名称或分组格式不正确。');
  return { name: label, group: target, providers: [CODEARTS_PROVIDER] };
}

export function codeArtsAuthorizationResult(body) {
  if (body?.status === 'continue') return { state: 'continue', authorize_url: codeArtsAuthorizeURL(body.authorize_url || body.next_url) };
  if (body?.status === 'done' && accountID(body.account_id || body.account?.account_id)) {
    return { state: 'done', account_id: body.account_id || body.account.account_id };
  }
  if (body?.status === 'pending') return { state: 'pending' };
  invalid('服务未返回明确的授权结果，请刷新账号列表后核对。');
}
