import { useCallback, useEffect, useMemo, useState } from 'react';
import { createDashboardLoader } from './dashboardState.js';

export function useDashboard(api, windowKey, enabled, sessionSignal) {
  const [snapshot, setSnapshot] = useState(null), [samples, setSamples] = useState([]);
  useEffect(() => { setSnapshot(null); setSamples([]); }, [api]);
  useEffect(() => {
    const clear = () => { setSnapshot(null); setSamples([]); };
    sessionSignal?.addEventListener('abort', clear, { once: true });
    return () => sessionSignal?.removeEventListener('abort', clear);
  }, [sessionSignal]);
  const loader = useMemo(() => createDashboardLoader(result => {
    setSnapshot({ api, result });
    if (result.sample) setSamples(current => [...current, { ...result.sample, api }].slice(-24));
  }), [api]);
  const refresh = useCallback(() => enabled ? loader.load(api, windowKey, { requestsOnly: true }) : undefined, [loader, api, windowKey, enabled]);
  useEffect(() => {
    if (!enabled) return undefined;
    void refresh(); const timer = setInterval(refresh, 30000);
    return () => { clearInterval(timer); loader.cancel(); };
  }, [refresh, loader, enabled]);
  const result = enabled && snapshot?.api === api && snapshot.result.dashboardScope === windowKey ? snapshot.result : {};
  return { requestLogs: [], dashboardSummary: null, dashboardError: null, dashboardScope: windowKey, dashboardUntil: null, dashboardLoading: enabled,
    ...result, metricSamples: samples.filter(sample => sample.api === api), refresh };
}
