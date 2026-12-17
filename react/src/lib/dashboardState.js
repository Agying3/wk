import { buildRequestQuery, hasRequestSummary, statisticsFromSummary } from './requestStatistics.js';
import { loadDashboardData } from './dashboardLoad.js';

export function createDashboardLoader(receive, onUnauthorized) {
  let revision = 0, controller;
  return {
    cancel() { revision++; controller?.abort(); },
    async load(api, windowKey, { requestsOnly = false } = {}) {
      const current = ++revision;
      controller?.abort(); controller = new AbortController();
      const active = controller;
      const range = buildRequestQuery({ windowKey }, { limit: 200 });
      receive({ dashboardScope: windowKey, dashboardLoading: true, dashboardSummary: null, requestLogs: [], dashboardError: null, dashboardUntil: null });
      try {
        const query = `/requests?${range.query}`;
        const [, , requests] = requestsOnly ? [null, null, await api(query, { signal: active.signal })]
          : await loadDashboardData(api, query, active.signal);
        if (current !== revision || active.signal.aborted) return;
        const summary = hasRequestSummary(requests.summary) ? requests.summary : null;
        receive({ dashboardScope: windowKey, dashboardLoading: false, dashboardSummary: summary,
          requestLogs: requests.data || [], dashboardError: summary ? null : requests.summaryError?.message || '当前服务未提供该窗口的汇总，统计暂不可用。',
          dashboardUntil: summary ? range.until : null,
          sample: summary ? { at: Date.now(), cacheRate: statisticsFromSummary(summary).cacheRate, cacheScope: windowKey,
            avgTTFB: statisticsFromSummary(summary).avgTtfb > 0 ? statisticsFromSummary(summary).avgTtfb : null } : null });
        if (requests.summaryError?.status === 401) onUnauthorized?.();
      } catch (error) {
        if (current !== revision || active.signal.aborted || error.name === 'AbortError') return;
        receive({ dashboardScope: windowKey, dashboardLoading: false, dashboardSummary: null, requestLogs: [], dashboardError: error.message || '统计加载失败，请刷新重试。', dashboardUntil: null });
        if (error.status === 401) onUnauthorized?.();
      }
    },
  };
}

export function dashboardView({ dashboardScope, dashboardWindow, dashboardError, dashboardSummary, metricSamples = [], requestLogs = [], data = {} }) {
  const summaryForWindow = dashboardScope === dashboardWindow && !dashboardError ? dashboardSummary : null;
  const windowStats = statisticsFromSummary(summaryForWindow);
  const windowLabel = { '1h': '（近 1 小时）', '6h': '（近 6 小时）', '24h': '（近 24 小时）', '7d': '（近 7 天）', '30d': '（近 30 天）' }[dashboardWindow] || '';
  const source = summaryForWindow || {};
  const statCards = [
    ['请求总数' + windowLabel, source.requests, '#7aa2ff'], ['成功请求', source.successes, '#52c41a'], ['失败请求', source.failures, '#ff7875'],
    ['输入 token', source.input_tokens, '#69c0ff'], ['输出 token', source.output_tokens, '#b37feb'], ['总 token', source.total_tokens, '#9254de'],
    ['缓存读取', source.cache_read_tokens, '#36cfc9'], ['未命中 / 创建输入', source.cache_write_tokens, '#13c2c2'], ['工具调用', source.tool_calls, '#ffc53d'],
    ['已知积分消耗', windowStats?.credits, '#fa8c16', value => Number(value || 0).toFixed(4)],
    ['剩余总余额', (data.accounts || []).reduce((sum, account) => sum + Number(account.credits || 0), 0), '#1677ff', value => Number(value || 0).toFixed(4)],
  ];
  return { summaryForWindow, windowStats, windowLabel, windowSamples: metricSamples.filter(sample => sample.cacheScope === dashboardWindow),
    dashboardLogs: dashboardScope === dashboardWindow ? requestLogs : [], statCards };
}
