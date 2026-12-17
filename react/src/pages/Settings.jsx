import React from 'react';
import { Alert, Button, Card, Form, Input, InputNumber, Space, Switch, Tooltip, Typography } from 'antd';
import { CheckCircleOutlined, ReloadOutlined } from '@ant-design/icons';
import { upstreamFormPatch, upstreamFormValues } from '../lib/settingsState.js';
import DraftForm from '../components/DraftForm';
const { Text, Paragraph } = Typography;
export default function SettingsPage({ config, configReady = true, actions, onOpenPromptGuard }) {
  const { form, scheduleDraft, creditRefreshing, checkinRunning, configSaving, saveConfig, saveScheduleToggle, saveFeatures, saveBilling, saveUpstreamTimeouts, saveHaozhuma, saveAutoEnroll, saveHaozhumaSid, saveRequestLogRetention, saveMaxRequestBody, saveResponseHistory, refreshCredits, runCheckinAll } = actions;
  const setActiveSection = () => onOpenPromptGuard();
  return (
        <Space direction="vertical" size={16} style={{ width: '100%' }}>
          <Card title="定时任务">
            <DraftForm form={form} layout="inline" onFinish={saveConfig} onValuesChange={changed => scheduleDraft.current.changed(changed)}>
              <Form.Item name="checkin" label="签到小时"><Input placeholder="9,21" style={{ width: 90 }} /></Form.Item>
              <Form.Item name="travel" label="旅行小时"><Input placeholder="9,21" style={{ width: 90 }} /></Form.Item>
              <Form.Item name="activity" label="活跃上报小时"><Input placeholder="10" style={{ width: 70 }} /></Form.Item>
              <Form.Item name="keepalive" label="保活小时"><Input placeholder="22" style={{ width: 70 }} /></Form.Item>
              <Button type="primary" htmlType="submit" disabled={configSaving || !configReady}>保存</Button>
            </DraftForm>
            <Paragraph type="secondary" style={{ margin: '12px 0 0' }}>
              定时任务按上面的整点触发（逗号分隔多个时点）；留空的项保持现有配置不变。
              需要立刻执行时可点右侧按钮（对全部启用中的账号生效）。
              旅行 = 猫猫旅行巡检（领养/派出/领奖）；活跃上报 = 点亮连登 + 解锁领养前置。夜猫子任务与排程已停用。
            </Paragraph>
            <Space wrap style={{ marginTop: 8 }}>
              <Button icon={<CheckCircleOutlined />} loading={checkinRunning} onClick={runCheckinAll}>立即签到（含连登兑换/抽奖）</Button>
              <Button icon={<ReloadOutlined />} loading={creditRefreshing} onClick={refreshCredits}>立即刷新积分</Button>
            </Space>
            <div style={{ marginTop: 16 }}>
              <Space direction="vertical" size={10} style={{ width: '100%' }}>
                {[
                  ['checkin_enabled', '签到', '每日签到 + 余额刷新 + 连登兑换/抽奖闭环'],
                  ['travel_enabled', '猫猫旅行', '独立排程：无猫领养 / 空闲派出 / 到站领奖'],
                  ['activity_enabled', '活跃上报', '每日一条 chat_request_send 事件，点亮连登与任务解锁'],
                  ['keepalive_enabled', 'token 保活', '刷新全部账号 token，session 失效自动禁用'],
                  // autoenroll_growth_tasks 已搬到「自动加号」页（与加号主流程
                  // 同处一目了然），这里不再重复入口。
                ].map(([key, label, desc]) => (
                  <div key={key} style={{ display: 'flex', justifyContent: 'space-between', gap: 24, alignItems: 'flex-start' }}>
                    <div>
                      <Text strong>{label}</Text>
                      <Paragraph type="secondary" style={{ margin: '4px 0 0' }}>{desc}</Paragraph>
                    </div>
                    <Switch disabled={configSaving || !configReady}
                      checked={config[key] !== false}
                      onChange={checked => saveScheduleToggle(key, checked)}
                    />
                  </div>
                ))}
              </Space>
            </div>
          </Card>
          {config.features && (
            <Card title="特性开关">
              <Space direction="vertical" size={12} style={{ width: '100%' }}>
                <Paragraph type="secondary" style={{ margin: 0 }}>
                  保存后即时生效（同时写回 config.json，重启不丢）。只影响出站请求改写，不改变路由与账号选择。
                </Paragraph>
                {config.legacy_prompt_compat_migrated && <Alert type="info" showIcon message="Codex / DSH 兼容设置已迁移到可编辑的系统提示词规则" action={<Button onClick={() => setActiveSection('prompt-guard')}>管理提示词规则</Button>} />}
                {[
                  ['codex_compat', 'Codex 兼容', '改写 Codex CLI 系统提示词身份句（open source → open-source），绕开上游逐字指纹拦截；句子不存在时原样透传。'],
                  ['dsh_compat', 'DSH 兼容', '同义改写 DSH 系统提示词中的固定身份句、Web GUI 说明和路径引用说明；只改写 system/developer 文本，默认关闭。'],
                  ['sanitize_blacklist_fingerprints', '指纹脱敏', '剥离/改写出站请求中的 Claude Code 指纹模板句；关闭后完全原样发送（调试用）。'],
                  ['passthrough', '原始流透传', '流式响应原样转发上游 SSE 字节，保留扩展字段；单请求可用 X-WorkBuddy-Passthrough: false 临时关闭。'],
                  ['anthropic_api', 'Anthropic Messages API', '开放 /v1/messages，支持 Anthropic 客户端；默认关闭，保存后立即生效。'],
                  ['anthropic_strict_downgrade', 'Anthropic strict 静默降级', '默认允许：忽略工具 strict: true，按普通工具执行；关闭后此类请求返回 400。保存后立即生效。'],
                  ['responses_api', 'Responses API', '开放 /v1/responses 端点（OpenAI Responses 协议，Codex CLI 等客户端使用）；关闭后返回 404，只用 Chat Completions 的部署建议关掉。'],
                ].filter(([key]) => !config.legacy_prompt_compat_migrated || !['codex_compat', 'dsh_compat'].includes(key)).map(([key, label, desc]) => (
                  <div key={key} style={{ display: 'flex', justifyContent: 'space-between', gap: 24, alignItems: 'flex-start' }}>
                    <div>
                      <Text strong>{label}</Text>
                      <Paragraph type="secondary" style={{ margin: '4px 0 0' }}>{desc}</Paragraph>
                    </div>
                    <Switch disabled={configSaving || !configReady}
                      checked={!!config.features?.[key]}
                      onChange={checked => saveFeatures({ [key]: checked })}
                    />
                  </div>
                ))}
              </Space>
            </Card>
          )}
          {config.billing && (
            <Card title="积分估算费率">
              <Paragraph type="secondary" style={{ margin: '0 0 12px' }}>
                上游响应未带积分字段时按费率估算消耗（每 1,000 token 积分）。填 0 表示不估算。保存后即时生效。
              </Paragraph>
              <DraftForm
                layout="inline"
                onFinish={values => saveBilling({
                  input_credits_per_1k_tokens: Number(values.input) || 0,
                  output_credits_per_1k_tokens: Number(values.output) || 0,
                  cached_input_credits_per_1k_tokens: Number(values.cached) || 0,
                })}
                initialValues={{
                  input: config.billing?.input_credits_per_1k_tokens ?? 0,
                  output: config.billing?.output_credits_per_1k_tokens ?? 0,
                  cached: config.billing?.cached_input_credits_per_1k_tokens ?? 0,
                }}
              >
                <Form.Item name="input" label="输入"><InputNumber min={0} step={0.001} style={{ width: 140 }} /></Form.Item>
                <Form.Item name="output" label="输出"><InputNumber min={0} step={0.001} style={{ width: 140 }} /></Form.Item>
                <Form.Item name="cached" label="缓存读取"><InputNumber min={0} step={0.001} style={{ width: 140 }} /></Form.Item>
                <Button type="primary" htmlType="submit" disabled={configSaving || !configReady}>保存费率</Button>
              </DraftForm>
            </Card>
          )}
          {config.upstream && (
            <Card title="上游请求超时（秒）">
              <Paragraph type="secondary" style={{ margin: '0 0 12px' }}>
                保存后即时生效，已在途请求不受影响（同时写回 config.json，重启不丢）。
                非流式超时也约束控制面调用（刷 token、签到、对账）。
              </Paragraph>
              <DraftForm
                layout="inline"
                onFinish={values => saveUpstreamTimeouts(upstreamFormPatch(values))}
                initialValues={upstreamFormValues(config.upstream)}
              >
                <Form.Item
                  name="timeout"
                  label={(
                    <Tooltip title="非流式请求（一次性拿完整响应）的整请求上限，含读完响应体。同时约束控制面调用。范围 10-3600。">
                      <span style={{ borderBottom: '1px dashed #bfbfbf' }}>非流式超时</span>
                    </Tooltip>
                  )}
                >
                  <InputNumber min={10} max={3600} style={{ width: 130 }} addonAfter="秒" />
                </Form.Item>
                <Form.Item
                  name="streamTotal"
                  label={(
                    <Tooltip title="流式请求总时长上限。0 = 不限（默认，长回答不会被掐断）。需要兜底（防跑飞的流长期占住账号）时设一个较大的值，范围 30-86400。">
                      <span style={{ borderBottom: '1px dashed #bfbfbf' }}>流式总时长</span>
                    </Tooltip>
                  )}
                >
                  <InputNumber min={0} max={86400} style={{ width: 150 }} addonAfter="秒" />
                </Form.Item>
                <Form.Item
                  name="streamIdle"
                  label={(
                    <Tooltip title="流式请求两次数据之间的最大间隔。上游持续产出时永不触发；卡住不发数据时据此尽快失败。0 = 关闭检查（不推荐）。范围 10-3600。">
                      <span style={{ borderBottom: '1px dashed #bfbfbf' }}>流式空闲</span>
                    </Tooltip>
                  )}
                >
                  <InputNumber min={0} max={3600} style={{ width: 130 }} addonAfter="秒" />
                </Form.Item>
                <Button type="primary" htmlType="submit" disabled={configSaving || !configReady}>保存超时</Button>
              </DraftForm>
            </Card>
          )}
          {config.max_request_body && (
            <Card title="请求体大小限制">
              <Paragraph type="secondary" style={{ margin: '0 0 12px' }}>
                /v1/chat/completions 与 /v1/responses 请求体的最大体积（含 Base64 图片）。
                保存后即时生效（同时写回 config.json，重启不丢）。调大前先确认服务器内存：
                请求体会完整读进内存再解析。带多张 Base64 图片的请求建议 16-32。
              </Paragraph>
              <DraftForm
                layout="inline"
                onFinish={values => saveMaxRequestBody(Number(values.mb) || 8)}
                initialValues={{ mb: config.max_request_body?.mb ?? 8 }}
              >
                <Form.Item
                  name="mb"
                  label={(
                    <Tooltip title="请求体上限，单位 MB。范围 1-128，默认 8。超限请求返回 413 request_too_large。">
                      <span style={{ borderBottom: '1px dashed #bfbfbf' }}>上限</span>
                    </Tooltip>
                  )}
                >
                  <InputNumber
                    min={config.max_request_body?.min_mb ?? 1}
                    max={config.max_request_body?.max_mb ?? 128}
                    style={{ width: 150 }}
                    addonAfter="MB"
                  />
                </Form.Item>
                <Button type="primary" htmlType="submit" disabled={configSaving || !configReady}>保存限制</Button>
              </DraftForm>
            </Card>
          )}
          {config.response_history && (
            <Card title="Responses 会话历史存储">
              <Paragraph type="secondary" style={{ margin: '0 0 12px' }}>
                用于 previous_response_id 接续对话。闲置过期时间、历史条数和总容量同时生效，超限时按会话最后活跃时间（LRU）整段淘汰。
                单条历史上限独立控制每轮记录的大小，超限记录不保存。
                成功保存新一轮后刷新整段会话的闲置期限；请求失败不续期。保存设置后即时生效，正在处理请求的会话会暂时保护，结束后再清理。
                容量按压缩前的 JSON 字节数计算（1 MB = 1,000,000 字节），不包含存储引擎和程序自身的额外开销。
                当前存储：{{ postgres: 'PostgreSQL', sqlite: '本地 SQLite', redis: 'Redis', memory: '内存' }[config.response_history_storage] || '未知'}。
                正文落库后，内存只缓存索引；文字采用无损压缩，图片按原始字节去重，闲置 15 分钟后后台尝试更高强度压缩。
              </Paragraph>
              <DraftForm
                layout="inline"
                style={{ rowGap: 12 }}
                initialValues={config.response_history}
                onFinish={saveResponseHistory}
              >
                <Form.Item name="ttl_seconds" label="闲置过期时间" rules={[{ required: true, message: '请输入闲置秒数' }]}>
                  <InputNumber min={1} max={3153600000} precision={0} style={{ width: 170 }} addonAfter="秒" />
                </Form.Item>
                <Form.Item name="max_entries" label="最大条数" rules={[{ required: true, message: '请输入最大条数' }]}>
                  <InputNumber min={1} max={1000000000} precision={0} style={{ width: 180 }} addonAfter="条" />
                </Form.Item>
                <Form.Item name="max_storage_mb" label="总存储上限" rules={[{ required: true, message: '请输入总容量' }]}>
                  <InputNumber min={1} max={1000000000} precision={0} style={{ width: 180 }} addonAfter="MB" />
                </Form.Item>
                <Form.Item name="max_entry_mb" label="单条历史上限" rules={[{ required: true, message: '请输入单条历史容量' }]}>
                  <InputNumber min={1} max={1000000000} precision={0} style={{ width: 180 }} addonAfter="MB" />
                </Form.Item>
                <Button type="primary" htmlType="submit" disabled={configSaving || !configReady}>保存会话历史设置</Button>
              </DraftForm>
              <Paragraph type="secondary" style={{ margin: '12px 0 0' }}>
                一条记录对应一轮响应及其新增输入，单条上限默认 32 MB；同一根响应的所有分支一起保留或淘汰。单条上限与总存储上限分别生效。单个会话超过总容量或条数上限时，拒绝保存本轮并保留原历史，返回 history_stored=false；客户端需携带完整历史重试。
              </Paragraph>
            </Card>
          )}
          {config.request_log_retention && (
            <Card title="请求日志保留策略">
              <Paragraph type="secondary" style={{ margin: '0 0 12px' }}>
                两个条件**同时**生效，任一命中即删除（超过天数的旧行、超过条数的旧行）。
                保存后即时生效（下一次修剪按新值执行）。0 = 该条件不限。
                仪表盘时间窗统计基于这张表——保留量应大于日常统计窗口的请求量。
              </Paragraph>
              <DraftForm
                layout="inline"
                onFinish={values => saveRequestLogRetention({
                  days: Number(values.days) || 0,
                  rows: Number(values.rows) || 0,
                })}
                initialValues={{
                  days: config.request_log_retention?.days ?? 0,
                  rows: config.request_log_retention?.rows ?? 10000,
                }}
              >
                <Form.Item
                  name="days"
                  label={(
                    <Tooltip title="保留最近 N 天的请求日志（0 = 不限时间，仅按条数）。范围 0-3650。">
                      <span style={{ borderBottom: '1px dashed #bfbfbf' }}>保留天数</span>
                    </Tooltip>
                  )}
                >
                  <InputNumber min={0} max={3650} style={{ width: 140 }} addonAfter="天" />
                </Form.Item>
                <Form.Item
                  name="rows"
                  label={(
                    <Tooltip title="最多保留的日志条数（0 = 不限条数，仅按时间）。范围 0-1000000。旧默认 1 万条。">
                      <span style={{ borderBottom: '1px dashed #bfbfbf' }}>最大条数</span>
                    </Tooltip>
                  )}
                >
                  <InputNumber min={0} max={1000000} style={{ width: 170 }} addonAfter="条" />
                </Form.Item>
                <Button type="primary" htmlType="submit" disabled={configSaving || !configReady}>保存策略</Button>
              </DraftForm>
            </Card>
          )}
        </Space>
  );
}
