import React from 'react';
import { Alert, Input, Modal, Typography } from 'antd';
import { KeyOutlined } from '@ant-design/icons';

export default function AdminUnlockModal({ auth, onUnlock }) {
  return <Modal open={auth.locked} confirmLoading={auth.unlocking} title="控制台验证" onOk={onUnlock}
    onCancel={() => {}} okText="解锁" cancelButtonProps={{ style: { display: 'none' } }}>
    <Alert message="请输入管理员密钥（config 里的 api_key）。分组密钥不能解锁控制台。" type="info" showIcon style={{ marginBottom: 14 }} />
    <Typography.Paragraph><a href="/legal" target="_blank" rel="noopener noreferrer">AGPL-3.0-only · 许可证与对应源码</a></Typography.Paragraph>
    <Input.Password prefix={<KeyOutlined />} value={auth.draft} disabled={auth.unlocking}
      onChange={event => auth.setDraft(event.target.value)} onPressEnter={onUnlock} placeholder="输入管理员密钥" />
  </Modal>;
}
