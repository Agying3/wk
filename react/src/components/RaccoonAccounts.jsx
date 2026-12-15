import React, { useState } from 'react';
import { Alert, App, Button, Input, InputNumber, Modal, Select, Space, Table, Typography } from 'antd';
import { UploadOutlined } from '@ant-design/icons';
import { validTransferPassword } from '../lib/accountTransfer';
import { raccoonImportBody, raccoonFileBody, raccoonImportRequest, raccoonImportStep, raccoonPolicyDraft, raccoonReceipt, readRaccoonFiles } from '../lib/raccoonImport';
import { downloadFile } from '../lib/accountManagement';
import { providerAccountPath, providerAccountRef, raccoonClaimCurrent } from '../lib/providerAccounts';

const request = (method, value) => ({ method, headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(value) });
const root = '/admin/providers/raccoon/accounts/';
const labels = { ready: '可导入', new: '可导入', skipped: '跳过', success: '成功', failed: '失败' };
const errors = {
  raccoon_export_changed: '导出期间账号授权或状态发生变化，已取消本次导出。请刷新账号列表后重试。',
  raccoon_export_unavailable: '账号授权或分组不完整，请检查有效期、授权状态和分组后重新导出。',
  transfer_busy: '已有迁移任务正在进行，请稍后重试。',
  resume_groups: '仅补办原分组，保留已存授权和设置', pending_groups_changed: '目标分组已变化，请在账号列表手动调整',
  account_exists: '重复账号，未覆盖', expired_raccoon_credential: '凭据已过期',
  invalid_raccoon_credential: '凭据格式或签发方不匹配', identity_mismatch: 'UID 与凭据或原账号不一致',
  authorization_required: '新授权未通过验证，原授权保留', previous_credential_cleanup_failed: '新授权已生效，旧凭据清理失败',
  invalid_raccoon_import_item: '账号字段或类型不支持', expiry_mismatch: '到期时间与凭据不一致',
  device_mismatch: '设备标识不一致', invalid_label: '备注超过 200 字节', invalid_raccoon_policy: '权重、保留积分或禁用模型无效',
  group_fallback: '文件分组未匹配，使用 default', slot_unmatched: '未匹配可用代理槽位，按本地规则分配',
  refresh_ignored: '已忽略 refresh_token', invalid_raccoon_import: '请检查文件版本、数量、重复字段和格式',
  raccoon_preview_changed: '账号、分组或代理槽位与预览不一致，请重新预览。此次未导入任何账号。',
  raccoon_policy_changed: '账号或调度设置已变化，请刷新后重新编辑。',
  invalid_account_groups: '目标分组不存在或地区不兼容',
  account_busy: '账号使用中', imported_disabled_group_assignment_failed: '已保存为停用账号，可再次导入补办分组或手动设置',
};

function RaccoonTransfer({ api, selected, disabled }) {
  const { message } = App.useApp();
  const [draft, setDraft] = useState(null);
  const [busy, setBusy] = useState(false);
  const ready = selected.length > 0 && selected.length <= 100 && selected.every(a => a.provider === 'raccoon');
  const run = async () => {
    if (busy || disabled || !draft || !validTransferPassword(draft.password) || draft.password !== draft.repeat) return;
    setBusy(true);
    try {
      const bundle = await api(root + 'transfer/export', request('POST', { password: draft.password, account_ids: draft.ids }));
      if (bundle.format !== 'workbuddy2api-raccoon' || bundle.version !== 1 || !bundle.ciphertext) throw new Error();
      const { format, version, salt, nonce, ciphertext } = bundle;
      downloadFile(JSON.stringify({ format, version, salt, nonce, ciphertext }), 'raccoon-encrypted.json');
      setDraft(null);
    } catch (e) {
      setDraft({ ...draft, password: '', repeat: '' });
      message.error(errors[e.message] || '导出失败，请检查账号授权和分组是否完整。');
    } finally { setBusy(false); }
  };
  return <>
    <Button disabled={disabled || !ready} onClick={() => setDraft({ ids: selected.map(a => a.account_id), password: '', repeat: '' })}>加密导出小浣熊授权</Button>
    <Modal title={'加密迁移 ' + (draft?.ids.length || 0) + ' 个小浣熊账号'} open={!!draft}
      width={720} confirmLoading={busy} onCancel={() => setDraft(null)} onOk={run} closable={!busy} maskClosable={!busy} keyboard={!busy}
      cancelButtonProps={{ disabled: busy }} okText="加密下载"
      okButtonProps={{ disabled: busy || disabled || !validTransferPassword(draft?.password) || draft?.password !== draft?.repeat }}>
      {draft && <Space direction="vertical" style={{ width: '100%' }}>
        <Alert type="warning" showIcon message="文件包含加密授权、备注、分组、调度设置和槽位编号。请使用独立强密码，与文件分开保管。" />
        <Input.Password autoComplete="new-password" disabled={busy} value={draft.password} placeholder="迁移密码（12 至 1024 字节）" onChange={e => setDraft({ ...draft, password: e.target.value })} />
        <Input.Password autoComplete="new-password" disabled={busy} value={draft.repeat} placeholder="再次输入迁移密码" onChange={e => setDraft({ ...draft, repeat: e.target.value })} />
      </Space>}
    </Modal>
  </>;
}

