import React from 'react';
import { Alert, Descriptions, Space, Table, Tag, Typography } from 'antd';
import { normalizeDiscoveredModelMetadata } from '../lib/providerAccounts';

const { Text } = Typography;
const names = { images: '图片', tools: '工具', reasoning: '推理', structured_output: '结构化输出', audio: '音频', video: '视频', files: '文件' };
const states = { supported: '上游目录声明支持', unsupported: '上游目录声明不支持', unknown: '未知' };
const time = value => value ? new Date(value).toLocaleString() : '未知';
const count = value => value > 0 ? value.toLocaleString() : '未知';

export default function CodeArtsModels({ account }) {
  const models = normalizeDiscoveredModelMetadata(account?.discovered_models);
  return <Space direction="vertical" size={12} style={{ width: '100%', marginTop: 18 }}>
    <Text strong>模型能力与参数证据</Text>
    <Alert type="info" showIcon message="能力来自所列来源的目录声明，尚不等于真实推理验证。未知能力保持未知；音频、视频和文件输入本轮仍未实现。最大输出上限不代表默认生成预算。" />
    <Table size="small" rowKey="id" pagination={{ pageSize: 10 }} scroll={{ x: 600 }} dataSource={models} columns={[
      { title: '模型', render: (_, model) => <Space direction="vertical" size={0}><Text>{model.name}</Text><Text type="secondary">codearts/{model.id}</Text></Space> },
      { title: '上下文', dataIndex: 'context_window', render: count }, { title: '输出上限', dataIndex: 'max_tokens', render: count },
      { title: '图片能力', render: (_, model) => <Tag color={model.capabilities.images.state === 'supported' ? 'green' : undefined}>{states[model.capabilities.images.state]}</Tag> },
      { title: '当前倍率', render: (_, model) => model.pricing?.current_rate_confirmed && model.pricing.current_ratio_display ? model.pricing.current_ratio_display : '未知' },
    ]} expandable={{ expandedRowRender: model => <Space direction="vertical" size={12} style={{ width: '100%' }}>
      <Text type="secondary">元数据观察时间：{time(model.metadata_observed_at)}</Text>
      <Text type="secondary">目录福利路由：{model.benefit === true ? '是（不据此认定免费或额度）' : model.benefit === false ? '否' : '未知'}</Text>
      <Table size="small" rowKey="key" pagination={false} dataSource={Object.entries(model.capabilities).map(([key, evidence]) => ({ key, ...evidence }))} columns={[{ title: '能力', dataIndex: 'key', render: key => names[key] }, { title: '上游声明', dataIndex: 'state', render: value => states[value] }, { title: '来源', dataIndex: 'source', render: value => value || '未知' }, { title: '观察时间', dataIndex: 'observed_at', render: time }]} />
      {model.pricing && <><Text strong>倍率原始展示档位</Text><Text type="secondary">仅展示上游 ratio_display / before_display_ratio 和时段元数据；存在 off_peak 等档位不代表当前时刻已符合条件，也不据此推算成本。</Text><Descriptions column={1} size="small" items={[{ key: 'source', label: '来源', children: model.pricing.source || '未知' }, { key: 'observed', label: '观察时间', children: time(model.pricing.observed_at) }, { key: 'confirmed', label: '当前倍率确认', children: model.pricing.current_rate_confirmed ? '来源已明确确认' : '未确认' }]} /><Table size="small" pagination={false} rowKey={(_, index) => index} dataSource={model.pricing.credit} columns={[{ title: '时段 ID', dataIndex: 'time_slot_id', render: value => value || '未知 / 默认档' }, { title: 'ratio_display', dataIndex: 'ratio_display', render: value => value || '未知' }, { title: 'before_display_ratio', dataIndex: 'before_display_ratio', render: value => value || '未知' }]} /><Table size="small" pagination={false} rowKey="id" dataSource={Object.entries(model.pricing.time_slots).map(([id, slot]) => ({ id, ...slot }))} columns={[{ title: '时段 ID', dataIndex: 'id' }, { title: '时区', dataIndex: 'timezone', render: value => value || '未知' }, { title: 'schedule', dataIndex: 'schedule', render: value => value ?? 'null' }, { title: 'duration / unit', render: (_, slot) => `${slot.duration ?? 'null'} / ${slot.timeunit || '未知'}` }, { title: '显式默认档', dataIndex: 'default', render: value => value ? '是' : '否' }]} /></>}
    </Space> }} locale={{ emptyText: '尚无自动发现的模型元数据；手填模型的能力保持未知。' }} />
  </Space>;
}
