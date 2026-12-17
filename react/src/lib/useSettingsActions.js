import { useEffect, useRef, useState } from 'react';
import { App, Form } from 'antd';
import { mergeSavedConfig } from './autoEnroll.js';
import { requireCompleteBusiness } from './managementReceipt.js';
import { settingsSaveMessage } from './settingsState.js';
import { createScheduleDraft } from './consoleState.js';
const parseHours = value => String(value || '').split(',').map(item => item.trim()).filter(Boolean).map(Number);
export function useSettingsActions({ api, config, configReady = true, setConfig, refresh }) {
  const { message } = App.useApp();
  const [form] = Form.useForm();
  const scheduleDraft = useRef(null);
  if (!scheduleDraft.current) scheduleDraft.current = createScheduleDraft();
  const [creditRefreshing, setCreditRefreshing] = useState(false), [checkinRunning, setCheckinRunning] = useState(false);
  const creditBusy = useRef(false), checkinBusy = useRef(false), configBusy = useRef(false);
  const configReadyRef = useRef(configReady);
  configReadyRef.current = configReady;
  const [configSaving, setConfigSaving] = useState(false);
  const configApi = async (url, options) => {
    if (!configReadyRef.current) throw new Error('请先读取当前配置后再保存。');
    if (configBusy.current) throw new Error('已有配置正在保存，请等待当前回执。');
    configBusy.current = true; setConfigSaving(true);
    try { return requireCompleteBusiness(await api(url, options)); }
    finally { configBusy.current = false; setConfigSaving(false); }
  };
  useEffect(() => { scheduleDraft.current = createScheduleDraft(); form.resetFields(); }, [api, form]);
  useEffect(() => { form.setFieldsValue(scheduleDraft.current.sync(config)); }, [config, form]);
  const saveConfig = async values => {
    try {
      const nextConfig = {
        checkin_hours: parseHours(values.checkin),
        keepalive_hours: parseHours(values.keepalive),
      };
      const invalid = Object.values(nextConfig).some(hours => (
        !hours.length || hours.some(hour => !Number.isInteger(hour) || hour < 0 || hour > 23)
      ));
      if (invalid) {
        message.error('每项至少填写一个 0-23 的整数小时');
        return null;
      }
      // 新排程字段（可选填写）：空值不上送，保留 config.json 现值（增量补丁语义）。
      if (values.travel !== undefined && String(values.travel || '').trim()) nextConfig.travel_hours = parseHours(values.travel);
      if (values.activity !== undefined && String(values.activity || '').trim()) nextConfig.activity_hours = parseHours(values.activity);
      for (const key of ['travel_hours', 'activity_hours']) {
        if (nextConfig[key] && (nextConfig[key].some(hour => !Number.isInteger(hour) || hour < 0 || hour > 23))) {
          message.error('小时必须在 0-23 之间');
          return null;
        }
      }
      // 排程开关（checkbox 不勾 = 不上送，保留现值；勾选状态由 Switch 单独保存）。
      const result = await configApi('/admin/config', {
        method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(nextConfig),
      });
      scheduleDraft.current.saved(values, form.getFieldsValue());
      setConfig(current => ({ ...current, ...(result.schedule || nextConfig) }));
      message.success(settingsSaveMessage(result));
      return result;
    } catch (error) {
      message.error(error.message);
      return null;
    }
  };

  // saveScheduleToggle 保存单个排程开关（即时生效）。
  const saveScheduleToggle = async (key, checked) => {
    try {
      const body = {
        checkin_hours: config.checkin_hours || [9],
        keepalive_hours: config.keepalive_hours || [22],
        [key]: checked,
      };
      const result = await configApi('/admin/config', {
        method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body),
      });
      setConfig(current => ({ ...current, ...(result.schedule || { [key]: checked }) }));
      message.success(settingsSaveMessage(result, '排程开关'));
      return result;
    } catch (error) {
      message.error(error.message);
      return null;
    }
  };

  // saveFeatures 保存特性开关：即时生效（后端同时落盘 config.json 并推给
  // 运行时组件，无需重启）。schedule 字段是必填校验项，这里回传当前值。
  const saveFeatures = async features => {
    try {
      const result = await configApi('/admin/config', {
        method: 'POST', headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          checkin_hours: config.checkin_hours || [9],
          keepalive_hours: config.keepalive_hours || [22],
          features,
        }),
      });
      setConfig(current => ({ ...current, features: { ...(current.features || {}), ...features } }));
      message.success(settingsSaveMessage(result, '特性开关'));
      return result;
    } catch (error) {
      message.error(error.message);
      return null;
    }
  };

  // saveBilling 保存积分估算费率：即时生效。留空视为 0（不估算）。
  const saveBilling = async billing => {
    try {
      const result = await configApi('/admin/config', {
        method: 'POST', headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          checkin_hours: config.checkin_hours || [9],
          keepalive_hours: config.keepalive_hours || [22],
          billing,
        }),
      });
      setConfig(current => ({ ...current, billing: { ...(current.billing || {}), ...billing } }));
      message.success(settingsSaveMessage(result, '费率'));
      return result;
    } catch (error) {
      message.error(error.message);
      return null;
    }
  };

  // saveUpstreamTimeouts 保存上游超时（秒）：即时生效（已在途请求不受影响）。
  const saveUpstreamTimeouts = async upstream => {
    try {
      const result = await configApi('/admin/config', {
        method: 'POST', headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          checkin_hours: config.checkin_hours || [9],
          keepalive_hours: config.keepalive_hours || [22],
          upstream,
        }),
      });
      setConfig(current => ({ ...current, upstream: { ...(current.upstream || {}), ...upstream } }));
      message.success(settingsSaveMessage(result, '上游超时'));
      return result;
    } catch (error) {
      message.error(error.message);
      return null;
    }
  };

  // saveHaozhuma 豪猪设置的通用保存（自动加号页）：patch 只含显式要改的
  // haozhuma 子字段（指针语义，后端增量合并）。即时生效（新取号立刻用新
  // 项目/对接码；在途号码按旧值收尾）。schedule 是必填校验项，回传当前值。
  const saveHaozhuma = async patch => {
    try {
      const result = await configApi('/admin/config', {
        method: 'POST', headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          checkin_hours: config.checkin_hours || [9],
          keepalive_hours: config.keepalive_hours || [22],
          sms: { haozhuma: patch },
        }),
      });
      // 只接收服务端脱敏后的配置，禁止把凭据草稿放进全局状态。
      const saved = await api('/admin/config');
      setConfig(current => mergeSavedConfig(current, saved));
      return result;
    } catch (error) {
      message.error(error.message);
      return null;
    }
  };

  // saveAutoEnroll 自动加号任务控制参数（高级设置抽屉）：余额阈值/熔断/
  // 尝试间隔。保存即时生效（下一个 worker 循环按新值判定）。
  const saveAutoEnroll = async patch => {
    try {
      const result = await configApi('/admin/config', {
        method: 'POST', headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          checkin_hours: config.checkin_hours || [9],
          keepalive_hours: config.keepalive_hours || [22],
          autoenroll: patch,
        }),
      });
      setConfig(current => ({ ...current, autoenroll: { ...(current.autoenroll || {}), ...patch } }));
      return result;
    } catch (error) {
      message.error(error.message);
      return null;
    }
  };

  // saveHaozhumaSid 旧入口保留（兼容页内其他引用）：走泛化版。
  const saveHaozhumaSid = async sid => saveHaozhuma({ sid });

  // Keep the combined SMS/limits patch in one guarded write. In particular,
  // let CAS conflicts and ambiguous receipts reach the drawer unchanged.
  const saveAdvancedSettings = patch => configApi('/admin/config', {
    method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(patch),
  });

  // saveRequestLogRetention 保存请求日志保留策略（天数 + 条数双条件）：
  // 即时生效（下一次修剪按新值执行）。0 = 对应条件不限。
  const saveRequestLogRetention = async retention => {
    try {
      const result = await configApi('/admin/config', {
        method: 'POST', headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          checkin_hours: config.checkin_hours || [9],
          keepalive_hours: config.keepalive_hours || [22],
          request_log_retention: retention,
        }),
      });
      setConfig(current => ({ ...current, request_log_retention: retention }));
      message.success(settingsSaveMessage(result, '保留策略'));
      return result;
    } catch (error) {
      message.error(error.message);
      return null;
    }
  };

  // saveMaxRequestBody 保存请求体大小上限（MB）：即时生效（下一条
  // chat/responses 请求按新上限判定，已在途请求不受影响）。
  const saveMaxRequestBody = async mb => {
    try {
      const result = await configApi('/admin/config', {
        method: 'POST', headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          checkin_hours: config.checkin_hours || [9],
          keepalive_hours: config.keepalive_hours || [22],
          max_request_body: { mb },
        }),
      });
      setConfig(current => ({
        ...current,
        max_request_body: { ...(current.max_request_body || {}), mb },
      }));
      message.success(settingsSaveMessage(result, '请求体大小限制'));
      return result;
    } catch (error) {
      message.error(error.message);
      return null;
    }
  };

  const saveResponseHistory = async responseHistory => {
    try {
      const result = await configApi('/admin/config', {
        method: 'POST', headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          checkin_hours: config.checkin_hours || [9],
          keepalive_hours: config.keepalive_hours || [22],
          response_history: responseHistory,
        }),
      });
      setConfig(current => ({ ...current, response_history: result.updated?.response_history || responseHistory }));
      if (result.updated?.response_history_remote_pending) {
        message.warning(settingsSaveMessage(result, '会话历史限制') + '；持久层策略更新失败，请恢复存储连接后重新保存');
      } else {
        message.success(settingsSaveMessage(result, '会话历史限制'));
      }
      return result;
    } catch (error) {
      message.error(error.message);
      return null;
    }
  };

  const refreshCredits = async () => {
    if (creditBusy.current) return null; creditBusy.current = true;
    setCreditRefreshing(true);
    try {
      const result = await api('/admin/credits/refresh', { method: 'POST' });
      message.success(result.message || '上游积分刷新已启动');
      window.location.hash = '#/collection';
    } catch (error) {
      message.error(error.message);
    } finally {
      creditBusy.current = false; setCreditRefreshing(false);
    }
  };

  const runCheckinAll = async () => {
    if (checkinBusy.current) return null; checkinBusy.current = true;
    setCheckinRunning(true);
    try {
      const result = await api('/admin/checkin', { method: 'POST' });
      message.success(result.message || '签到任务已启动');
      window.setTimeout(refresh, 2500);
    } catch (error) {
      message.error(error.message);
    } finally {
      checkinBusy.current = false; setCheckinRunning(false);
    }
  };


  return { form, scheduleDraft, creditRefreshing, checkinRunning, configSaving, saveAdvancedSettings, saveConfig, saveScheduleToggle, saveFeatures, saveBilling, saveUpstreamTimeouts, saveHaozhuma, saveAutoEnroll, saveHaozhumaSid, saveRequestLogRetention, saveMaxRequestBody, saveResponseHistory, refreshCredits, runCheckinAll };
}
