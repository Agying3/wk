import React from 'react';
import { Card, Empty, Space, Tag } from 'antd';

export default function ModelsPage({ models = [] }) {
  return <Card title="可用模型">{models.length
    ? <Space wrap>{models.map(model => <Tag key={model.id} color="blue">{model.id}</Tag>)}</Space>
    : <Empty image={Empty.PRESENTED_IMAGE_SIMPLE} description="暂无可用模型" />}</Card>;
}
