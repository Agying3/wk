import React, { useEffect, useRef, useState } from 'react';
import { Alert, App, Button, Modal, Space, Table, Tag, Typography } from 'antd';
import { downloadFile } from '../lib/accountManagement';
import { codeArtsErrorText } from '../lib/codearts';
import { CODEARTS_METADATA_MAX_BYTES, codeArtsMetadataDocument, codeArtsMetadataExportRequest, codeArtsMetadataImportRequest, codeArtsMetadataPreviewRequest, codeArtsMetadataReceipt } from '../lib/codeartsMetadata';
import { codeArtsAccountImportErrorText, codeArtsAccountImportFile, codeArtsCredentialImportReceipt, codeArtsCredentialImportRequest, codeArtsCredentialPreview } from '../lib/codeartsAccountImport';

const { Text } = Typography;

export default function CodeArtsMetadataTransfer({ api, mode, accounts = [], onClose, onImported }) {
  const { message, modal } = App.useApp();
  const [document, setDocument] = useState(null), [sourceKind, setSourceKind] = useState(''), [fileName, setFileName] = useState('');
  const [preview, setPreview] = useState(null), [receipt, setReceipt] = useState(null), [selected, setSelected] = useState([]);
  const [credentialPreview, setCredentialPreview] = useState(null), [credentialReceipt, setCredentialReceipt] = useState(null), [credentialAttempted, setCredentialAttempted] = useState(false);
  const [busy, setBusy] = useState(false), [error, setError] = useState('');
  const active = useRef(false), revision = useRef(0), credentialRaw = useRef(''), alive = useRef(true);
  useEffect(() => { alive.current = true; return () => { alive.current = false; revision.current++; credentialRaw.current = ''; }; }, []);
  const close = () => { if (!busy) { revision.current++; credentialRaw.current = ''; onClose(); } };
  const loadFile = async file => {
    const serial = ++revision.current;
    credentialRaw.current = ''; setSourceKind(''); setError(''); setPreview(null); setReceipt(null); setDocument(null); setFileName(''); setSelected([]);
    setCredentialPreview(null); setCredentialReceipt(null); setCredentialAttempted(false);
    if (!file) return;
    if (file.size > CODEARTS_METADATA_MAX_BYTES) { setError('元数据文件不能超过 16 MiB。'); return; }
    setBusy(true);
    try {
      const value = codeArtsAccountImportFile(await file.text());
      if (!alive.current || serial !== revision.current) return;
      setSourceKind(value.kind);
      if (value.kind === 'credentials') credentialRaw.current = value.credential_json;
      else { setDocument(value.document); setFileName(file.name); }
    } catch (failure) { if (alive.current && serial === revision.current) setError(codeArtsAccountImportErrorText(failure)); }
    finally { if (alive.current && serial === revision.current) setBusy(false); }
  };
  const run = async (operation, errorText = codeArtsErrorText) => {
    if (active.current) return; active.current = true; setBusy(true); setError('');
    try { await operation(); } catch (failure) { if (alive.current) setError(errorText(failure)); }
    finally { active.current = false; if (alive.current) setBusy(false); }
  };
  const exportMetadata = () => run(async () => {
    const request = codeArtsMetadataExportRequest(accounts), response = await api(request.path, request.options), safe = codeArtsMetadataDocument(response);
    downloadFile(JSON.stringify(safe, null, 2), 'codearts-metadata-' + new Date().toISOString().slice(0, 10) + '.json');
    message.success('已导出码道元数据；文件不含凭据，目标仍需重新授权。'); credentialRaw.current = ''; onClose();
  });
  const previewMetadata = () => run(async () => {
    const request = codeArtsMetadataPreviewRequest(document), response = await api(request.path, request.options), next = codeArtsMetadataReceipt(response);
    if (next.version !== 2 || next.mode !== 'metadata' || !next.credentials_excluded || next.results.length !== document.accounts.length) throw new Error('incomplete preview');
    setPreview(next); setSelected(next.results.filter(row => row.status === 'ready').map(row => row.source_account_id));
  });
  const importMetadata = () => {
    const frozen = selected.map(account_id => ({ provider: 'codearts', account_id }));
    modal.confirm({ title: '导入码道元数据', okText: '确认建立停用账号', cancelText: '取消', content: `将为 ${frozen.length} 个所选条目创建待授权且停用的码道账号，不迁移任何凭据。目标分组必须已存在并符合码道约束。之后需在添加账号页选择待授权账号，完成浏览器授权。`, onOk: () => run(async () => {
      const request = codeArtsMetadataImportRequest(document, frozen), response = await api(request.path, request.options), next = codeArtsMetadataReceipt(response);
      if (next.version !== 2 || next.mode !== 'metadata' || !next.credentials_excluded || next.results.length !== frozen.length) throw new Error('incomplete import receipt');
      setReceipt(next); setPreview(null); setSelected([]); await onImported?.();
    }) });
  };
  const previewCredentials = () => run(async () => {
    const request = codeArtsCredentialImportRequest(credentialRaw.current, 'preview');
    const next = codeArtsCredentialPreview(await api(request.path, request.options));
    if (alive.current) setCredentialPreview(next);
  }, codeArtsAccountImportErrorText);
  const importCredentials = () => {
    if (!credentialPreview || !credentialRaw.current || credentialAttempted) return;
    const serial = revision.current;
    modal.confirm({ title: '核验并导入码道完整账号', okText: '确认请求华为并导入', cancelText: '取消', okButtonProps: { danger: true }, content: <Space direction="vertical">
      <Text>将请求华为校验账号身份，并加密保存凭据。新账号保持停用且未分组；不会迁移来源文件的启停、模型缓存、分组或代理设置。</Text>
      <Text>来源仍在使用时会争用刷新凭据。建议先停用来源，避免两端同时续期；此文件导入不提供一次性交接保证。</Text>
      <Text>导入成功后核对模型、选择分组再启用。失败或回执不完整时请先核对账号列表，不会自动重复提交。</Text>
    </Space>, onOk: () => run(async () => {
      if (serial !== revision.current || !credentialRaw.current || credentialAttempted) throw new Error('import selection changed');
      const request = codeArtsCredentialImportRequest(credentialRaw.current, 'import');
      setCredentialAttempted(true);
      credentialRaw.current = '';
      try {
        const next = codeArtsCredentialImportReceipt(await api(request.path, request.options));
        if (alive.current) { setCredentialReceipt(next); setCredentialPreview(null); message.success('码道账号已导入并停用；核对模型、选择分组后再启用。'); }
      } finally {
        credentialRaw.current = '';
        try { await onImported?.(); } catch { /* Reconcile separately; never replay the credential import. */ }
      }
    }, codeArtsAccountImportErrorText) });
  };
  const credentials = sourceKind === 'credentials';
  const rows = receipt?.results || preview?.results || [];
  const action = credentials ? credentialPreview ? importCredentials : previewCredentials : preview ? importMetadata : previewMetadata;
  const actionDisabled = credentials ? !sourceKind || credentialAttempted : !document || !!preview && !selected.length;
  return <Modal title={mode === 'export' ? '导出码道元数据 v2' : '导入码道账号（自动识别文件）'} open onCancel={close} width={760} maskClosable={!busy} closable={!busy} footer={<Space>
    <Button onClick={close} disabled={busy}>关闭</Button>
    {mode === 'export' ? <Button type="primary" onClick={exportMetadata} loading={busy} disabled={!accounts.length}>确认导出 {accounts.length} 个账号元数据</Button> : !receipt && !credentialReceipt && <Button type="primary" onClick={action} loading={busy} disabled={actionDisabled}>{credentials ? credentialAttempted ? '已提交，请先核对列表' : credentialPreview ? '核验并导入账号' : '离线预览完整账号' : preview ? '确认导入所选元数据' : '只读预览'}</Button>}
  </Space>}>
    <Space direction="vertical" size={14} style={{ width: '100%' }}>
      <Alert type="info" showIcon message={mode === 'export' || sourceKind === 'metadata' ? '元数据只包含备注、分组和手填模型，不含凭据。导入后默认停用且必须重新授权。' : '支持码道元数据 v2（最多 16 MiB）和 Agent2API 完整账号 JSON（最多 1 MiB）。完整凭据只保留在当前页面内存，不回显原始标签、账号标识或秘密。'} />
      {error && <Alert type="warning" showIcon message={error} />}
      {/* Keep the native file input uncontrolled; never write a selected filename back. */}
      {mode === 'import' && <><input type="file" accept="application/json,.json" aria-label="码道账号文件" disabled={busy || !!receipt || !!credentialReceipt} onChange={event => { const file = event.currentTarget.files?.[0]; event.currentTarget.value = ''; void loadFile(file); }} />
        {fileName && <Text>文件：{fileName} · {document?.accounts.length || 0} 个元数据条目</Text>}
        {credentials && <Text>已识别 Agent2API 码道完整账号文件。离线预览只解析文件，不请求华为；实际导入需另行确认。</Text>}
      </>}
      {mode === 'export' && <Table size="small" rowKey="account_id" pagination={false} dataSource={accounts} columns={[{ title: '账号', render: (_, row) => row.name || row.label || row.account_id }, { title: '账号 ID', dataIndex: 'account_id' }]} />}
      {credentialPreview && !credentialAttempted && <Alert type="info" showIcon message="离线预览完成，华为身份尚未校验" description={<Space direction="vertical"><Text>凭据到期：{new Date(credentialPreview.expires_at).toLocaleString()}</Text><Text>实际导入将校验身份；新账号停用、未分组，不采用来源模型缓存或代理设置。</Text></Space>} />}
      {credentialAttempted && !credentialReceipt && <Text type="warning">本次导入已提交，页面已清除原始凭据。请先核对账号列表；重新选择文件不会自动导入。</Text>}
      {credentialReceipt && <Alert type="success" showIcon message="已导入并停用；核对模型、选择分组后再启用" description={<Space direction="vertical"><Text>目标账号：<Text copyable>{credentialReceipt.account_id}</Text></Text>{credentialReceipt.model_refresh_pending && <Text>自动目录尚未就绪，请在账号详情手动刷新模型。</Text>}<Button onClick={() => { credentialRaw.current = ''; onClose(); location.hash = '#/pool'; }}>前往账号列表核对</Button></Space>} />}
      {rows.length > 0 && <Table size="small" rowKey="source_account_id" dataSource={rows} pagination={{ pageSize: 10 }} rowSelection={preview ? { selectedRowKeys: selected, onChange: setSelected, getCheckboxProps: row => ({ disabled: busy || row.status !== 'ready' }) } : undefined} columns={[{ title: '来源账号', dataIndex: 'source_account_id' }, { title: '目标账号', dataIndex: 'account_id', render: value => value || '待创建' }, { title: '结果', dataIndex: 'status', render: status => <Tag color={['ready', 'success'].includes(status) ? 'green' : status === 'failed' ? 'red' : undefined}>{({ ready: '可导入', success: '已创建待授权账号', failed: '失败', skipped: '已跳过' })[status]}</Tag> }, { title: '说明', render: (_, row) => ['ready', 'success'].includes(row.status) ? '保持停用；完成浏览器授权后核对模型与分组' : row.code }]} />}
      {receipt && <Space><Button onClick={() => { credentialRaw.current = ''; onClose(); location.hash = '#/accounts'; }}>前往添加账号完成授权</Button><Text type="secondary">选择上方对应的目标账号 ID，避免新建重复账号。</Text></Space>}
      <Text type="secondary">WorkBuddy 继续使用原有加密凭据导入。需要受控退役来源时，可使用独立的码道跨实例一次性交接。</Text>
    </Space>
  </Modal>;
}
