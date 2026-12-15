import React, { useRef, useState } from 'react';
import { Alert, App, Button, Card, Input, Modal, Select, Space, Table, Typography } from 'antd';
import { codeArtsDestinationURL, codeArtsHandoffAbortRequest, codeArtsHandoffReclaimRequest, codeArtsHandoffRequest, codeArtsHandoffRotateRequest, codeArtsHandoffStatusRequest, codeArtsHandoffView, codeArtsReceiveTicketRequest, codeArtsReceiveTicketView, handoffPhaseNames } from '../lib/codeartsHandoff';
import { codeArtsErrorText } from '../lib/codearts';

const { Text } = Typography;
const time = value => value ? new Date(value).toLocaleString() : '未知';

export default function CodeArtsHandoffs({ api, accounts, groups }) {
  const { message, modal } = App.useApp();
  const [createOpen, setCreateOpen] = useState(false), [sourceOpen, setSourceOpen] = useState(false);
  const [ticketGroups, setTicketGroups] = useState([]), [ticketExpiry, setTicketExpiry] = useState(600), [recoveryToken, setRecoveryToken] = useState('');
  const [ticket, setTicket] = useState(null), [sourceID, setSourceID] = useState(''), [destinationURL, setDestinationURL] = useState(''), [handoffID, setHandoffID] = useState(''), [tokenInput, setTokenInput] = useState('');
  const [transfer, setTransfer] = useState(null), [transferView, setTransferView] = useState(null), [ticketView, setTicketView] = useState(null), [statusChecked, setStatusChecked] = useState(false), [busy, setBusy] = useState(false), [error, setError] = useState('');
  const active = useRef(false);
  const codeArtsAccounts = accounts.filter(account => account.provider === 'codearts');
  const eligibleGroups = groups.filter(group => group?.name && group.name !== 'default' && group.region !== 'global').map(group => ({ value: group.name, label: group.name }));
  const run = async operation => {
    if (active.current) return;
    active.current = true; setBusy(true); setError('');
    try { await operation(); } catch (failure) { setError(codeArtsErrorText(failure)); }
    finally { active.current = false; setBusy(false); }
  };
  const createTicket = () => {
    let request; try { request = codeArtsReceiveTicketRequest(ticketGroups, ticketExpiry); } catch (failure) { message.warning(failure.message); return; }
    modal.confirm({ title: '创建码道账号接收票据', okText: '创建一次性票据', cancelText: '取消', content: '将在此实例创建短期接收票据，并仅在响应中显示一次 token。目标码道账号会以停用状态登记，并加入所选独立分组。', onOk: () => run(async () => {
      const response = await api(request.path, request.options);
      const next = codeArtsReceiveTicketView(response);
      setTicket(next); setTicketView({ handoff_id: next.handoff_id, phase: next.phase, phase_label: next.phase_label, expires_at: next.expires_at }); setCreateOpen(false);
    }) });
  };
  const startTransfer = () => {
    let request; try { request = codeArtsHandoffRequest(sourceID, destinationURL, handoffID, tokenInput); } catch (failure) { message.warning(failure.message); return; }
    modal.confirm({ title: '停用并迁移码道账号', okText: '确认开始迁移', cancelText: '取消', okButtonProps: { danger: true }, content: <Space direction="vertical"><Text>来源账号：{sourceID}。来源会先停用并等待在途请求，再向目标实例安全传输凭据。</Text><Text>进入 sending 后不能直接取消；仅在服务端明确允许时可单独撤销目标并取回来源。未知结果时请查询状态并用同一票据恢复，禁止新建交接或重复授权。</Text><Text>迁移完成后来源凭据会退役；目标账号默认停用，目标分组来自接收票据。</Text></Space>, onOk: () => run(async () => {
      const pending = codeArtsHandoffView({ handoff_id: request.handoff_id, account_id: request.account_id, phase: 'unknown' });
      setTransfer({ request, view: pending }); setTransferView(pending); setStatusChecked(false); setSourceOpen(false); setTokenInput('');
      const response = await api(request.path, request.options);
      const view = codeArtsHandoffView(response, request.handoff_id);
      if (view.account_id && view.account_id !== request.account_id) throw new Error('handoff identity mismatch');
      setTransfer({ request: view.phase === 'complete' ? null : request, view }); setTransferView(view);
    }) });
  };
  const refreshStatus = role => run(async () => {
    const id = role === 'source' ? transfer?.view.handoff_id : ticketView?.handoff_id;
    const request = codeArtsHandoffStatusRequest(id);
    const response = await api(request.path, { ...request.options, method: 'GET' });
    const view = codeArtsHandoffView(response, id);
    if (role === 'source' && transfer && view.account_id && view.account_id !== transfer.view.account_id) throw new Error('handoff identity mismatch');
    if (role === 'source') { setTransfer(current => ({ ...current, view })); setTransferView(view); setStatusChecked(true); if (['complete', 'aborted'].includes(view.phase)) setTransfer(current => current ? { ...current, request: null, view } : current); }
    else setTicketView({ ...view, expires_at: ticketView?.expires_at });
    setError('');
  });
  const resumeTransfer = () => {
    if (!transfer?.request || transfer.recovery === 'reclaim' || ['complete', 'aborted'].includes(transfer.view.phase)) return;
    modal.confirm({ title: '用同一票据恢复迁移', okText: '确认再次提交', cancelText: '取消', content: '仅向来源端点重复提交相同 handoff_id、目标地址和内存中的一次性 token。服务端将恢复现有事务，不会刷新或重新启用来源账号。', onOk: () => run(async () => {
      const { request } = transfer;
      setStatusChecked(false);
      const response = await api(request.path, request.options);
      const view = codeArtsHandoffView(response, request.handoff_id); setTransfer(current => ({ ...current, view })); setTransferView(view);
      if (view.phase === 'complete') setTransfer(current => current ? { ...current, request: null, view } : current);
    }) });
  };
  const abortTransfer = () => {
    if (!transferView?.can_abort || !transfer?.request) return;
    modal.confirm({ title: '恢复来源并放弃交接', okText: '确认取消并恢复来源', cancelText: '继续等待', content: '仅在服务端确认尚未发送凭据时执行。来源会恢复迁移前状态，目标票据仍可用；sending 阶段之后服务端拒绝取消。', onOk: () => run(async () => {
      const request = codeArtsHandoffAbortRequest(transfer.view.handoff_id), response = await api(request.path, request.options), view = codeArtsHandoffView(response, transfer.view.handoff_id);
      if (view.phase !== 'aborted') throw new Error('handoff abort not confirmed');
      setTransfer({ request: null, view }); setTransferView(view); setStatusChecked(true);
    }) });
  };
  const reclaimTransfer = () => {
    if (!transferView?.can_reclaim || !transfer?.request) return;
    const original = transfer.request;
    let request; try { request = codeArtsHandoffReclaimRequest(transfer.view.handoff_id, original); } catch (failure) { message.warning(failure.message); return; }
    modal.confirm({ title: '撤销目标并取回来源', okText: '确认撤销目标并取回', cancelText: '继续暂停', okButtonProps: { danger: true }, content: <Space direction="vertical"><Text>将使用当前交接的同一目标地址、交接 ID 和内存中的有效票据，请求目标撤销交接并清理账号凭据。</Text><Text>只有目标撤销和清理成功，来源才会解除交接锁定，且仍保持停用。随后请手工刷新状态，再决定单独启用或重新登录。</Text><Text>结果未知时来源继续暂停，页面保留同一 ID 和票据供查询后重试取回，不自动重放。已退役的来源不能取回。</Text></Space>, onOk: () => run(async () => {
      const pending = { ...transfer.view, phase: 'unknown', phase_label: '取回结果尚未确认，请查询状态后恢复', can_abort: false, can_reclaim: false };
      setTransfer(current => ({ ...current, recovery: 'reclaim', view: pending })); setTransferView(pending); setStatusChecked(false);
      const response = await api(request.path, request.options), view = codeArtsHandoffView(response, original.handoff_id);
      if (view.role !== 'source' || view.account_id && view.account_id !== original.account_id || view.phase === 'aborted' && view.source_retired !== false) throw new Error('handoff identity mismatch');
      setTransfer(current => ({ ...current, request: ['aborted', 'complete'].includes(view.phase) ? null : original, recovery: 'reclaim', view })); setTransferView(view);
      if (view.phase === 'aborted') message.success('来源已取回且保持停用。请稍后刷新状态，再单独启用或重新登录。');
      else message.warning(view.source_retired ? '来源凭据已退役，不能取回。请核对当前交接状态。' : '尚未确认取回完成；来源继续按服务端状态暂停，请查询后使用同一票据恢复。');
    }) });
  };
  const clearTicket = () => { setTicket(null); };
  const rotateTicket = () => {
    if (!ticketView?.handoff_id) return;
    modal.confirm({ title: '轮换接收票据并显示新 token', okText: '确认轮换', cancelText: '取消', content: '为同一 handoff_id 生成新的 token 和有效期，旧 token 随即失效。只在目标实例恢复此票据时操作。', onOk: () => run(async () => {
      const request = codeArtsHandoffRotateRequest(ticketView.handoff_id, ticketExpiry), response = await api(request.path, request.options), next = codeArtsReceiveTicketView(response);
      if (next.handoff_id !== ticketView.handoff_id) throw new Error('handoff identity mismatch');
      setTicket(next); setTicketView({ handoff_id: next.handoff_id, phase: next.phase, phase_label: next.phase_label, expires_at: next.expires_at });
    }) });
  };
  const updateRecoveryToken = () => {
    if (!transfer?.request || !/^ht_[0-9a-f]{40}$/.test(recoveryToken.trim())) { message.warning('请粘贴目标实例轮换后提供的一次性 token。'); return; }
    const request = transfer.request, body = JSON.parse(request.options.body);
    body.token = recoveryToken.trim();
    setTransfer({ ...transfer, request: { ...request, token: body.token, options: { ...request.options, body: JSON.stringify(body) } } });
    setRecoveryToken(''); setStatusChecked(false); message.info('仅更新了本页 token，尚未重新发送。');
  };
  return <>
    <Card title="码道账号跨实例迁移" type="inner" style={{ marginTop: 16 }} extra={<Space wrap><Button disabled={!!ticket || busy} onClick={() => { setError(''); setCreateOpen(true); }}>创建接收票据</Button><Button type="primary" disabled={busy || !codeArtsAccounts.length || !!transfer?.request} onClick={() => { setError(''); setSourceOpen(true); }}>发起来源迁移</Button></Space>}>
      <Space direction="vertical" style={{ width: '100%' }}>
        <Text type="secondary">使用目标实例的一次性票据，从来源实例执行受控 move。发送前可按状态取消；发送后仅在服务端允许时提供受控取回。目标账号迁移后保持停用。所有口令和 token 仅保存在当前页面内存。</Text>
        {error && <Alert type="warning" showIcon message={error} />}
        {ticketView && <Alert type="info" showIcon message={'目标接收票据：' + handoffPhaseNames[ticketView.phase]} description={<Space wrap><Text copyable>{ticketView.handoff_id}</Text><Text>到期：{time(ticketView.expires_at)}</Text><Button size="small" onClick={() => refreshStatus('target')} loading={busy}>查询票据状态</Button><Button size="small" disabled={busy} onClick={rotateTicket}>轮换此票据并显示新 token</Button>{ticket && <Button size="small" danger onClick={clearTicket}>关闭并清除一次性 token</Button>}</Space>} />}
        {transferView && <Alert type={transferView.phase === 'unknown' ? 'warning' : 'info'} showIcon message={'来源迁移：' + transferView.phase_label} description={<Space wrap><Text>票据：{transferView.handoff_id}</Text><Text>来源账号：{transferView.account_id || '待确认'}</Text><Text>目标账号：{transferView.target_account_id || '待登记'}</Text><Text>更新时间：{time(transferView.updated_at)}</Text>{transfer?.recovery === 'reclaim' && <Text type={transferView.phase === 'aborted' ? 'secondary' : 'warning'}>{transferView.phase === 'aborted' ? '来源已取回且保持停用，请手工刷新状态后单独启用或重新登录。' : transferView.source_retired === true ? '来源凭据已退役，不能取回；请核对目标交接状态。' : '取回尚未确认；请先查询状态，再用同一票据重试取回。'}</Text>}<Button size="small" onClick={() => refreshStatus('source')} loading={busy}>查询迁移状态</Button>{transfer?.request && transfer.recovery !== 'reclaim' && !['complete', 'aborted'].includes(transferView.phase) && <Button size="small" disabled={busy || !statusChecked} onClick={resumeTransfer}>用同一票据恢复</Button>}{transfer?.request && transferView.can_abort && <Button size="small" danger disabled={busy} onClick={abortTransfer}>恢复来源并放弃交接</Button>}{transfer?.request && transferView.can_reclaim && <Button size="small" danger disabled={busy} onClick={reclaimTransfer}>撤销目标并取回来源</Button>}</Space>} />}
        {transfer?.request && <Space.Compact style={{ width: '100%' }}><Input.Password aria-label="恢复迁移的新 token" autoComplete="off" visibilityToggle={false} value={recoveryToken} onChange={event => setRecoveryToken(event.target.value)} placeholder="目标票据过期时，粘贴轮换后的新 token" disabled={busy} /><Button disabled={busy || !recoveryToken.trim()} onClick={updateRecoveryToken}>仅更新本页 token</Button></Space.Compact>}
        <Table size="small" pagination={false} rowKey="account_id" dataSource={codeArtsAccounts} columns={[
          { title: '可用来源账号', render: (_, account) => <Space direction="vertical" size={0}><Text>{account.name}</Text><Text type="secondary">{account.account_id} · {account.enabled ? '已启用' : '已停用'}</Text></Space> },
          { title: '接收实例分组约束', render: () => <Text type="secondary">目标选定组；default 和海外专用组不可选。</Text> },
        ]} />
      </Space>
    </Card>
    <Modal title="创建目标接收票据" open={createOpen} onCancel={() => !busy && setCreateOpen(false)} onOk={createTicket} confirmLoading={busy} okText="创建票据" cancelText="取消">
      <Space direction="vertical" style={{ width: '100%' }}><Text>在目标实例选择账号迁移后的独立分组。账号到达目标后将停用。</Text><Select aria-label="迁移目标独立分组" mode="multiple" value={ticketGroups} onChange={setTicketGroups} options={eligibleGroups} placeholder="选择至少一个码道独立分组" style={{ width: '100%' }} disabled={busy} /><Input aria-label="接收票据有效期秒" type="number" min={60} max={3600} value={ticketExpiry} onChange={event => setTicketExpiry(Number(event.target.value))} disabled={busy} addonAfter="秒" /></Space>
    </Modal>
    <Modal title="一次性接收票据" open={!!ticket} onCancel={clearTicket} footer={<Button onClick={clearTicket}>关闭并清除</Button>} maskClosable={false}>
      {ticket && <Space direction="vertical" style={{ width: '100%' }}><Alert type="warning" showIcon message="token 仅显示一次；请安全转交给来源实例。关闭后页面内会清除，目标端不会再次返回。" /><Text>票据 ID</Text><Input readOnly value={ticket.handoff_id} /><Text>目标地址请在来源控制台输入本实例 HTTPS 根地址</Text><Text>一次性 token</Text><Input.Password readOnly value={ticket.token} autoComplete="off" />{ticket.expires_at && <Text>有效至：{time(ticket.expires_at)}</Text>}<Button onClick={async () => { try { await navigator.clipboard.writeText(ticket.token); message.success('一次性 token 已复制'); } catch { message.warning('自动复制不可用，请手动复制。'); } }}>复制 token</Button><Button onClick={async () => { try { await navigator.clipboard.writeText(ticket.handoff_id); message.success('票据 ID 已复制'); } catch { message.warning('自动复制不可用，请手动复制。'); } }}>复制票据 ID</Button></Space>}
    </Modal>
    <Modal title="在来源实例发起账号迁移" open={sourceOpen} onCancel={() => { if (!busy) { setSourceOpen(false); setTokenInput(''); } }} onOk={startTransfer} confirmLoading={busy} okText="继续并停用来源账号" cancelText="取消" okButtonProps={{ danger: true }}>
      <Space direction="vertical" style={{ width: '100%' }}><Alert type="warning" showIcon message="迁移完成会退役来源凭据。Sending 后不能直接取消；受控取回仅在服务端明确允许时可用。未知结果须查询并用同一票据恢复，不能新建交接。" /><Select aria-label="迁移来源码道账号" value={sourceID || undefined} onChange={setSourceID} options={codeArtsAccounts.map(account => ({ value: account.account_id, label: `${account.name} · ${account.account_id}${account.enabled ? '' : '（已停用）'}` }))} placeholder="选择来源码道账号" style={{ width: '100%' }} disabled={busy} /><Input aria-label="目标 WorkBuddy2API HTTPS 根地址" value={destinationURL} onChange={event => setDestinationURL(event.target.value)} placeholder="https://目标实例/" autoComplete="off" disabled={busy} /><Input aria-label="目标一次性票据 ID" value={handoffID} onChange={event => setHandoffID(event.target.value)} placeholder="粘贴目标实例提供的 handoff_id" autoComplete="off" disabled={busy} /><Input.Password aria-label="目标一次性 token" value={tokenInput} onChange={event => setTokenInput(event.target.value)} placeholder="粘贴一次性 token" autoComplete="off" visibilityToggle={false} disabled={busy} /><Button disabled={busy || !destinationURL} onClick={() => { try { setDestinationURL(codeArtsDestinationURL(destinationURL)); } catch (failure) { message.warning(failure.message); } }}>验证并整理目标地址</Button></Space>
    </Modal>
  </>;
}
