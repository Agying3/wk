import { accountReason, accountState, ACCOUNT_BATCH_SIZE } from './accountManagement.js';
import { codeArtsModelMetadata } from './codearts.js';

export const providerNames = Object.freeze({ __proto__: null, workbuddy: '腾讯 WorkBuddy', codearts: '华为云码道', raccoon: '商汤小浣熊' });
export const providerStateNames = { healthy: '可用', cooling: '冷却 / 熔断', model_cooling: '模型限流', disabled: '已停用', unavailable: '暂不可用', unknown: '待确认' };
export const providerStateColors = { healthy: 'green', cooling: 'orange', model_cooling: 'gold', disabled: 'red', unavailable: 'orange' };
const text = value => typeof value === 'string' ? value : '';
const actions = new Set(['clear-local', 'enable', 'disable', 'clear-cooldown', 'groups', 'delete', 'label', 'models', 'checkin', 'keepalive']);
const legacyActions = ['enable', 'disable', 'clear-cooldown', 'groups', 'delete', 'checkin', 'keepalive'];
const reasons = {
  manually_disabled: '管理员手动停用', import_pending: '导入后等待启用', session_expired: '登录会话已失效',
  risk_threshold: '连续风险提示，已自动停用', disabled_unknown: '已停用，原因为未知',
  authentication_isolated: '认证隔离中', circuit_breaker: '服务故障熔断中', group_required: '分组待补办，请再次导入或手动设置', model_disabled: '模型已禁用', reserve_credits: '余额未知或已达到保留积分门槛', catalog_required: '请先采集模型目录', authorization_required: '需要重新授权', account_restricted: '上游账号受限，请按上游提示处理', deletion_pending: '删除尚未完成，请重试', disabled: '账号已停用', account_disabled: '账号已停用', no_group: '尚未分配独立分组', no_models: '尚无可用模型目录', credential_unavailable: '凭据暂时不可用', credential_error: '凭据状态需要检查', refresh_uncertain: '续期结果待恢复', refresh_rejected: '续期被拒绝，请重新授权', reauthorize_required: '需要重新授权', cooling: '等待冷却恢复', cooldown: '等待冷却恢复', rate_limited: '上游限流', model_cooling: '部分模型正在冷却', refreshing: '正在续期', unavailable: '运行时暂不可用', runtime_unavailable: '运行时暂不可用', not_configured: '供应商尚未配置', no_capacity: '暂时没有请求容量', insufficient_balance: '额度暂不可用', insufficient_quota: '额度暂不可用' };

export function providerAccountRef(value) {
  const provider = text(value?.provider);
  const account_id = text(value?.account_id);
  if (!Object.hasOwn(providerNames, provider) || !account_id || account_id.length > 256 || /[\x00-\x1f\x7f]/.test(account_id)) throw new Error('无效的供应商账号标识');
  return { provider, account_id };
}
export const providerAccountKey = value => { const ref = providerAccountRef(value); return JSON.stringify([ref.provider, ref.account_id]); };
export const providerAccountPath = value => { const ref = providerAccountRef(value); return `/admin/accounts/${encodeURIComponent(ref.provider)}/${encodeURIComponent(ref.account_id)}`; };

