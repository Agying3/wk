import React, { useCallback, useEffect, useRef, useState } from 'react';
import { Alert, App, Button, Card, Descriptions, InputNumber, Space, Switch, Table, Tag, Tooltip, Typography } from 'antd';
import { ReloadOutlined } from '@ant-design/icons';
import { codeArtsAccountPath, codeArtsErrorText } from '../lib/codearts';
import { codeArtsEntitlementRequest, codeArtsEntitlementSettings, codeArtsEntitlementView, entitlementErrorNames, entitlementStatusNames, rewardPermission, rewardStatusNames } from '../lib/codeartsEntitlements';

const { Text } = Typography;
const quantity = value => value === null || value === undefined ? '未知' : value.toLocaleString();
const time = value => value ? new Date(value).toLocaleString() : '未知';
const bucketNames = { total: '总览', basic: '基础', bonus: '奖励', on_demand: '按需' };

export default function CodeArtsEntitlements({ api, accountID, refreshKey = 0 }) {
  const { message, modal } = App.useApp();
  const [state, setState] = useState(null), [error, setError] = useState('');
  const [settings, setSettings] = useState(null), [busy, setBusy] = useState(false), [loading, setLoading] = useState(false);
  const alive = useRef(true), active = useRef(false), query = useRef({ revision: 0, controller: null });
  const load = useCallback(async () => {
    const revision = ++query.current.revision;
    query.current.controller?.abort(); const controller = new AbortController(); query.current.controller = controller;
    setLoading(true);
    try {
      const request = codeArtsEntitlementRequest(accountID, 'read');
      const response = await api(request.path, { ...request.options, signal: controller.signal });
      if (!alive.current || controller.signal.aborted || revision !== query.current.revision) return;
      const next = codeArtsEntitlementView(response, accountID); setState(next); setSettings(next.settings); setError('');
    } catch { if (alive.current && !controller.signal.aborted && revision === query.current.revision) setError('权益快照读取失败；当前已显示的结果可能过期。请先刷新状态。'); }
    finally { if (alive.current && revision === query.current.revision) setLoading(false); }
  }, [api, accountID]);
  useEffect(() => { alive.current = true; setState(null); setSettings(null); void load(); return () => { alive.current = false; query.current.revision++; query.current.controller?.abort(); }; }, [load, refreshKey]);
  const run = async operation => {
    if (active.current) return; active.current = true; setBusy(true);
    try { await operation(); }
    catch (failure) { if (alive.current) setError(codeArtsErrorText(failure)); }
    finally { active.current = false; if (alive.current) { setBusy(false); await load(); } }
  };
  const refresh = () => modal.confirm({ title: '采集码道权益快照', okText: '确认采集', cancelText: '取消', content: '将查询当前账号的华为套餐 / 分桶用量和活动目录，必要时续期凭据。不领取奖励、不发送推理。失败保留成功或旧结果。', onOk: () => run(async () => {
    const request = codeArtsEntitlementRequest(accountID, 'refresh'); const response = await api(request.path, request.options);
    const next = codeArtsEntitlementView(response, accountID); if (alive.current) { setState(next); message[response.ok === false ? 'warning' : 'info'](response.ok === false ? '部分权益采集失败，请核对来源、时间与错误状态。' : '权益采集已返回，请以快照为准。'); }
  }) });
  const reward = (kind, campaignID = 0) => {
    const permission = rewardPermission(state, kind, campaignID);
    if (!permission.allowed || error) { message.warning(permission.reason || '请先刷新状态。'); return; }
    modal.confirm({ title: kind === 'confirm' ? '确认码道活动奖励' : kind === 'benefit' ? '领取码道模型福利' : '领取码道活动奖励', okText: kind === 'confirm' ? '确认提交确认请求' : '确认领取', cancelText: '取消', content: <Space direction="vertical"><Text>将向华为发送一次{kind === 'confirm' ? '确认' : '领取'}请求。{campaignID ? `活动 ID：${campaignID}。` : ''}</Text><Text>结果未知或待核验时禁止重复发送。领取成功不代表余额已刷新，需另行采集权益快照核对。</Text></Space>, onOk: () => run(async () => {
      const request = codeArtsEntitlementRequest(accountID, kind, campaignID); const response = await api(request.path, request.options);
      if (alive.current) message[response.ok === false ? 'warning' : 'info']('操作已返回；请核对任务结果。不会自动重复领取或确认。');
    }) });
  };
  const save = () => {
    let body; try { body = codeArtsEntitlementSettings(settings); } catch { message.warning('采集间隔须为 60 到 86400 秒的整数。'); return; }
    modal.confirm({ title: '保存码道权益采集设置', okText: '确认保存', cancelText: '取消', content: <Space direction="vertical"><Text>{body.enabled ? `启用服务端定期权益查询，间隔 ${body.interval_seconds} 秒。` : '关闭服务端定期权益查询。'}</Text><Text>{body.auto_claim ? '开启自动领取后，服务端仅处理明确可领取的 USER_LOGIN 每日登录活动，会向华为发送领取及必要确认请求。' : '自动领取保持关闭，读取权益与领取奖励独立。'}</Text></Space>, onOk: () => run(() => api(codeArtsAccountPath(accountID) + '/entitlements/settings', { method: 'PUT', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) })) });
  };
  const snapshot = state?.snapshot;
  const disabled = busy || loading || !!error || !state;
  return <Card size="small" title="码道权益与活动" style={{ marginTop: 20 }} extra={<Space><Button size="small" icon={<ReloadOutlined />} loading={loading} disabled={busy} onClick={load}>刷新状态</Button><Button size="small" disabled={busy || loading} onClick={refresh}>采集权益</Button></Space>}>
    <Space direction="vertical" size={14} style={{ width: '100%' }}>
      <Text type="secondary">打开详情和「刷新状态」只读本地缓存。权益采集、活动领取、领取确认互相独立；未知数值显示“未知”，与真实 0 区分。</Text>
      {error && <Alert type="warning" showIcon message={error} />}
      {state && <><Alert type={state.status === 'stale' ? 'warning' : 'info'} showIcon message={entitlementStatusNames[state.status]} description={entitlementErrorNames[state.error_code]} /><Descriptions column={1} size="small" items={[
        { key: 'success', label: '最近完整采集成功', children: time(state.last_success) }, { key: 'attempt', label: '最近采集尝试', children: time(state.last_attempt) }, { key: 'next', label: '下次定期采集', children: time(state.next_refresh) },
        { key: 'source', label: '套餐 / 用量来源', children: snapshot?.source || '未知' }, { key: 'fetched', label: '套餐 / 用量采集时间', children: time(snapshot?.fetched_at) }, { key: 'package', label: '套餐', children: snapshot?.package?.name || snapshot?.package?.spec_code || '未知' },
        { key: 'end', label: '套餐结束日期', children: snapshot?.end_date || '未知' }, { key: 'reset', label: '上游重置时间 / 时区', children: snapshot?.reset_at ? time(snapshot.reset_at) + ' / ' + (snapshot.reset_timezone || '未知') : '未知（套餐结束日期不代表重置时间）' },
      ]} />
      <Text type="secondary">总览和基础 / 奖励 / 按需分桶可能重叠，不能相加；积分与 token 也不能混算。</Text>
      <Table rowKey={(bucket, index) => bucket.kind + ':' + bucket.source + ':' + index} size="small" pagination={false} scroll={{ x: 560 }} dataSource={snapshot?.credit_buckets || []} columns={[
        { title: '分桶 / 单位', render: (_, bucket) => <Space direction="vertical" size={0}><Text>{bucketNames[bucket.kind] || bucket.kind || '未知'} · {bucket.unit || '未知单位'}</Text><Text type="secondary">{bucket.source || '未知来源'}</Text></Space> },
        ...[['total', '总量'], ['used', '已用'], ['remaining', '剩余'], ['expiring', '待到期']].map(([key, title]) => ({ title, dataIndex: key, render: quantity })),
      ]} locale={{ emptyText: '尚无积分快照' }} />
      {snapshot?.token_usage && <Descriptions column={1} size="small" title="Token 用量（独立单位）" items={[{ key: 'usage', label: snapshot.token_usage.unit || '未知单位', children: `已用 ${quantity(snapshot.token_usage.used)} / 总量 ${quantity(snapshot.token_usage.total)}；剩余 ${quantity(snapshot.token_usage.remaining)}` }, { key: 'source', label: '来源', children: snapshot.token_usage.source || '未知' }]} />}
      <Space wrap><Text strong>活动目录</Text><Text type="secondary">采集：{time(state.activities_fetched_at)} · {state.activities_source || '未知来源'}</Text></Space>
      <Table rowKey="campaign_id" size="small" pagination={false} dataSource={state.activities} columns={[
        { title: '活动', render: (_, activity) => <Space direction="vertical" size={0}><Text>{activity.title || '活动 ' + activity.campaign_id}</Text><Text type="secondary">{activity.type || '未知类型'} · {activity.status || '未知状态'}</Text></Space> },
        { title: '权益', render: (_, activity) => quantity(activity.benefit_amount) + ' ' + (activity.benefit_unit || '未知单位') },
        { title: '领取状态', render: (_, activity) => { const task = state.tasks['claim/' + activity.campaign_id]; return <Space direction="vertical" size={0}><Tag>{activity.claimable === true ? '目录显示可领取' : activity.claimable === false ? '当前不可领取' : '资格未知'}</Tag>{task && <Text type={['unknown', 'verification_required'].includes(task.status) ? 'warning' : 'secondary'}>{rewardStatusNames[task.status]}</Text>}{task?.next_claim_not_before && <Tooltip title="这是网关领取频率限制，不是上游额度重置时间"><Text type="secondary">网关下次允许：{time(task.next_claim_not_before)}</Text></Tooltip>}</Space>; } },
        { title: '操作', render: (_, activity) => <Space><Button size="small" disabled={disabled || !rewardPermission(state, 'claim', activity.campaign_id).allowed} onClick={() => reward('claim', activity.campaign_id)}>领取</Button><Button size="small" disabled={disabled || !rewardPermission(state, 'confirm', activity.campaign_id).allowed} onClick={() => reward('confirm', activity.campaign_id)}>单独确认</Button></Space> },
      ]} locale={{ emptyText: '尚无活动目录' }} />
      <Button disabled={disabled || !rewardPermission(state, 'benefit').allowed} onClick={() => reward('benefit')}>单独领取模型福利</Button>
      {state.last_task && <Alert type={['unknown', 'verification_required'].includes(state.last_task.status) ? 'warning' : 'info'} showIcon message={'最近权益操作：' + rewardStatusNames[state.last_task.status]} description={<Space direction="vertical" size={0}><Text>{time(state.last_task.updated_at)}</Text>{entitlementErrorNames[state.last_task.error_code] && <Text>{entitlementErrorNames[state.last_task.error_code]}</Text>}<Text>余额与目录需另行采集核对，不根据此回执直接增加本地额度。</Text></Space>} />}
      {settings && <Space direction="vertical" size={10}><Text strong>服务端定期采集</Text><Space wrap><Switch aria-label="启用码道定期权益采集" checked={settings.enabled} onChange={enabled => setSettings(current => ({ ...current, enabled }))} disabled={disabled} /><Text>定期查询权益</Text><InputNumber aria-label="码道权益采集间隔秒" min={60} max={86400} precision={0} value={settings.interval_seconds} onChange={interval_seconds => setSettings(current => ({ ...current, interval_seconds }))} disabled={disabled} /><Text>秒</Text></Space><Space wrap><Switch aria-label="自动领取码道每日登录活动" checked={settings.auto_claim} onChange={auto_claim => setSettings(current => ({ ...current, auto_claim }))} disabled={disabled} /><Text>自动领取明确可领的每日登录活动（USER_LOGIN）</Text></Space><Text type="secondary">默认关闭。自动领取会写入上游；未知结果不会自动重放。手工领取和确认仍需分别操作。</Text><Button disabled={disabled} onClick={save}>确认采集设置</Button></Space>}
      </>}
    </Space>
  </Card>;
}