export function RaccoonMetadata({ api, selected, disabled }) {
  const { message } = App.useApp();
  const [busy, setBusy] = useState(false);
  const exportRows = async () => {
    setBusy(true);
    try {
      const reply = await api('/admin/accounts/export/v2', request('POST', { accounts: selected.map(providerAccountRef) }));
      if (reply.mode !== 'metadata' || !reply.accounts?.every(a => a.provider === 'raccoon')) throw new Error();
      const accounts = reply.accounts.map(({ provider, label, source_account_id, groups, region, export_uid, scheduling }) => ({
        provider, label, source_account_id, groups, region, export_uid, manual_models: [],
        scheduling: scheduling && { weight: scheduling.weight, reserve_credits: scheduling.reserve_credits, disabled_models: scheduling.disabled_models },
      }));
      downloadFile(JSON.stringify({ format: reply.format, version: 2, mode: 'metadata', accounts }, null, 2), 'raccoon-metadata.json');
    } catch { message.error('小浣熊元数据导出失败，请刷新后重试。'); }
    finally { setBusy(false); }
  };
  return <>
    <RaccoonTransfer api={api} selected={selected} disabled={disabled || busy} />
    <Button onClick={exportRows} disabled={disabled || busy || !selected.length || selected.some(a => a.provider !== 'raccoon')}>导出小浣熊元数据</Button>
  </>;
}

function RaccoonScheduling({ account, api, onComplete, disabled }) {
  const { message } = App.useApp();
  const [draft, setDraft] = useState(null);
  const [saving, setSaving] = useState(false);
  const set = (name, value) => setDraft(current => ({ ...current, [name]: value }));
  const save = async () => {
    if (!draft || saving) return;
    setSaving(true);
    try {
      const reply = await api(root + encodeURIComponent(account.account_id) + '/scheduling', request('PUT', draft));
      if (!reply?.ok) throw new Error();
      setDraft(null);
      message.success('调度设置已保存，将用于后续请求。');
      try { await onComplete(); } catch { message.warning('列表刷新失败，请手动刷新。'); }
    } catch (e) {
      message.error(Object.hasOwn(errors, e.message) ? errors[e.message] : '保存调度设置失败，请刷新后重试。');
      if (e.message === 'raccoon_policy_changed') {
        setDraft(null);
        try { await onComplete(); } catch { message.warning('请手动刷新账号列表。'); }
      }
    } finally { setSaving(false); }
  };
  return <>
    <Button disabled={disabled || saving || !account.policy_revision} onClick={() => setDraft(raccoonPolicyDraft(account))}>编辑调度设置</Button>
    <Modal title="小浣熊调度设置" open={!!draft} onCancel={() => setDraft(null)} onOk={save} okText="保存设置" cancelText="取消"
      confirmLoading={saving} closable={!saving} maskClosable={!saving} keyboard={!saving} cancelButtonProps={{ disabled: saving }}
      okButtonProps={{ disabled: disabled || saving || !(draft?.weight > 0 && draft.weight <= 1000000) || (draft?.reserve_credits ?? 0) < 0 }}>
      {draft && <Space direction="vertical" size="middle" style={{ width: '100%' }}>
        <Space wrap>
          <label>调度权重 <InputNumber aria-label="调度权重" disabled={saving} min={0} max={1000000} value={draft.weight} onChange={v => set('weight', v)} /></label>
          <label>保留积分 <InputNumber aria-label="保留积分" disabled={saving} min={0} placeholder="不保留" value={draft.reserve_credits} onChange={v => set('reserve_credits', v)} /></label>
        </Space>
        <Typography.Text type="secondary">权重必须大于 0，默认 1。保留积分留空表示不限制。设置为正数后，最近采集的余额未知或不高于该值时，只允许明确免费的模型。</Typography.Text>
        <div>禁用模型
          <Select aria-label="禁用模型" mode="tags" allowClear style={{ width: '100%' }} disabled={saving} placeholder="选择或输入模型 ID，按回车添加"
            options={(account.catalog || []).map(m => ({ value: m.name, label: 'raccoon/' + m.name }))}
            value={draft.disabled_models} onChange={v => set('disabled_models', v)} />
        </div>
        <Button disabled={saving} onClick={() => setDraft(current => ({ ...current, weight: 1, reserve_credits: null, disabled_models: [] }))}>恢复默认值</Button>
      </Space>}
    </Modal>
  </>;
}