export function providerTime(value) {
  if (value === null || value === undefined || value === '') return null;
  const millis = typeof value === 'number' ? value * (value < 1e12 ? 1000 : 1) : Date.parse(value);
  return Number.isFinite(millis) && millis > 0 && new Date(millis).getUTCFullYear() > 1 ? millis : null;
}
export function providerAccountView(value) {
  // Display parsing is deliberately broader than the write-reference validator.
  // Unknown providers never inherit legacy grants or issue provider API calls.
  if (value && typeof value.provider === 'string' && !Object.hasOwn(providerNames, value.provider)) {
    const provider = value.provider.slice(0, 80), account_id = text(value.account_id).slice(0, 256);
    return { provider, account_id, key: JSON.stringify(['unsupported', provider, account_id]),
      name: text(value.name || value.label || value.nickname).slice(0, 200) || '未知供应商账号',
      readOnly: true, actions: [], enabled: false, disabled: true, groups: [], groups_known: false,
      in_flight: null, expires_at_ms: null, region: 'unknown', availability: 'unknown' };
  }
  const ref = providerAccountRef(value);
  const isCodeArts = ref.provider === 'codearts';
  const memberships = Array.isArray(value.groups) ? [...new Set(value.groups.filter(g => typeof g === 'string' && g && (!isCodeArts || g !== 'default')))] : [];
  const enabled = typeof value.enabled === 'boolean' ? value.enabled : value.disabled === false;
  const result = { ...value, ...ref, key: providerAccountKey(ref), uid: ref.provider === 'workbuddy' ? ref.account_id : undefined,
    name: text(value.name || value.label || value.nickname) || '未命名账号', groups: memberships, groups_known: Array.isArray(value.groups) && !value.groups_error,
    enabled, disabled: !enabled,
    actions: Array.isArray(value.capabilities?.actions) ? [...new Set(value.capabilities.actions.filter(a => actions.has(a)))] : Array.isArray(value.actions) ? [...new Set(value.actions.filter(a => actions.has(a)))] : ref.provider === 'workbuddy' ? legacyActions : [],
    in_flight: typeof value.in_flight === 'number' && Number.isInteger(value.in_flight) && value.in_flight >= 0 ? value.in_flight : null,
    expires_at_ms: providerTime(value.expires_at) || providerTime(value.token_expires_at), region: isCodeArts ? 'cn' : value.region || 'cn',
  };
  if (isCodeArts) { Object.assign(result, codeArtsModelMetadata(value)); result.discovered_models = normalizeDiscoveredModelMetadata(value.discovered_models, result.discovered_models); }
  return result;
}
export function providerAccountsSnapshot(body) {
  if (!Array.isArray(body?.accounts) || !body?.providers || typeof body.providers !== 'object') throw new Error('账号清单格式不完整');
  const accounts = body.accounts.map((value, index) => {
    const account = providerAccountView(value);
    return account.readOnly ? { ...account, key: JSON.stringify(['unsupported', account.provider, account.account_id, index]) } : account;
  });
  if (new Set(accounts.map(a => a.key)).size !== accounts.length) throw new Error('账号清单包含重复标识');
  const providers = Object.fromEntries(Object.keys(providerNames).filter(provider => provider !== 'raccoon' || body.providers.raccoon).map(provider => {
    const entry = body.providers[provider];
    return [provider, { enabled: entry?.enabled === true || entry?.configured === true, available: entry?.available === true, failed: !!entry?.error && entry?.error?.code !== 'not_configured' || !entry }];
  }));
  return { accounts, providers, partial: body.partial === true || Object.values(providers).some(p => p.failed) };
}
export function providerAccountState(account, now = Date.now()) {
  if (account.readOnly) return 'unknown';
  if (!account.enabled) return 'disabled';
  if (account.provider === 'workbuddy') {
    if (account.availability_reason === 'reserve_credits') return 'unavailable';
    return accountState(account, now);
  }
  if ((providerTime(account.cooldown_until) || 0) > now) return 'cooling';
  if (account.provider === 'raccoon' && Object.values(account.blocked_models || {}).some(until => until * 1000 > now)) return 'model_cooling';
  if (Array.isArray(account.blocked_models) && account.blocked_models.length) return 'model_cooling';
  if (account.availability === 'cooldown') return 'cooling';
  if (account.availability === 'model_blocked') return 'model_cooling';
  if (account.availability === 'available') return 'healthy';
  return account.availability === 'unknown' || !account.availability ? 'unknown' : 'unavailable';
}
export function providerAccountReason(account) {
  if (account.readOnly) return '当前控制台不支持此供应商，仅显示兼容摘要，请升级控制台后管理';
  if (account.availability_reason === 'deletion_pending') return reasons.deletion_pending;
  if (account.provider === 'workbuddy') {
    const code = account.disabled_reason || account.availability_reason || account.reason;
    return Object.hasOwn(reasons, code) ? reasons[code] : accountReason(code);
  }
  if (account.provider === 'raccoon' && !account.enabled && account.disabled_reason === 'account_restricted') {
    const code = ['200108', '200109'].includes(account.restriction_code) ? '（' + account.restriction_code + '）' : '';
    const status = account.credential_status === 'reauthorize_required' ? '需更新授权'
      : account.recovery_error === 'invalid_request' ? '复查请求被拒，限制状态未知'
      : account.recovery_error === 'no_eligible_model' ? '暂无可用检测模型'
      : account.next_recovery_at ? '等待自动检查' : '暂无自动检查计划';
    return '上游受限' + code + '，' + status;
  }
  if (account.provider === 'raccoon' && account.availability_reason === 'authorization_required' && account.enabled) {
    if (account.renewing) return '正在续期';
    if (account.renew_blocked) return '请检查设备与授权';
    if (account.renewable && account.auto_renew_enabled !== false && !account.renew_error && (account.renew_pending || account.renew_blocked === false)) return '等待续期';
  }
  if (account.provider === 'raccoon' && account.enabled === false && !['group_required', 'deletion_pending'].includes(account.availability_reason)) {
    return ({ manual: '管理员手动停用', import_pending: '导入后等待启用' })[account.disabled_reason] || '已停用，原因为未知';
  }
  const code = account.availability_reason || account.credential_status || account.refresh_status || account.state;
  return reasons[code] || (code && !['ready', 'available', 'healthy'].includes(code) ? '请在详情中核对账号状态' : '');
}
export const supportsAccountAction = (account, action) => !account?.readOnly && Object.hasOwn(providerNames, account?.provider || '') && (account?.provider === 'workbuddy' && !account.capabilities?.online_actions && ['checkin', 'keepalive'].includes(action) || action === 'models' && account?.capabilities?.manual_models === true || action === 'label' && account?.capabilities?.label === true || account?.actions?.includes(action) === true);
export const workBuddyOnly = accounts => accounts.length > 0 && accounts.every(a => a.provider === 'workbuddy');

