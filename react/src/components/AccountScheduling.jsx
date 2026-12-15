import React, { useState } from 'react';
import { App, Button, Input, InputNumber, Modal, Select, Space, Typography } from 'antd';
import { accountPolicyDraft } from '../lib/providerAccounts';

const request = (method, value) => ({ method, headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(value) });

export function AccountScheduling({ account, api, onComplete, disabled }) {
  const { message } = App.useApp();
  const wb = account.provider === 'workbuddy';
  const root = '/admin/providers/' + account.provider + '/accounts/';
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
      message.error(e.message?.endsWith('_policy_changed') ? '设置已变化，请刷新后重新编辑。' : '保存失败，请核对模型、权重和保留积分。');
      if (['account_policy_changed', 'raccoon_policy_changed'].includes(e.message)) {
        setDraft(null);
        try { await onComplete(); } catch { message.warning('请手动刷新账号列表。'); }
      }
    } finally { setSaving(false); }
  };
  return <>
    <Button disabled={disabled || saving || !account.policy_revision} onClick={() => setDraft(accountPolicyDraft(account))}>编辑调度设置</Button>
    <Modal title={(wb ? 'WorkBuddy' : '小浣熊') + ' 调度设置'} open={!!draft} onCancel={() => setDraft(null)} onOk={save} okText="保存设置" cancelText="取消"
      confirmLoading={saving} closable={!saving} maskClosable={!saving} keyboard={!saving} cancelButtonProps={{ disabled: saving }}
      okButtonProps={{ disabled: disabled || saving || !(draft?.weight > 0 && draft.weight <= 1000000) || (draft?.reserve_credits ?? 0) < 0 }}>
      {draft && <Space direction="vertical" size="middle" style={{ width: '100%' }}>
        <Space wrap>
          <label>调度权重 <InputNumber aria-label="调度权重" disabled={saving} min={0} max={1000000} value={draft.weight} onChange={v => set('weight', v)} /></label>
          <label>保留积分 <InputNumber aria-label="保留积分" disabled={saving} min={0} placeholder="不保留" value={draft.reserve_credits} onChange={v => set('reserve_credits', v)} /></label>
        </Space>
        <Typography.Text type="secondary">权重默认为 1。保留积分留空表示不限制。设为正数后，余额未知、费用待核对或余额不高于该值时，{wb ? '暂停该账号的模型请求。' : '只允许目录明确免费的模型。'}并发请求仍可能使最终余额低于门槛。</Typography.Text>
        <div>禁用模型
          <Select aria-label="禁用模型" mode="tags" allowClear style={{ width: '100%' }} disabled={saving} placeholder="选择或输入模型 ID，按回车添加"
            options={(account.catalog || []).map(m => ({ value: m.name, label: wb ? m.name : 'raccoon/' + m.name }))}
            value={draft.disabled_models} onChange={v => set('disabled_models', v)} />
        </div>
        <Button disabled={saving} onClick={() => setDraft(current => ({ ...current, weight: 1, reserve_credits: null, disabled_models: [] }))}>恢复默认值</Button>
      </Space>}
    </Modal>
  </>;
}

export function WorkBuddyLabel({ account, api, disabled, onComplete }) {
  const { message } = App.useApp();
  const [draft, setDraft] = useState(null);
  const [saving, setSaving] = useState(false);
  const save = async () => {
    if (!draft || saving) return;
    setSaving(true);
    try {
      const reply = await api('/admin/accounts/workbuddy/' + encodeURIComponent(account.account_id), request('PATCH', draft));
      if (!reply?.ok) throw new Error();
      setDraft(null);
      message.success('已保存本地备注');
      try { await onComplete(); } catch { message.warning('备注已保存，请手动刷新列表。'); }
    } catch (e) {
      if (e.message === 'account_policy_changed') {
        setDraft(null);
        message.error('账号设置已变化，请刷新后重新编辑。');
        try { await onComplete(); } catch { message.warning('请手动刷新账号列表。'); }
      } else { message.error('备注保存失败，请核对账号后重试。'); }
    }
    finally { setSaving(false); }
  };
  return <>
    <Button disabled={disabled || saving || !account.policy_revision} onClick={() => setDraft({ label: account.label || '', policy_revision: account.policy_revision })}>编辑备注</Button>
    <Modal title="WorkBuddy 账号备注" open={!!draft} onOk={save} onCancel={() => setDraft(null)} confirmLoading={saving} closable={!saving} maskClosable={!saving} keyboard={!saving} cancelButtonProps={{ disabled: saving }} okText="保存" cancelText="取消"
      okButtonProps={{ disabled: disabled || new TextEncoder().encode(draft?.label || '').length > 200 }}>
      <Input disabled={saving} aria-label="账号备注" value={draft?.label || ''} onChange={e => setDraft({ ...draft, label: e.target.value })} placeholder="留空恢复显示原昵称" />
      <Typography.Text type="secondary">只影响本地显示，保留原登录昵称。</Typography.Text>
    </Modal>
  </>;
}