export default function RaccoonAccounts({ api, account, groups, onComplete, disabled }) {
  const { message } = App.useApp();
  const { modal } = App.useApp();
  const checkSession = () => modal.confirm({
    title: '检查这个小浣熊账号的会话？',
    content: '将读取商汤会话信息，可能更新上次在线时间。检查不会续期或领取积分。' + (account.enabled ? '' : '此账号已停用，本次仅检查，不启用。'),
    onOk: async () => {
      setBusy(true);
      try {
        await api(root + encodeURIComponent(account.account_id) + '/refresh', request('POST', { resource: 'session', include_disabled: !account.enabled }));
        message.success('会话检查成功。');
      } catch { message.error('会话检查失败，请检查授权及最近采集错误。'); }
      finally { setBusy(false); }
      try { await onComplete(); } catch { message.warning('请手动刷新列表。'); }
    },
  });
  const [open, setOpen] = useState(false);
  const [input, setInput] = useState('');
  const [targets, setTargets] = useState([]);
  const [source, setSource] = useState(null);
  const [password, setPassword] = useState('');
  const [result, setResult] = useState(null);
  const [busy, setBusy] = useState(false);
  const [label, setLabel] = useState('');
  const kind = source?.kind || 'credentials';
  const encrypted = kind === 'encrypted';
  const metadata = kind === 'metadata';
  const done = result?.preview === false;
  const clearInput = () => { setInput(''); setSource(null); setPassword(''); setResult(null); };
  const close = () => { if (!busy) { setOpen(false); clearInput(); setTargets([]); } };
  const readFiles = async files => {
    if (!files.length || busy) return;
    clearInput();
    setBusy(true);
    try {
      setSource(await readRaccoonFiles(files, !!account));
    } catch (e) {
      const index = /^json:(\d+)$/.exec(e.message)?.[1];
      message.error(index ? '第 ' + index + ' 个文件不是有效的 JSON。'
        : account ? '请上传只含一个账号的凭据 JSON 文件，最大 4 MiB。'
        : e.message === 'separate' ? '加密迁移包和元数据文件请分别单独选择。'
        : '请检查文件格式和版本。普通凭据每批最多 100 个账号，共 4 MiB。');
    } finally { setBusy(false); }
  };
  const submit = async () => {
    if (done) { close(); return; }
    if (busy || disabled || (encrypted && !validTransferPassword(password))) return;
    let body;
    try { body = source ? raccoonFileBody(source, account ? [] : targets, password) : raccoonImportBody(input, targets, !!account); }
    catch { message.error(account ? '只允许更新一个账号，请检查授权内容。' : '请检查导出格式、版本与数量，最多 100 条，最大 4 MiB。'); return; }
    const preview = !account && !result?.preview;
    const path = account ? root + encodeURIComponent(account.account_id) + '/reauthorize' : raccoonImportStep(kind, preview);
    setBusy(true);
    try {
      const reply = await api(path, raccoonImportRequest(body, metadata ? null : result));
      const receipt = raccoonReceipt(reply, kind, preview);
      setResult({ ...receipt, origins: source?.origins });
      if (!preview) {
        setInput(''); setSource(null); setPassword('');
        try { await onComplete(); } catch { message.warning('操作已返回结果，列表刷新失败，请手动刷新。'); }
      }
    } catch (e) {
      setResult(null); setPassword('');
      message.error(Object.hasOwn(errors, e.message) ? errors[e.message] : encrypted ? '请检查加密文件和密码。若已提交，请先刷新列表。' : '操作未确认成功，请刷新列表检查账号、分组和凭据后端。');
    } finally { setBusy(false); }
  };
  const saveLabel = async () => {
    setBusy(true);
    try { await api(providerAccountPath(account), request('PATCH', { label: label.trim() })); await onComplete(); message.success('备注已保存'); }
    catch { message.error('备注保存失败'); } finally { setBusy(false); }
  };
  return <Space wrap>
    <Button icon={account ? undefined : <UploadOutlined />} disabled={disabled} onClick={() => { setOpen(true); setLabel(account?.label || ''); }}>{account ? '更新小浣熊授权 / 备注' : '导入商汤小浣熊'}</Button>
    {account && <Button disabled={disabled || busy} onClick={checkSession}>检查小浣熊会话</Button>}
    {account && raccoonClaimCurrent(account) && account.daily_claim?.status === 'claimable' && <Button href="https://xiaohuanxiong.com/" target="_blank" rel="noopener noreferrer">前往商汤官网领取积分</Button>}
    {account && <RaccoonScheduling account={account} api={api} onComplete={onComplete} disabled={disabled || busy} />}
    <Modal open={open} width={800} title={account ? '更新商汤小浣熊账号' : '导入商汤小浣熊账号'} onCancel={close} onOk={submit} confirmLoading={busy} closable={!busy} maskClosable={!busy} keyboard={!busy} cancelButtonProps={{ disabled: busy }} cancelText="取消"
      okButtonProps={{ disabled: busy || (!done && (disabled || (encrypted && !validTransferPassword(password)) || (result?.preview ? !result.success : !source && !input.trim()))) }}
      okText={result && !result.preview ? '关闭' : account ? '更新授权' : result ? '确认导入' : encrypted ? '解密预览' : '预览'}>
      <Space direction="vertical" style={{ width: '100%' }}>
        {account && <Space.Compact style={{ width: '100%' }}><Input aria-label="小浣熊账号备注" maxLength={100} value={label} onChange={e => setLabel(e.target.value)} /><Button disabled={busy} onClick={saveLabel}>保存备注</Button></Space.Compact>}
        {(!result || result.preview) && <>
          <Alert type="info" showIcon message={account ? '仅更新同一账号的凭据。提交时将在线验证，保留原备注、分组、调度设置和启停状态。'
            : metadata ? '已识别小浣熊元数据。仅迁移备注、数字 UID、分组和调度设置。新账号停用，需重新授权和配置代理。'
            : '预览不访问上游。确认时只导入可用条目，重复账号会跳过。新账号默认停用，导入后请在详情采集模型。'} />
          <Typography.Text>{account ? '请选择单个账号的 JSON 文件，或粘贴授权内容。'
            : '可多选 v1 导出文件、账号对象或数组，每批最多 100 个账号、共 4 MiB。加密迁移包或元数据文件请单独选择。'}</Typography.Text>
          <Space wrap>
            <label className="ant-btn ant-btn-default"><input type="file" multiple={!account} accept=".json,application/json" hidden disabled={busy || disabled} onChange={e => { const files = Array.from(e.target.files); e.target.value = ''; readFiles(files); }} />选择 JSON 文件</label>
            {source && <Typography.Text>{source.name}{source.origins ? ' · ' + source.origins.length + ' 个账号' : encrypted ? ' · 加密迁移包' : ' · 元数据'}</Typography.Text>}
            {(source || input) && <Button type="link" disabled={busy} onClick={clearInput}>清空</Button>}
          </Space>
          {!source && <Input.TextArea aria-label="小浣熊授权内容" placeholder="粘贴完整导出 JSON、账号对象、数组，或每行一条 JWT" value={input} autoComplete="off" spellCheck={false} rows={4} disabled={busy} onChange={e => { setInput(e.target.value); setResult(null); }} />}
          {encrypted && <Input.Password autoComplete="new-password" aria-label="迁移密码" placeholder="迁移密码（12 至 1024 字节）" disabled={busy} value={password} onChange={e => { setPassword(e.target.value); setResult(null); }} />}
          {!account && !metadata && <Select aria-label="小浣熊目标分组" placeholder={encrypted ? '保留原分组，或选择统一目标组' : '按文件分组，未匹配则使用 default。可手动选择覆盖'} mode="multiple" allowClear style={{ width: '100%' }} value={targets} disabled={busy} onChange={v => { setTargets(v); setResult(null); }} options={groups.filter(g => g.region !== 'global').map(g => ({ value: g.name, label: g.name }))} />}
          {!account && !metadata && !encrypted && <Typography.Text type="secondary">仅使用已获授权的凭据。手机号、设备状态、文件积分和 refresh_token 不保存。</Typography.Text>}
        </>}
        {result && <Typography.Text>{result.preview ? '可导入' : '成功'} {result.success} / {result.results.length} 条</Typography.Text>}
        {result && <Table size="small" scroll={{ x: 650 }} rowKey="index" pagination={{ pageSize: 5 }} dataSource={result.results} columns={[
          { title: result.origins ? '文件 / 条目' : '序号', render: (_, row) => {
            const origin = result.origins?.[row.index];
            return origin ? origin.file + ' / ' + origin.row : row.index + 1;
          } },
          { title: '账号', render: (_, row) => row.label || row.account_id?.slice(0, 12) || '未识别' },
          { title: '到期时间', render: (_, row) => row.expires_at ? new Date(row.expires_at * 1000).toLocaleString() : '未知' },
          ...(!account ? [{ title: '目标分组 / 代理槽位', render: (_, row) => [row.groups?.join('、'), row.proxy_slot].filter(Boolean).join(' / ') || '—' }] : []),
          { title: '结果', render: (_, row) => <>
            <div>{errors[row.code] || row.code || labels[row.status]}</div>
            {row.warnings?.map(code => <div key={code}><Typography.Text type="warning">{errors[code] || code}</Typography.Text></div>)}
          </> },
        ]} />}
      </Space>
    </Modal>
  </Space>;
}