// Older servers may only send the admission flag and the previous snapshot.
export const raccoonBalanceUnconfirmed = a => a.balance_unconfirmed ?? (!!a.exhausted && (a.balance == null || a.balance > 0));

export function raccoonSummary(accounts) {
  const result = { total: 0, available: 0, known: 0, points: 0, uncollected: 0, uncertain: 0, unknownCharges: 0, pendingBalance: 0 };
  for (const a of accounts) {
    if (a.provider !== 'raccoon') continue;
    result.total++;
    if (a.enabled && a.available) result.available++;
    if (a.unknown_charges > 0) {
      result.unknownCharges += a.unknown_charges;
      result.uncertain++;
    } else if (raccoonBalanceUnconfirmed(a)) {
      result.pendingBalance++;
    } else if (!a.balance_at || !Number.isFinite(a.effective_credits)) {
      result.uncollected++;
    } else {
      result.known++;
      result.points += Math.max(0, a.effective_credits);
    }
  }
  return result;
}

const needsManualRenewal = a => !a.renewable || a.renew_blocked || a.auto_renew_enabled === false ||
  (!!a.renew_error && a.renew_error !== 'rate_limited');

export function raccoonRenewalLabel(account) {
  if (account.provider !== 'raccoon') return '';
  if (account.renewing) return '正在续期';
  if (account.renew_blocked) return '需核对授权';
  if (account.renew_error === 'rate_limited') return '续期限流';
  if (account.renew_error) return '需更新授权';
  if (!account.renewable) return '仅手动更新';
  if (!account.enabled) return '续期已暂停';
  if (account.auto_renew_enabled === false) return '仅手动续期';
  if (account.renew_pending) return '等待续期';
  if (account.credential_status === 'reauthorize_required' && account.expires_at_ms <= Date.now()) return account.renew_blocked === false ? '等待续期' : '需核对授权';
  if (account.credential_status === 'reauthorize_required' && account.expires_at_ms > Date.now()) return '需核对授权';
  return '自动续期';
}

