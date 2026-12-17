import { AccountScheduling } from './AccountScheduling';
import { MANAGEMENT_RECEIPT, requireCompleteBusiness } from '../lib/managementReceipt';
import React, { useRef, useState } from 'react';
import { Alert, App, Button, Checkbox, Input, InputNumber, Modal, Progress, Select, Space, Table, Typography } from 'antd';
import { UploadOutlined } from '@ant-design/icons';
import { validTransferPassword } from '../lib/accountTransfer';
import { raccoonFileBody, raccoonImportRequest, raccoonImportStep, raccoonReceipt, readRaccoonFiles } from '../lib/raccoonImport';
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
  refresh_history_missing: '旧凭据缺失，无法核对上次轮换。请先在账号详情中仅补充访问令牌，再用新获取的授权更新。',
  refresh_retired: '该刷新令牌已用过或上次续期结果不明，请从上游重新获取授权',
  refresh_missing: '缺少刷新令牌，保留原授权', older_credential: '文件中的凭据更早到期，未覆盖',
  account_not_found: '账号不存在，未新增', replace_authorization: '仅更新授权，保留本地设置', not_selected: '未选择',
  stopped_after_failure: '前一条失败，已停止后续操作', invalid_selection: '选择已变化，请重新预览', account_changed: '账号已变化，请重新预览', invalid_raccoon_import: '请检查文件版本、数量、重复字段和格式',
  raccoon_preview_changed: '账号、分组或代理槽位与预览不一致，请重新预览。此次未导入任何账号。',
  raccoon_policy_changed: '账号或调度设置已变化，请刷新后重新编辑。',
  raccoon_label_changed: '备注已被其他管理员修改，请刷新后重新编辑。',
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
        <Alert type="warning" showIcon message="文件包含加密授权及刷新令牌（如有）。请勿在两端同时续期同一账号。密码与文件分开保管。" />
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

