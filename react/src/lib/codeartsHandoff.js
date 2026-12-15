import { providerTime } from './providerAccounts.js';
import { codeArtsAccountPath } from './codearts.js';

const phases = new Set(['waiting', 'pausing', 'waiting_for_work', 'sending', 'received_pending', 'source_retired', 'reclaiming', 'complete', 'aborted', 'unknown']);
const phaseNames = { waiting: '等待来源发送', pausing: '正在停用来源账号', waiting_for_work: '等待来源请求结束', sending: '正在安全传输凭据', received_pending: '目标账号已登记，待完成迁移', source_retired: '来源凭据已退役，等待完成', reclaiming: '正在撤销目标并取回来源', complete: '迁移完成', aborted: '交接已取消', unknown: '结果未知，请查询状态后恢复' };
const text = value => typeof value === 'string' ? value : '';
export const handoffPhaseNames = phaseNames;

export function codeArtsDestinationURL(value) {
  let url; try { url = new URL(text(value).trim()); } catch { throw new Error('目标 WorkBuddy2API 地址无效'); }
  const loopback = ['localhost', '127.0.0.1', '[::1]'].includes(url.hostname.toLowerCase());
  if (url.username || url.password || url.search || url.hash || (url.protocol !== 'https:' && !(loopback && url.protocol === 'http:')) || !url.host || (url.pathname !== '/' && url.pathname !== '')) throw new Error('目标地址须为 HTTPS 根地址；HTTP 仅允许 localhost 回环地址');
  return url.origin;
}
export function codeArtsHandoffID(value) {
  const id = text(value).trim();
  if (!/^cah_[0-9a-f]{40}$/.test(id)) throw new Error('迁移票据 ID 格式无效');
  return id;
}
export function codeArtsReceiveTicketRequest(groups, expiresInSeconds = 600) {
  if (Array.isArray(groups) && groups.some(group => typeof group !== 'string' || !group.trim() || group.trim() === 'default' || group.length > 128 || /[\x00-\x1f\x7f]/.test(group))) throw new Error('目标独立分组格式无效');
  const safeGroups = [...new Set((Array.isArray(groups) ? groups : []).filter(group => typeof group === 'string' && group.trim() && group.trim() !== 'default').map(group => group.trim()))];
  if (!safeGroups.length || !Number.isInteger(expiresInSeconds) || expiresInSeconds < 60 || expiresInSeconds > 3600) throw new Error('请选择至少一个码道独立分组，并设置 60 到 3600 秒的有效期');
  return { path: '/admin/providers/codearts/handoffs/receive-tickets', options: { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ groups: safeGroups, expires_in_seconds: expiresInSeconds }) } };
}
export function codeArtsHandoffRequest(accountID, destinationURL, handoffID, token) {
  const id = codeArtsHandoffID(handoffID), destination_url = codeArtsDestinationURL(destinationURL), secret = text(token).trim();
  if (!/^ca_[A-Za-z0-9_-]{1,128}$/.test(text(accountID)) || !/^ht_[0-9a-f]{40}$/.test(secret)) throw new Error('来源账号或一次性票据格式无效');
  const body = { destination_url, handoff_id: id, token: secret };
  return { handoff_id: id, account_id: accountID, destination_url, token: secret, path: `${codeArtsAccountPath(accountID)}/handoffs`, options: { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) } };
}
export function codeArtsHandoffStatusRequest(id) {
  return { path: `/admin/providers/codearts/handoffs/${encodeURIComponent(codeArtsHandoffID(id))}`, options: { cache: 'no-store' } };
}
export function codeArtsHandoffRotateRequest(id, expiresInSeconds = 600) {
  if (!Number.isInteger(expiresInSeconds) || expiresInSeconds < 60 || expiresInSeconds > 3600) throw new Error('有效期须为 60 到 3600 秒');
  return { path: `/admin/providers/codearts/handoffs/${encodeURIComponent(codeArtsHandoffID(id))}/rotate-ticket`, options: { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ expires_in_seconds: expiresInSeconds }) } };
}
export function codeArtsHandoffAbortRequest(id) {
  return { path: `/admin/providers/codearts/handoffs/${encodeURIComponent(codeArtsHandoffID(id))}/abort`, options: { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: '{}' } };
}
export function codeArtsHandoffReclaimRequest(id, destination) {
  const handoff_id = codeArtsHandoffID(id);
  if (destination?.handoff_id !== handoff_id) throw new Error('取回请求必须使用当前交接的同一票据');
  const destination_url = codeArtsDestinationURL(destination.destination_url), token = text(destination.token).trim();
  if (!/^ht_[0-9a-f]{40}$/.test(token)) throw new Error('一次性票据格式无效，请使用目标提供的有效票据');
  return { path: `/admin/providers/codearts/handoffs/${encodeURIComponent(handoff_id)}/reclaim`, options: { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ destination_url, handoff_id, token }) } };
}
export function codeArtsHandoffView(value, fallbackID = '') {
  if (!value || typeof value !== 'object') throw new Error('迁移状态格式无效');
  const handoff_id = codeArtsHandoffID(value.handoff_id || fallbackID);
  if (fallbackID && handoff_id !== fallbackID) throw new Error('迁移回执与当前票据不一致');
  const phase = phases.has(value.phase) ? value.phase : value.state === 'waiting' ? 'waiting' : 'unknown';
  return { handoff_id, role: ['source', 'target'].includes(value.role) ? value.role : '', account_id: /^ca_[A-Za-z0-9_-]{1,128}$/.test(text(value.account_id)) ? value.account_id : '', target_account_id: /^ca_[A-Za-z0-9_-]{1,128}$/.test(text(value.target_account_id)) ? value.target_account_id : '', state: phases.has(value.state) ? value.state : 'unknown', phase, phase_label: phaseNames[phase], source_retired: typeof value.source_retired === 'boolean' ? value.source_retired : null, can_abort: value.can_abort === true, can_reclaim: value.can_reclaim === true && value.role === 'source' && value.source_retired === false, updated_at: providerTime(value.updated_at) };
}
export function codeArtsReceiveTicketView(value) {
  const ticket = codeArtsHandoffView(value);
  if (value.state !== 'waiting' || typeof value.token !== 'string' || !/^ht_[0-9a-f]{40}$/.test(value.token)) throw new Error('未收到可用的单次显示票据，请按状态查询后处理');
  return { ...ticket, token: value.token, expires_at: providerTime(value.expires_at) };
}