export function filterProviderAccounts(accounts, filters, now = Date.now()) {
  const query = text(filters.search).trim().toLowerCase();
  return accounts.filter(account => {
    const expiry = account.expires_at_ms;
    return (!query || [account.name, account.account_id, account.export_uid, providerNames[account.provider], providerAccountReason(account)].join(' ').toLowerCase().includes(query)) &&
      (!filters.provider || filters.provider === 'all' || account.provider === filters.provider) &&
      (filters.status === 'all' || providerAccountState(account, now) === filters.status) &&
      (filters.region === 'all' || account.region === filters.region) &&
      (filters.group === 'all' || (filters.group === '__unassigned' ? account.groups_known && !account.groups.length : account.groups.includes(filters.group))) &&
      (filters.expiry === 'all' || (filters.expiry === 'rc_manual' ? account.provider === 'raccoon' && needsManualRenewal(account) :
        filters.expiry === 'rc_supplied' ? account.provider === 'raccoon' && !!account.renewable :
        filters.expiry === 'unknown' ? !expiry : filters.expiry === 'expired' ? expiry && expiry <= now : expiry && expiry > now && expiry <= now + 86400000));
  });
}
export function compatibleProviderGroups(groups, accounts, mode = 'replace') {
  return groups.filter(group => typeof group?.name === 'string' && accounts.every(account => {
    if (account.provider === 'codearts' && (group.name === 'default' || group.region === 'global')) return false;
    return mode === 'remove' || !group.region || group.region === 'all' || group.region === account.region;
  }));
}

export function raccoonClaimCurrent(account, now = Date.now()) {
  const day = ms => Math.floor((ms + 8 * 3600000) / 86400000);
  return !!account.claim_at && day(account.claim_at * 1000) === day(now) && !account.refresh_errors?.tasks;
}

