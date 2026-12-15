import { providerTime } from './providerAccounts.js';
import { codeArtsAccountPath } from './codearts.js';

const text = value => typeof value === 'string' ? value.slice(0, 512) : '';
const quantity = value => typeof value === 'number' && Number.isFinite(value) ? value : null;
const bool = value => typeof value === 'boolean' ? value : null;
export const entitlementStatusNames = { unknown: '尚无快照', running: '正在采集', ready: '快照已更新', stale: '更新失败，保留成功或旧快照' };
export const rewardStatusNames = { failed: '未完成', checking: '检查中', sending: '已发送', running: '执行中', unknown: '结果未知，禁止重复提交', verification_required: '待人工核验，禁止重复提交', awaiting_confirmation: '等待单独确认', claimed: '已领取，余额尚未据此确认' };
export const entitlementErrorNames = { collection_failed: '部分权益来源读取失败；继续保留成功或旧结果。', operation_failed: '操作未完成，请核对活动状态。', outcome_uncertain: '上游写入结果未知；请核验，避免重复领取。' };

export function rewardTaskView(value) {
  if (!value || typeof value !== 'object') return null;
  return { kind: ['claim', 'confirm', 'benefit'].includes(value.kind) ? value.kind : '', campaign_id: Number.isSafeInteger(value.campaign_id) ? value.campaign_id : null,
    status: Object.hasOwn(rewardStatusNames, value.status) ? value.status : 'unknown', updated_at: providerTime(value.updated_at), next_claim_not_before: providerTime(value.next_claim_not_before),
    error_code: Object.hasOwn(entitlementErrorNames, value.error_code) ? value.error_code : '', requires_confirmation: bool(value.claim?.requires_confirmation) };
}
export function codeArtsEntitlementView(body, id) {
  if (body?.provider !== 'codearts' || body?.account_id !== id || !body.entitlements || typeof body.entitlements !== 'object') throw new Error('权益回执与当前账号不一致');
  const state = body.entitlements, raw = state.snapshot;
  const usage = value => value && typeof value === 'object' ? { source: text(value.source), unit: text(value.unit), total: quantity(value.total), used: quantity(value.used), remaining: quantity(value.remaining) } : null;
  const snapshot = raw && typeof raw === 'object' ? {
    source: text(raw.source), fetched_at: providerTime(raw.fetched_at), end_date: text(raw.end_date), reset_at: providerTime(raw.reset_at), reset_timezone: text(raw.reset_timezone),
    package: raw.package ? { name: text(raw.package.name), status: text(raw.package.status), spec_code: text(raw.package.spec_code), is_credit_package: bool(raw.package.is_credit_package), is_token_package: bool(raw.package.is_token_package) } : null,
    credit_buckets: Array.isArray(raw.credit_buckets) ? raw.credit_buckets.map(bucket => ({ ...usage(bucket), kind: text(bucket.kind), expiring: quantity(bucket.expiring) })) : [], token_usage: usage(raw.token_usage),
  } : null;
  const catalog = state.activities;
  const activities = Array.isArray(catalog?.activities) ? catalog.activities.filter(activity => Number.isSafeInteger(activity?.campaign_id) && activity.campaign_id > 0).map(activity => ({
    campaign_id: activity.campaign_id, type: text(activity.type), title: text(activity.title), status: text(activity.status), claimable: bool(activity.claimable), benefit_unit: text(activity.benefit_unit), benefit_amount: quantity(activity.benefit_amount),
    pending_total_amount: quantity(activity.pending_total_amount), start_time: text(activity.start_time), end_time: text(activity.end_time),
  })) : [];
  const tasks = {};
  if (state.tasks && typeof state.tasks === 'object') for (const [key, value] of Object.entries(state.tasks)) { if (/^(claim|benefit)\/\d+$/.test(key)) tasks[key] = rewardTaskView(value); }
  const last_task = rewardTaskView(state.last_task);
  // A last-task receipt can precede a full task map; never unlock a duplicate
  // write merely because an older server omits that map.
  if (last_task?.kind) { const key = last_task.kind === 'benefit' ? 'benefit/0' : `claim/${last_task.campaign_id}`; if (!tasks[key]) tasks[key] = last_task; }
  return { status: Object.hasOwn(entitlementStatusNames, state.status) ? state.status : 'unknown', last_attempt: providerTime(state.last_attempt), last_success: providerTime(state.last_success), next_refresh: providerTime(state.next_refresh),
    error_code: Object.hasOwn(entitlementErrorNames, state.error_code) ? state.error_code : state.error_code ? 'collection_failed' : '', snapshot, activities,
    activities_source: text(catalog?.source), activities_fetched_at: providerTime(catalog?.fetched_at), tasks, last_task,
    settings: { enabled: state.settings?.enabled === true, auto_claim: state.settings?.auto_claim === true, interval_seconds: Number.isInteger(state.settings?.interval_seconds) && state.settings.interval_seconds >= 60 && state.settings.interval_seconds <= 86400 ? state.settings.interval_seconds : 3600 } };
}
export function codeArtsEntitlementSettings(value) {
  if (typeof value?.enabled !== 'boolean' || typeof value?.auto_claim !== 'boolean' || !Number.isInteger(value?.interval_seconds) || value.interval_seconds < 60 || value.interval_seconds > 86400) throw new Error('权益采集间隔须为 60 到 86400 秒的整数');
  return { enabled: value.enabled, interval_seconds: value.interval_seconds, auto_claim: value.auto_claim };
}
export function rewardPermission(state, kind, campaignID = 0, now = Date.now()) {
  const task = state?.tasks?.[kind === 'benefit' ? 'benefit/0' : `claim/${campaignID}`];
  if (!state || state.status === 'running') return { allowed: false, reason: '请等待当前权益操作结束。' };
  if (['unknown', 'verification_required', 'checking', 'sending', 'running'].includes(task?.status)) return { allowed: false, reason: '已有操作结果待核验，不能重复发送。' };
  if (kind === 'confirm') return { allowed: task?.status === 'awaiting_confirmation' && task.requires_confirmation === true, reason: '仅可确认明确等待确认的领取结果。' };
  if (task?.status === 'awaiting_confirmation') return { allowed: false, reason: '已有领取等待单独确认。' };
  if (task?.next_claim_not_before && task.next_claim_not_before > now) return { allowed: false, reason: '仍在网关领取频率限制期间。' };
  if (kind === 'benefit') return { allowed: task?.status !== 'claimed', reason: '福利领取已记录，不能重复提交。' };
  const activity = state.activities.find(value => value.campaign_id === campaignID);
  return { allowed: activity?.claimable === true, reason: '请先读取明确可领取的活动状态。' };
}
export function codeArtsEntitlementRequest(id, operation, campaignID) {
  const base = codeArtsAccountPath(id);
  if (operation === 'read') return { path: `${base}/entitlements`, options: { cache: 'no-store' } };
  if (operation === 'refresh') return { path: `${base}/entitlements/refresh`, options: { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: '{}' } };
  if (operation === 'benefit') return { path: `${base}/benefit/claim`, options: { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: '{}' } };
  if (!['claim', 'confirm'].includes(operation) || !Number.isSafeInteger(campaignID) || campaignID <= 0) throw new Error('活动标识无效');
  return { path: `${base}/activities/${campaignID}/${operation}`, options: { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: '{}' } };
}
