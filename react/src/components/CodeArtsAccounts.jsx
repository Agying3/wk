import React, { useCallback, useEffect, useRef, useState } from 'react';
import { Alert, App, Button, Card, Empty, Input, Modal, Select, Space, Table, Tag, Typography } from 'antd';
import { ReloadOutlined, UnlockOutlined } from '@ant-design/icons';
import { CODEARTS_REDIRECT_URI, codeArtsAuthorizationResult, codeArtsCallbackRequest, codeArtsErrorText, codeArtsKeyRequest, codeArtsLoginRequest, codeArtsSession, codeArtsSnapshot } from '../lib/codearts';
import CodeArtsHandoffs from './CodeArtsHandoffs';

const { Text, Paragraph } = Typography;
const statusNames = { ready: '凭据就绪', disabled: '已停用', refreshing: '正在续期', refresh_uncertain: '续期结果待恢复', refresh_rejected: '续期被拒绝，需重新授权', reauthorize_required: '需要重新授权', credential_unavailable: '凭据不可用', credential_error: '凭据保存失败，需恢复', pending_credential: '凭据登记待确认', unknown: '待确认' };
const discoveryNames = { pending: '等待更新', running: '正在更新', refreshing: '正在更新', success: '更新成功', ready: '目录已就绪', partial: '部分来源更新成功，其余保留上次结果', failed: '更新失败', error: '更新失败', disabled: '自动更新已关闭', unknown: '尚无更新记录' };
const discoveryErrorNames = { partial_failure: '部分目录暂时不可用', discovery_failed: '目录读取未成功', timeout: '目录读取超时', canceled: '目录读取已中止', credential_unavailable: '凭据暂时不可用', dpop_binding: '凭据绑定需要检查' };
const formatTime = value => value ? new Date(value).toLocaleString() : '未知';
const jsonRequest = (method, body) => ({ method, headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) });

function ModelDiscoveryStatus({ value }) {
  const failed = ['failed', 'error'].includes(value.status);
  return <Space direction="vertical" size={0}>
    <Text type={failed || value.status === 'partial' ? 'warning' : 'secondary'}>{discoveryNames[value.status]}{failed ? value.last_success ? '，继续使用上次成功目录' : '，尚无成功目录' : ''}</Text>
    {discoveryErrorNames[value.error_code] && <Text type="secondary">{discoveryErrorNames[value.error_code]}</Text>}
    <Text type="secondary">最近成功：{formatTime(value.last_success)}</Text>
    {value.last_attempt > 0 && <Text type="secondary">最近尝试：{formatTime(value.last_attempt)}</Text>}
    {value.next_refresh > 0 && <Text type="secondary">下次更新：{formatTime(value.next_refresh)}</Text>}
  </Space>;
}