export function raccoonDetailSections(account) {
  const claim = account.daily_claim;
  const status = ({ claimed: '已领取', claimable: '可在官网领取' })[claim?.status];
  const stale = key => account.refresh_errors?.[key] ? '（最近采集失败，显示上次结果）' : '';
  const daily = status ? status + (claim.points == null ? '' : ' · ' + claim.points + ' 积分') : '未知';
  const time = value => value ? new Date(value * 1000).toLocaleString() : '尚无记录';
  const renewal = account.renewing ? '正在续期或核对上次结果'
    : account.renew_error ? ({ refresh_rejected: '刷新令牌被拒绝，请更新授权', refresh_uncertain: '续期结果不明确，已停止重试，请更新授权', refresh_unchanged: '上游未续期，请更新授权', rate_limited: '上游限流，等待重试' })[account.renew_error] || '续期失败，请核对授权'
    : !account.renewable ? '无可用刷新令牌，需手动更新授权'
    : account.renew_blocked ? '上游拒绝授权，自动续期已停止，请检查设备与授权'
    : !account.enabled ? '账号停用，已暂停自动续期'
    : account.auto_renew_enabled === false ? '自动续期已关闭，可手动保活'
    : account.renew_pending ? '授权被拒，等待续期'
    : account.credential_status === 'reauthorize_required' && account.expires_at * 1000 > Date.now() ? '请核对授权状态'
    : account.credential_status === 'reauthorize_required' ? raccoonRenewalLabel(account)
    : '启用，到期前 ' + ((account.renew_before_seconds || 600) % 60 === 0 ? (account.renew_before_seconds || 600) / 60 + ' 分钟' : account.renew_before_seconds + ' 秒') + '自动续期';
  const rows = [
    ['id', '账号 ID', account.account_id], ['groups', '分组', account.groups.join('、') || '未分组'],
    ['disabled_reason', '停用原因', account.enabled ? '未停用' : ({ manual: '管理员手动停用', import_pending: '导入后等待启用', account_restricted: '上游账号受限' })[account.disabled_reason] || '已停用，原因为未知'],
    ['disabled_at', '停用时间', account.disabled_at ? time(account.disabled_at) : '无记录'],
    ['auth', '凭据状态', account.credential_status === 'reauthorize_required' && raccoonRenewalLabel(account) === '等待续期' ? '等待续期' : ({ ready: '已验证', unverified: '待采集验证', reauthorize_required: '需要重新授权' })[account.credential_status] || '未知'],
    ['profile', '上游 UID（导入值）', account.export_uid || '未提供'],
    ['expiry', '凭据有效期', time(account.expires_at) + (account.reauthorize_soon ? '（24 小时内到期）' : '')],
    ['renewal', '自动续期', renewal], ['renewed_at', '最近续期成功', time(account.last_renew_at)],
    ...(account.renew_after > Date.now() / 1000 ? [['renew_after', '自动续期等待至', time(account.renew_after)]] : []),
    ['recovery', '受限复查', account.recovery_error === 'invalid_request' ? '请求未被接受，限制状态未知。下次会重新查询模型目录。' + (account.recovery_status ? ' HTTP ' + account.recovery_status : '') + (account.recovery_model ? ' · ' + account.recovery_model : '') : account.recovery_error || '无异常记录'],
    ['claim', '每日积分', !account.claim_at ? '未采集' : raccoonClaimCurrent(account) ? daily : '上次状态为' + daily + '，请重新采集'],
    ['claim_at', '领取状态采集时间', time(account.claim_at) + stale('tasks')],
    ['session', '上次会话检查', time(account.session_at) + (account.trusted_device == null ? '' : account.trusted_device ? ' · 受信任设备' : ' · 非受信任设备') + stale('session')],
    ['bills_at', '积分流水采集时间', time(account.bills_at) + stale('usage')],
    ['bills', '最近积分流水（最多 60 条）', !account.bills_at ? '未采集' : (account.bills || []).map(b => time(b.created_at) + '  ' + b.biz_type + '  ' + b.points).join('\n') || (account.bill_count ? '请加载完整详情' : '暂无流水')], ['balance', '积分快照', account.balance ?? '未知'],
    ['effective', '预计可用积分', raccoonBalanceUnconfirmed(account) ? '付费请求被拒，余额待核对' : account.effective_credits ?? '未知'],
    ['spent', '采集后已知消耗', account.estimated_spent ?? 0],
    ['unknown', '采集后费用未知的请求', account.unknown_charges ?? 0],
    ['last_success', '最近成功', time(account.last_success_at)], ['last_failure', '最近失败', time(account.last_failure_at)],
    ['backoff', '连续失败 / 熔断次数', (account.consecutive_failures || 0) + ' / ' + (account.backoff_count || 0)],
    ['pending', '待补办分组', account.pending_groups?.join('、') || '无'],
    ['balance_at', '余额采集时间', time(account.balance_at)], ['models_at', '模型采集时间', time(account.models_at)],
    ['weight', '调度权重', account.weight ?? 1], ['reserve_credits', '保留积分', account.reserve_credits ?? '未设置'],
    ['disabled_models', '禁用模型', (account.disabled_models || []).map(name => 'raccoon/' + name).join('、') || '无'],
    ['models', '模型及积分倍率', (account.catalog || []).map(m => 'raccoon/' + m.name + '  × ' + (m.billing_effective_multiplier ?? '未知')).join('\n') || '请先采集模型目录'],
    ['status', '最近采集错误', account.refresh_error === 'resource_forbidden' ? '上游拒绝访问部分采集资源，请检查该资源的权限' : account.refresh_error || '无'], ['error', '最近推理错误', account.last_error || '无'],
    ['usage', '成功 / 失败', (account.success_count || 0) + ' / ' + (account.failure_count || 0)],
    ['cooldown', '模型限制', Object.entries(account.blocked_models || {}).map(([name, until]) => name + '  ' + time(until)).join('\n') || '无'],
  ].map(([key, label, value]) => ({ key, label, value }));
  return [{ key: 'raccoon', title: '商汤小浣熊', rows }];
}

