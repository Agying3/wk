import React, { useEffect, useRef, useState } from 'react';
import { Alert, Button, Card, InputNumber, Space, Typography } from 'antd';
import { canSaveGrowthConcurrency, confirmGrowthConcurrencySave, readGrowthConcurrency } from '../lib/growthConcurrency.js';

export default function GrowthConcurrency({ api }) {
  const [value, setValue] = useState(null);
  const [saved, setSaved] = useState(null);
  const [loading, setLoading] = useState(true);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState('');
  const [revision, setRevision] = useState(0);
  const [snapshotReady, setSnapshotReady] = useState(false);
  const saveActive = useRef(false);
  const alive = useRef(false);
  useEffect(() => {
    alive.current = true;
    return () => { alive.current = false; };
  }, []);
  useEffect(() => {
    let disposed = false;
    const controller = new AbortController();
    setLoading(true); setSnapshotReady(false); setError('');
    api('/admin/config', { signal: controller.signal }).then(body => {
      if (disposed) return;
      const current = readGrowthConcurrency(body);
      setValue(current); setSaved(current); setSnapshotReady(true);
    }).catch(() => {
      if (!disposed) setError('读取成长并发设置失败，请重试。');
    }).finally(() => { if (!disposed) setLoading(false); });
    return () => { disposed = true; controller.abort(); };
  }, [api, revision]);
  const canSave = canSaveGrowthConcurrency({ ready: snapshotReady, loading, saving, value, saved });
  const save = async () => {
    if (saveActive.current || !canSave) return;
    saveActive.current = true;
    const submitted = value;
    setSaving(true); setError('');
    try {
      const result = await api('/admin/config', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ growth_concurrency: submitted }) });
      confirmGrowthConcurrencySave(result);
      if (alive.current) setSaved(submitted);
    } catch {
      if (alive.current) { setSnapshotReady(false); setError('保存成长并发设置失败，未确认更改。草稿已保留，请重新读取核对后再保存。'); }
    } finally { saveActive.current = false; if (alive.current) setSaving(false); }
  };
  return <Card size="small" title="成长任务并发">
    <Space direction="vertical" style={{ width: '100%' }}>
      <Space wrap><label htmlFor="growth-concurrency">不同代理 IP 的最大并发账号数</label><InputNumber id="growth-concurrency" aria-label="成长任务并发数量" min={1} max={128} precision={0} value={value} onChange={setValue} disabled={loading || saving || !snapshotReady} /><Button loading={saving} disabled={!canSave} onClick={save}>保存成长并发</Button><Button disabled={loading || saving} onClick={() => setRevision(n => n + 1)}>重新读取并发</Button>{saved !== null && <Typography.Text type="secondary">{snapshotReady ? '当前配置' : '上次读取'} {saved}（默认 16，范围 1–128）</Typography.Text>}</Space>
      <Typography.Text type="secondary">保存后立即生效。相同账号或代理服务器连接 IP 始终串行；未知 IP 保守串行，实际并发受独立 IP 数和可用端口限制。调小上限不会中断已准入任务，待它们完成后按新值继续。端口不足时保留业务绑定和测速余量，并明确报告任务失败。</Typography.Text>
      {error && <Alert type="warning" showIcon message={error} />}
    </Space>
  </Card>;
}