export default function RaccoonAccounts({ api, account, groups, onComplete, disabled }) {
  const { message } = App.useApp();
  const { modal } = App.useApp();
  const checkSession = () => modal.confirm({
    title: '检查这个小浣熊账号的会话？',
    content: '将读取商汤会话信息，可能更新上次在线时间。不会领取积分。' + (account.enabled ? '已启用自动续期的账号在临期或收到 401 时可能轮换授权。' : '此账号已停用，本次只检查现有凭据，账号将保持停用。'),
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
  const fileRef = useRef(null);
  const [targets, setTargets] = useState([]);
  const [source, setSource] = useState(null);
  const [password, setPassword] = useState('');
  const [result, setResult] = useState(null);
  const [busy, setBusy] = useState(false);
  const [label, setLabel] = useState('');
  const [labelRevision, setLabelRevision] = useState('');
  const [updateExisting, setUpdateExisting] = useState(false);
  const [appendGroups, setAppendGroups] = useState(false);
  const [checked, setChecked] = useState([]);
  const [stopOnError, setStopOnError] = useState(false);
  const pending = useRef(null);
  const [progress, setProgress] = useState(null);
  const kind = source?.kind || 'credentials';
  const encrypted = kind === 'encrypted';
  const metadata = kind === 'metadata';
  const done = result?.preview === false;
  const ordinary = !account && kind === 'credentials';
  const updating = ordinary && updateExisting;
  const chooseRows = ordinary && result?.preview;
  const single = source?.origins?.length === 1;
  const resetSelection = () => { setSource(null); setPassword(''); setResult(null); setChecked([]); setStopOnError(false); setUpdateExisting(false); setAppendGroups(false); if (!account) setLabel(''); };
  const clearInput = () => {
    if (fileRef.current) fileRef.current.value = '';
    resetSelection();
  };
  const close = () => { if (!busy) { setOpen(false); clearInput(); setTargets([]); } };
  const readFiles = async files => {
    if (busy || disabled) return;
    resetSelection();
    if (!files.length) return;
    setBusy(true);
    try {
      setSource(await readRaccoonFiles(files, !!account));
    } catch (e) {
      if (fileRef.current) fileRef.current.value = '';
      const index = /^json:(\d+)$/.exec(e.message)?.[1];
      message.error(e.message === 'jwt' ? 'TXT 文件中每行应为一条完整的 JWT。' : index ? '第 ' + index + ' 个文件不是有效的 JSON。'
        : account ? '请选择只含一个账号的凭据文件，最大 16 MiB。'
        : e.message === 'separate' ? '加密迁移包和元数据文件请分别单独选择。'
        : '请检查文件格式和版本。普通凭据每批最多 1000 个账号，共 16 MiB。');
    } finally { setBusy(false); }
  };
  const submit = async () => {
    if (done) { close(); return; }
    if (busy || disabled || !source || (encrypted && !validTransferPassword(password))) return;
    let body;
    try { body = raccoonFileBody(source, account ? [] : targets, password, ordinary ? { updateExisting, appendGroups, label: single ? label : '' } : {}); }
    catch { message.error(account ? '只允许更新一个账号，请检查授权内容。' : '请检查导出格式、版本与数量，最多 1000 条，最大 16 MiB。'); return; }
    const preview = !account && !result?.preview;
    const path = account ? root + encodeURIComponent(account.account_id) + '/reauthorize' : raccoonImportStep(kind, preview);
    setBusy(true);
    try {
      const options = raccoonImportRequest(body, metadata ? null : result, chooseRows ? checked : undefined);
      if (chooseRows) {
        pending.current = new AbortController();
        options.signal = pending.current.signal;
        options.headers.Accept = 'application/x-ndjson';
        options.onImportProgress = setProgress;
        setProgress({ completed: 0, total: checked.length, success: 0 });
        if (stopOnError) options.headers['X-Raccoon-Stop-On-Error'] = '1';
      }
      const reply = await api(path, options);
      const receipt = raccoonReceipt(reply, kind, preview);
      setResult({ ...receipt, origins: source?.origins });
      if (preview && ordinary) setChecked(receipt.results.filter(r => r.status === 'new').map(r => r.index));
      if (!preview) {
        setSource(null); setPassword('');
        try { await onComplete(); } catch { message.warning('操作已返回结果，列表刷新失败，请手动刷新。'); }
      }
    } catch (e) {
      setResult(null); setPassword('');
      if (pending.current?.signal.aborted) {
        message.warning('已请求停止后续处理。已完成的操作会保留，请刷新并重新预览。');
        try { await onComplete(); } catch { message.warning('列表刷新失败，请手动刷新。'); }
        return;
      }
      if (chooseRows) {
        try { await onComplete(); } catch { message.warning('导入可能部分完成，请手动刷新列表。'); }
      }
      message.error(Object.hasOwn(errors, e.message) ? errors[e.message] : encrypted ? '请检查加密文件和密码。若已提交，请先刷新列表。' : '操作未确认成功，请刷新列表检查账号、分组和凭据后端。');
    } finally { pending.current = null; setProgress(null); setBusy(false); }
  };
  const saveLabel = async () => {
    if (busy || disabled || !labelRevision) return;
    setBusy(true);
    try {
      const reply = requireCompleteBusiness(await api(providerAccountPath(account), request('PATCH', { label: label.trim(), label_revision: labelRevision })));
      setLabelRevision(reply.account?.label_revision || '');
      message.success('备注已保存');
    } catch (e) {
      const receipt = e[MANAGEMENT_RECEIPT];
      const conflict = e.code === 'raccoon_label_changed' || e.message === 'raccoon_label_changed';
      if (conflict) { setOpen(false); clearInput(); }
      if (receipt?.business.completed.includes('label')) {
        setLabelRevision('');
        message.warning('备注已写入，未能核对最新状态。请查看刷新后的账号详情。');
      } else if (conflict || errors[e.code] || errors[e.message]) {
        message.error(errors[e.code] || errors[e.message]);
      } else {
        setLabelRevision('');
        message.warning('无法确认备注是否保存，请核对最新状态。');
      }
    } finally {
      try { await onComplete(); } catch { message.warning('请手动刷新列表和详情。'); }
      setBusy(false);
    }
  };
  return <Space wrap>
    <Button icon={account ? undefined : <UploadOutlined />} disabled={disabled} onClick={() => { setOpen(true); setLabel(account?.label || ''); setLabelRevision(account?.label_revision || ''); }}>{account ? '更新小浣熊授权 / 备注' : '导入商汤小浣熊'}</Button>
    {account && <Button disabled={disabled || busy} onClick={checkSession}>检查小浣熊会话</Button>}
    {account && raccoonClaimCurrent(account) && account.daily_claim?.status === 'claimable' && <Button href="https://xiaohuanxiong.com/" target="_blank" rel="noopener noreferrer">前往商汤官网领取积分</Button>}
    {account && <AccountScheduling account={account} api={api} onComplete={onComplete} disabled={disabled || busy} />}
    <Modal open={open} width={800} title={account ? '更新商汤小浣熊账号' : '导入商汤小浣熊账号'} onCancel={close} onOk={submit} confirmLoading={busy} closable={!busy} maskClosable={!busy} keyboard={!busy} cancelButtonProps={{ disabled: busy }} cancelText="取消"
      okButtonProps={{ disabled: busy || (!done && (disabled || (encrypted && !validTransferPassword(password)) || (result?.preview ? !result.success || chooseRows && !checked.length : !source))) }}
      okText={result && !result.preview ? '关闭' : account ? '更新授权' : result ? updating ? '确认更新授权' : '确认导入' : encrypted ? '解密预览' : '预览'}>
      <Space direction="vertical" style={{ width: '100%' }}>
        {account && <Space.Compact style={{ width: '100%' }}><Input aria-label="小浣熊账号备注" maxLength={100} value={label} onChange={e => setLabel(e.target.value)} /><Button disabled={busy || !labelRevision || new TextEncoder().encode(label.trim()).length > 200} onClick={saveLabel}>保存备注</Button></Space.Compact>}
        {(!result || result.preview) && <>
          <Alert type="info" showIcon message={account ? '仅更新同一账号的凭据。提交时将在线验证，保留原备注、分组、调度设置和启停状态。新文件若缺少刷新令牌，更新后将只能手动续期。'
            : updating ? '只更新已存在的账号，未匹配的条目会跳过。确认后逐个在线验证，成功后替换授权，保留余额、已扣积分、耗尽状态和本地设置。请重新采集余额核对。'
            : metadata ? '已识别小浣熊元数据。仅迁移备注、数字 UID、分组和调度设置。新账号停用，需重新授权和配置代理。'
            : '预览不访问上游。确认时只导入可用条目，重复账号会跳过。新账号默认停用，导入后请在详情采集模型。'} />
          <Space direction="vertical" size={4} style={{ width: '100%' }}>
            <label htmlFor={account ? 'raccoon-update-file' : 'raccoon-import-file'}>
              <Typography.Text strong>{account ? '选择单个账号的授权文件' : '选择小浣熊账号文件（可多选）'}</Typography.Text>
            </label>
            <input ref={fileRef} id={account ? 'raccoon-update-file' : 'raccoon-import-file'} type="file"
              multiple={!account} accept=".json,.jsonl,.txt,application/json,text/plain" disabled={busy || disabled}
              style={{ maxWidth: '100%' }} onChange={e => readFiles(Array.from(e.currentTarget.files || []))} />
            <Typography.Text type="secondary">{account ? '支持单账号 JSON 或仅含一条 JWT 的 TXT 文件，最大 16 MiB。'
              : '支持小浣熊 v1 导出 JSON、账号对象或数组，JSONL 和每行一条 JWT 的 TXT 文件。每批最多 1000 个账号，共 16 MiB。加密迁移包和元数据文件请单独选择。'}</Typography.Text>
          </Space>
          {source && <Space wrap>
            <Typography.Text>{source.origins ? '已识别 ' + source.origins.length + ' 个账号' : encrypted ? '已识别加密迁移包' : '已识别元数据文件'}</Typography.Text>
            <Button type="link" disabled={busy} onClick={clearInput}>清空</Button>
          </Space>}
          {encrypted && <Input.Password autoComplete="new-password" aria-label="迁移密码" placeholder="迁移密码（12 至 1024 字节）" disabled={busy} value={password} onChange={e => { setPassword(e.target.value); setResult(null); }} />}
          {ordinary && source && <Space wrap>
            <Checkbox disabled={busy} checked={updateExisting} onChange={e => { setUpdateExisting(e.target.checked); setResult(null); }}>只更新已有账号授权</Checkbox>
            {!updating && single && <Input aria-label="导入昵称" value={label} placeholder="覆盖昵称（选填）" maxLength={100} disabled={busy} onChange={e => { setLabel(e.target.value); setResult(null); }} />}
            {!updating && targets.length > 0 && <Checkbox checked={appendGroups} disabled={busy} onChange={e => { setAppendGroups(e.target.checked); setResult(null); }}>追加分组，保留文件分组</Checkbox>}
          </Space>}
          {!account && !metadata && !updating && <Select aria-label="小浣熊目标分组" placeholder={encrypted ? '保留原分组，或选择统一目标组' : '按文件分组，未匹配则使用 default。可手动选择覆盖'} mode="multiple" allowClear style={{ width: '100%' }} value={targets} disabled={busy} onChange={v => { setTargets(v); setResult(null); }} options={groups.filter(g => g.region !== 'global').map(g => ({ value: g.name, label: g.name }))} />}
          {!metadata && !encrypted && <Typography.Text type="secondary">有刷新令牌时存入安全凭据库，账号启用后可自动续期。仅有访问令牌时需手动更新。手机号、设备状态和文件积分不保存。</Typography.Text>}
        </>}
        {chooseRows && <Space wrap>
          <Checkbox disabled={busy} checked={stopOnError} onChange={e => setStopOnError(e.target.checked)}>执行失败时停止后续操作</Checkbox>
          {busy && <Button danger onClick={() => pending.current?.abort()}>停止后续操作</Button>}
        </Space>}
        {progress && <div role="status" aria-live="polite">
          <Typography.Text>已处理 {progress.completed} / {progress.total} 条，成功 {progress.success} 条，失败 {progress.completed - progress.success} 条</Typography.Text>
          <Progress percent={Math.floor(progress.completed * 100 / progress.total)} size="small" />
        </div>}
        {result && <Typography.Text>{result.preview ? updating ? '可更新' : '可导入' : '成功'} {result.success} / {result.results.length} 条{chooseRows && '，已选 ' + checked.length + ' 条'}</Typography.Text>}
        {result && <Table size="small" scroll={{ x: 760 }} rowKey="index" pagination={{ defaultPageSize: 10, showSizeChanger: true }}
          rowSelection={chooseRows ? { selectedRowKeys: checked, preserveSelectedRowKeys: true, onChange: setChecked, getCheckboxProps: row => ({ disabled: busy || row.status !== 'new' }) } : undefined} dataSource={result.results} columns={[
          { title: result.origins ? '文件 / 条目' : '序号', render: (_, row) => {
            const origin = result.origins?.[row.index];
            return origin ? origin.file + ' / ' + origin.row : row.index + 1;
          } },
          { title: '账号', render: (_, row) => row.label || row.account_id?.slice(0, 12) || '未识别' },
          ...(!metadata ? [{ title: '续期凭据', render: (_, row) => row.status === 'new' || row.status === 'success' ? row.warnings?.includes('resume_groups') ? '保留原授权' : row.renewable ? '已提供' : '未提供' : '—' }] : []),
          { title: '到期时间', render: (_, row) => row.expires_at ? new Date(row.expires_at * 1000).toLocaleString() : '未知' },
          ...(!account ? [{ title: '目标分组 / 代理槽位', render: (_, row) => [row.groups?.join('、'), row.proxy_slot].filter(Boolean).join(' / ') || '—' }] : []),
          { title: '结果', render: (_, row) => <>
            <div>{errors[row.code] || row.code || (updating && row.status === 'new' ? '可更新' : labels[row.status])}</div>
            {row.warnings?.map(code => <div key={code}><Typography.Text type="warning">{errors[code] || code}</Typography.Text></div>)}
          </> },
        ]} />}
      </Space>
    </Modal>
  </Space>;
}