export function codeArtsDetailSections(details, account) {
  const info = { ...account, ...(details || {}) };
  const metadata = codeArtsModelMetadata(info);
  metadata.discovered_models = normalizeDiscoveredModelMetadata(info.discovered_models, metadata.discovered_models);
  const display = value => typeof value === 'string' && value ? value : '未知';
  const date = value => { const millis = providerTime(value); return millis ? new Date(millis).toLocaleString() : '未知'; };
  const rows = entries => entries.map(([key, label, value]) => ({ key, label, value }));
  const reference = typeof info.credential_ref === 'string' && /^codearts\/accounts\/[A-Za-z0-9_./-]+$/.test(info.credential_ref) ? info.credential_ref : '未知';
  return [
    { key: 'basic', title: '基础信息', rows: rows([
      ['provider', '供应商', providerNames.codearts], ['account_id', '账号 ID', account.account_id], ['label', '备注', display(info.label || account.name)],
      ['region', '区域', '中国区'], ['groups', '独立分组', account.groups_known === false ? '读取失败，成员关系未知' : account.groups.join('、') || '未分配'], ['state', '准入状态', providerStateNames[providerAccountState(account)]],
      ['reason', '状态说明', providerAccountReason(account) || '—'], ['in_flight', '在途请求', account.in_flight === null ? '未知' : String(account.in_flight)],
    ]) },
    { key: 'credential', title: '凭据与恢复状态', note: '只显示安全引用和状态。需要重新授权时，请在添加账号页完成浏览器授权。', rows: rows([
      ['reference', '本机凭据引用', reference], ['credential_status', '凭据状态', display(info.credential_status || info.state)], ['refresh_status', '续期状态', display(info.refresh_status)],
      ['expires_at', '凭据到期', date(info.expires_at)], ['cooldown_until', '冷却截止', date(info.cooldown_until)], ['created_at', '登记时间', date(info.created_at)],
    ]) },
    { key: 'models', title: '模型目录', note: '目录和适配器能力不代表所有模型均经过真实推理或图片验证。具体模型能力以能力元数据和账号权限为准。', rows: rows([
      ['discovered_models', '自动发现', metadata.discovered_models.map(model => `codearts/${model.id}${model.name && model.name !== model.id ? `（${model.name}）` : ''}`).join('\n') || '尚无成功目录'],
      ['discovery_status', '目录更新状态', ({ unknown: '尚无更新记录', refreshing: '正在更新', ready: '目录已就绪', partial: '部分来源更新成功，其余保留上次结果', failed: '更新失败，保留上次成功结果' })[metadata.model_discovery.status] || '待确认'],
      ['discovery_error', '目录更新说明', ({ partial_failure: '部分目录暂时不可用', discovery_failed: '目录读取未成功', timeout: '读取超时', canceled: '读取已中止', credential_unavailable: '凭据暂时不可用', dpop_binding: '凭据绑定需要检查' })[metadata.model_discovery.error_code] || '—'],
      ['manual_models', '手填备用 / 补充', metadata.manual_models.map(id => `codearts/${id}`).join('\n') || '未填写'],
      ['last_success', '目录最近成功', date(metadata.model_discovery.last_success)], ['last_attempt', '目录最近尝试', date(metadata.model_discovery.last_attempt)],
      ['next_refresh', '目录下次更新', date(metadata.model_discovery.next_refresh)],
    ]) },
  ];
}