export default function CodeArtsAccounts({ api, refresh }) {
  const { message, modal } = App.useApp();
  const [snapshot, setSnapshot] = useState(null);
  const [groups, setGroups] = useState([]);
  const [groupsError, setGroupsError] = useState('');
  const [error, setError] = useState('');
  const [loading, setLoading] = useState(false);
  const [busy, setBusy] = useState(false);
  const [redirectURI, setRedirectURI] = useState(CODEARTS_REDIRECT_URI);
  const [metadataID, setMetadataID] = useState('');
  const [session, setSession] = useState(null);
  const [callbackURL, setCallbackURL] = useState('');
  const [keyName, setKeyName] = useState('');
  const [keyGroup, setKeyGroup] = useState('');
  const [createdKey, setCreatedKey] = useState(null);
  const acting = useRef(false);
  const mounted = useRef(true);
  const query = useRef({ revision: 0, controller: null });
  const load = useCallback(async () => {
    const revision = ++query.current.revision;
    query.current.controller?.abort();
    const controller = new AbortController();
    query.current.controller = controller;
    if (mounted.current) { setLoading(true); setError(''); }
    const responses = await Promise.allSettled([
      api('/admin/providers/codearts', { signal: controller.signal, cache: 'no-store' }),
      api('/admin/groups', { signal: controller.signal, cache: 'no-store' }),
    ]);
    if (!mounted.current || controller.signal.aborted || revision !== query.current.revision) return;
    try {
      if (responses[0].status === 'rejected') throw responses[0].reason;
      setSnapshot(codeArtsSnapshot(responses[0].value));
    } catch (failure) { setSnapshot(null); setError(codeArtsErrorText(failure)); }
    if (responses[1].status === 'fulfilled' && Array.isArray(responses[1].value.groups)) {
      setGroups(responses[1].value.groups.filter(group => group?.name && group.name !== 'default' && group.region !== 'global').map(group => ({ label: group.name, value: group.name })));
      setGroupsError('');
    } else { setGroups([]); setGroupsError('分组读取失败，请刷新后再修改归属。'); }
    setLoading(false);
  }, [api]);

  useEffect(() => {
    mounted.current = true;
    setSession(null); setCallbackURL(''); setCreatedKey(null);
    void load();
    return () => { mounted.current = false; query.current.revision++; query.current.controller?.abort(); };
  }, [load]);

  // Writes are never automatically retried. Refresh only reads the resulting
  // state, including after an ambiguous network error.
  const run = async work => {
    if (acting.current) return;
    acting.current = true; setBusy(true); setError('');
    try { await work(); }
    catch (failure) { if (mounted.current) setError(codeArtsErrorText(failure)); }
    finally { acting.current = false; if (mounted.current) setBusy(false); }
  };
  const refreshAfterWrite = async () => {
    await load();
    try { await refresh?.(); } catch { /* The CodeArts readback already has its own status. */ }
  };
  const startLogin = () => run(async () => {
    const request = codeArtsLoginRequest(redirectURI, metadataID);
    setSession(null); setCallbackURL('');
    const result = await api('/admin/account/url', jsonRequest('POST', request));
    const next = codeArtsSession(result, request.redirect_uri);
    if (mounted.current) setSession(next);
  });
  const completeLogin = () => run(async () => {
    const request = codeArtsCallbackRequest(session, callbackURL);
    const current = session;
    // The callback contains an authorization code/secret. Keep it in this
    // explicit in-flight body only, and remove it from the input immediately.
    setCallbackURL(''); setSession(null);
    let result;
    try { result = codeArtsAuthorizationResult(await api('/admin/account/poll', jsonRequest('POST', request))); }
    finally { await refreshAfterWrite(); }
    if (!mounted.current) return;
    if (result.state === 'continue') {
      setSession({ ...current, authorize_url: result.authorize_url });
      message.info('请打开下一步华为授权页，再提交新的回调链接。');
    } else if (result.state === 'pending') {
      setSession(current);
      message.info('授权尚未完成，请完成浏览器操作后提交最终回调。');
    } else { message.success('码道账号已登记；模型获取结果请查看列表。账号默认停用，请核对目录和独立分组后启用。'); }
  });
  const createKey = () => modal.confirm({
    title: '创建码道专用 API Key',
    content: `允许新密钥使用分组 ${keyGroup} 内的码道账号；不会授权访问 WorkBuddy。`,
    okText: '确认创建', cancelText: '取消',
    onOk: () => run(async () => {
      const request = codeArtsKeyRequest(keyName, keyGroup);
      const result = await api('/admin/keys', jsonRequest('POST', request));
      if (typeof result?.key !== 'string' || !result.key) throw new Error('invalid key receipt');
      if (mounted.current) { setCreatedKey({ key: result.key, group: request.group }); setKeyName(''); }
    }),
  });

  const ready = snapshot?.enabled && snapshot?.available;
  const columns = [
    { title: '账号', key: 'account', render: (_, account) => <Space direction="vertical" size={0}><Text>{account.label || account.account_id}</Text><Text type="secondary">{account.account_id}</Text></Space> },
    { title: '状态', key: 'status', render: (_, account) => <Space direction="vertical" size={0}><Tag color={account.enabled ? 'blue' : undefined}>{account.enabled ? '已启用' : '已停用'}</Tag><Text type="secondary">{statusNames[account.status]}</Text><Text type="secondary">在途 {account.in_flight === null ? '未知' : account.in_flight}</Text></Space> },
    { title: '模型与分组', key: 'models', render: (_, account) => <Space direction="vertical" size={4}>
      {account.discovered_models.length > 0 && <div><Tag color="blue">自动发现</Tag><Text>{account.discovered_models.map(model => `codearts/${model.id}`).join('、')}</Text></div>}
      {account.manual_models.length > 0 && <div><Tag>手填补充</Tag><Text>{account.manual_models.map(model => `codearts/${model}`).join('、')}</Text></div>}
      {!account.models.length && <Text type="secondary">暂无模型，等待目录发现</Text>}
      <ModelDiscoveryStatus value={account.model_discovery} />
      <Text type="secondary">分组：{account.groups.join('、') || '未分配'}</Text>
    </Space> },
    { title: '凭据', key: 'credential', render: (_, account) => <Space direction="vertical" size={0}><Text type="secondary">{account.credential_ref || '引用待确认'}</Text><Text type="secondary">到期：{formatTime(account.expires_at)}</Text></Space> },
    { title: '操作', key: 'actions', render: () => <Button size="small" onClick={() => { location.hash = '#/pool'; }}>在统一列表管理</Button> },
  ];

  return <><Card title="华为云码道" type="inner" style={{ marginTop: 16 }} extra={<Button icon={<ReloadOutlined />} onClick={() => { void load(); }} loading={loading} disabled={busy}>刷新状态</Button>}>
    <Space direction="vertical" size={14} style={{ width: '100%' }}>
      <Paragraph type="secondary" style={{ margin: 0 }}>登录后自动发现模型，服务端按配置定期更新（默认每小时）。「刷新状态」仅读取已保存结果；「刷新模型」会读取华为模型目录，停用账号也可使用。账号设置、启停及删除请进入统一账号列表。更新失败保留上次成功目录，不签到、领福利或发送推理探测。目录列出模型不代表已验证真实推理。</Paragraph>
      {error && <Alert type="error" showIcon message={error} />}
      {snapshot && <Alert type={ready ? 'info' : 'warning'} showIcon message={!snapshot.enabled ? '码道尚未启用，请先完成服务端配置。' : !snapshot.available ? '码道运行时或安全凭据后端尚未就绪。' : '码道运行时已就绪；实际模型能力以账号权限和联调结果为准。'} />}
      {snapshot && <details style={{ width: '100%' }}><summary>查看码道参数兼容与调度能力</summary><Space direction="vertical" style={{ width: '100%', marginTop: 10 }}><Text type="secondary">此表说明网关如何处理公开参数；转发不表示每个模型都支持。模型能力和倍率证据请在统一账号详情查看。</Text><Text>有界排队：{snapshot.scheduling.bounded_queue ? '已提供' : '待确认'}；会话亲和：{snapshot.scheduling.affinity ? '已提供' : '待确认'}；软预留：{snapshot.scheduling.soft_reservation ? '已提供' : '待确认'}；临时借号：{snapshot.scheduling.temporary_borrowing === 'unavailable' ? '不可用（上游私有上下文未验证）' : '待确认'}。</Text><Text type="secondary">缓存命中证据保持未知；不把模型目录声明或参数转发当作真实调用验证。</Text><Table size="small" rowKey="parameter" pagination={false} dataSource={snapshot.parameter_compatibility} columns={[{ title: '公开参数', dataIndex: 'parameter' }, { title: '网关处理', dataIndex: 'handling', render: value => ({ forwarded: '按现有协议转发', alias: '映射为上游字段', rejected: '拒绝并返回参数错误' }[value]) }, { title: '上游字段', dataIndex: 'wire_parameter', render: value => value || '—' }]} locale={{ emptyText: '当前版本未提供参数处理元数据。' }} /></Space></details>}
      <Space direction="vertical" style={{ width: '100%' }}>
        <Text strong>手工浏览器授权</Text>
        <Text type="secondary">默认使用本地回调。浏览器跳转到本地地址后，可将地址栏完整链接粘贴到下方；无需开放公网回调端口。</Text>
        <Select aria-label="码道元数据待授权账号" allowClear value={metadataID || undefined} onChange={value => setMetadataID(value || '')} options={(snapshot?.accounts || []).filter(account => account.status === 'pending_credential' && !!account.source_ref && !account.enabled).map(account => ({ value: account.account_id, label: `${account.label || account.account_id} · ${account.account_id}` }))} disabled={busy || !!session} placeholder="新建账号；或选择元数据导入后待授权的账号" style={{ width: '100%' }} />
        <Space wrap>
          <Input aria-label="码道本地回调地址" value={redirectURI} onChange={event => setRedirectURI(event.target.value)} disabled={busy || !!session} style={{ width: 380 }} autoComplete="off" />
          <Button icon={<UnlockOutlined />} onClick={startLogin} disabled={!ready || busy || !!session}>生成码道授权链接</Button>
          {session && <Button disabled={busy} onClick={() => { setSession(null); setCallbackURL(''); }}>取消本次授权</Button>}
        </Space>
        {session && <Space direction="vertical" style={{ width: '100%' }}>
          <Space wrap><a href={session.authorize_url} target="_blank" rel="noreferrer noopener">打开华为授权页</a><Text type="secondary">会话到期：{formatTime(session.expires_at)}</Text></Space>
          <Input.Password aria-label="码道授权回调链接" value={callbackURL} onChange={event => setCallbackURL(event.target.value)} placeholder="粘贴本次浏览器返回的完整本地回调链接" autoComplete="off" visibilityToggle={false} disabled={busy} />
          <Button type="primary" onClick={completeLogin} loading={busy} disabled={!callbackURL.trim()}>提交授权回调</Button>
        </Space>}
      </Space>
      <Table size="small" rowKey="account_id" columns={columns} dataSource={snapshot?.accounts || []} loading={loading} pagination={{ pageSize: 10, showSizeChanger: true }} scroll={{ x: 850 }} locale={{ emptyText: <Empty image={Empty.PRESENTED_IMAGE_SIMPLE} description={snapshot ? '暂无码道账号' : '未读取到账号状态'} /> }} />
      <Space direction="vertical" style={{ width: '100%' }}>
        <Text strong>码道专用 API Key</Text>
        <Text type="secondary">旧密钥继续仅允许 WorkBuddy。请先在「分组与密钥」页创建码道独立分组，再在此处生成明确授权码道的新密钥。</Text>
        <Space wrap>
          <Input aria-label="码道密钥名称" value={keyName} maxLength={128} placeholder="密钥备注（可选）" onChange={event => setKeyName(event.target.value)} disabled={busy} style={{ width: 220 }} />
          <Select aria-label="码道密钥独立分组" value={keyGroup || undefined} options={groups} onChange={setKeyGroup} placeholder="选择独立分组" disabled={busy || !!groupsError} style={{ width: 220 }} />
          <Button onClick={createKey} disabled={busy || !ready || !keyGroup || !!groupsError || !!createdKey}>创建码道专用 Key</Button>
        </Space>
        {groupsError && <Text type="warning">{groupsError}</Text>}
      </Space>
    </Space>
    <Modal title="保存码道 API Key" open={!!createdKey} footer={<Button type="primary" onClick={() => setCreatedKey(null)}>已保存并关闭</Button>} onCancel={() => setCreatedKey(null)} maskClosable={false}>
      {createdKey && <Space direction="vertical" size={12} style={{ width: '100%' }}>
        <Alert type="warning" showIcon message="完整密钥仅显示这一次，关闭后无法再次查看。" />
        <Text>授权分组：{createdKey.group}；供应商：华为云码道</Text>
        <Input.Password aria-label="新建码道 API Key" readOnly value={createdKey.key} autoComplete="off" />
        <Button onClick={async () => { try { await navigator.clipboard.writeText(createdKey.key); message.success('密钥已复制'); } catch { message.warning('自动复制不可用，请手动复制。'); } }}>复制密钥</Button>
      </Space>}
    </Modal>
  </Card><CodeArtsHandoffs api={api} accounts={(snapshot?.accounts || []).map(account => ({ ...account, provider: 'codearts', name: account.label || account.account_id }))} groups={groups.map(group => ({ name: group.value, region: 'cn' }))} /></>;
}