const capabilityNames = ['images', 'tools', 'reasoning', 'structured_output', 'audio', 'video', 'files'];
const capabilityStates = new Set(['supported', 'unsupported', 'unknown']);
export function normalizeDiscoveredModelMetadata(input, fallback = []) {
  if (!Array.isArray(input)) return fallback;
  const ids = new Set(); const output = [];
  for (const item of input) {
    const id = typeof item === 'string' ? item : item?.id;
    if (typeof id !== 'string' || !id || ids.has(id) || new TextEncoder().encode(id).length > 160 || /[\\/\s\x00-\x1f\x7f?#]/.test(id)) continue;
    ids.add(id);
    const capabilities = {};
    for (const key of capabilityNames) {
      const entry = item?.capabilities?.[key];
      capabilities[key] = { state: capabilityStates.has(entry?.state) ? entry.state : 'unknown', source: typeof entry?.source === 'string' ? entry.source.slice(0, 128) : '', observed_at: providerTime(entry?.observed_at) };
    }
    const pricing = item?.pricing && typeof item.pricing === 'object' ? {
      source: typeof item.pricing.source === 'string' ? item.pricing.source.slice(0, 128) : '',
      current_ratio_display: typeof item.pricing.current_ratio_display === 'string' ? item.pricing.current_ratio_display.slice(0, 64) : '',
      current_rate_confirmed: item.pricing.current_rate_confirmed === true,
      observed_at: providerTime(item.pricing.observed_at),
      credit: Array.isArray(item.pricing.credit) ? item.pricing.credit.slice(0, 32).map(credit => ({ ratio_display: typeof credit?.ratio_display === 'string' ? credit.ratio_display.slice(0, 64) : '', before_display_ratio: typeof credit?.before_display_ratio === 'string' ? credit.before_display_ratio.slice(0, 64) : '', time_slot_id: typeof credit?.time_slot_id === 'string' ? credit.time_slot_id.slice(0, 64) : null })) : [],
      time_slots: Object.fromEntries(Object.entries(item.pricing.time_slots || {}).slice(0, 32).filter(([key]) => /^[A-Za-z0-9_-]{1,64}$/.test(key)).map(([key, slot]) => [key, {
        timezone: typeof slot?.timezone === 'string' ? slot.timezone.slice(0, 64) : '', schedule: typeof slot?.schedule === 'string' ? slot.schedule.slice(0, 64) : null,
        duration: typeof slot?.duration === 'number' && Number.isFinite(slot.duration) ? slot.duration : null, timeunit: typeof slot?.timeunit === 'string' ? slot.timeunit.slice(0, 32) : '', default: slot?.default === true,
      }])),
    } : null;
    output.push({ id, name: typeof item === 'object' && typeof item.name === 'string' ? item.name.slice(0, 160) : id, benefit: typeof item?.benefit === 'boolean' ? item.benefit : null,
      context_window: Number.isSafeInteger(item?.context_window) && item.context_window > 0 ? item.context_window : Number.isSafeInteger(item?.context_length) && item.context_length > 0 ? item.context_length : 0,
      max_tokens: Number.isSafeInteger(item?.max_tokens) && item.max_tokens > 0 ? item.max_tokens : Number.isSafeInteger(item?.max_output_tokens) && item.max_output_tokens > 0 ? item.max_output_tokens : 0,
      capabilities, pricing, metadata_observed_at: providerTime(item?.metadata_observed_at) });
  }
  return output;
}

// Explicit provider identities must survive every receipt. An ambiguous response
// stops further submissions; it must never be retried automatically.
export async function runProviderAccountBatch(accounts, send, { cancelled = () => false, onResult = () => {} } = {}) {
  const targets = [...new Map(accounts.map(value => { const ref = providerAccountRef(value); return [providerAccountKey(ref), ref]; })).values()];
  const rows = [];
  let stopped = false;
  const report = row => { const safe = { ...row, key: providerAccountKey(row) }; rows.push(safe); onResult(safe); };
  for (let start = 0; start < targets.length; start += ACCOUNT_BATCH_SIZE) {
    const chunk = targets.slice(start, start + ACCOUNT_BATCH_SIZE);
    if (stopped || cancelled()) { chunk.forEach(ref => report({ ...ref, status: 'cancelled', detail: '未提交' })); continue; }
    try {
      const response = await send(chunk.map(ref => ({ ...ref })));
      if (!Array.isArray(response?.results) || response.results.length !== chunk.length || response.results.some((row, i) => providerAccountKey(row) !== providerAccountKey(chunk[i]) || !['success', 'failed', 'cancelled', 'skipped'].includes(row.status))) throw new Error('receipt');
      response.results.forEach(row => report({ ...providerAccountRef(row), status: row.status === 'skipped' ? 'cancelled' : row.status, detail: row.status === 'skipped' ? '服务端已停止批次，此项未执行' : text(row.detail) || (row.status === 'success' ? '操作成功' : '请刷新后核对'), code: text(row.code), retryable: row.retryable === true }));
      if (response.stop || response.results.some(row => row.status === 'skipped')) stopped = true;
    } catch {
      stopped = true;
      chunk.forEach(ref => report({ ...ref, status: 'failed', detail: '未收到完整操作回执，状态可能已变化；请刷新核对后再决定是否重试。', retryable: false }));
    }
  }
  return rows;
}

export function providerAccountCSV(accounts) {
  const cell = value => { let content = String(value ?? ''); if (/^[=+\-@\t\r]/.test(content)) content = `'${content}`; return `"${content.replaceAll('"', '""')}"`; };
  return '\ufeff' + [['供应商', '账号 ID', '昵称', '区域', '状态', '分组', '在途'], ...accounts.map(a => [providerNames[a.provider] || a.provider + '（只读）', a.account_id, a.name, a.region, providerStateNames[providerAccountState(a)], a.groups.join(';'), a.in_flight ?? '未知'])].map(row => row.map(cell).join(',')).join('\r\n');
}

export function accountPolicyDraft(account) {
  return {
    policy_revision: account.policy_revision,
    weight: account.weight ?? 1,
    reserve_credits: account.reserve_credits ?? null,
    disabled_models: [...(account.disabled_models || [])],
  };
}
