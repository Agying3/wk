import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { createLatestRequestLoader, requestFilterKey } from './requestStatistics.js';

// The API function is an opaque identity scope, never a key containing a token.
// Do not share results across clients, locked sessions or unmounted pages.
export function useRequestLogs(api, filters, { enabled = true, onUnauthorized } = {}) {
  const [snapshot, setSnapshot] = useState(null);
  const unauthorizedRef = useRef(onUnauthorized);
  unauthorizedRef.current = onUnauthorized;
  const contextRef = useRef(null);
  contextRef.current = { api, enabled, filterKey: requestFilterKey(filters) };
  const loader = useMemo(() => createLatestRequestLoader(
    result => {
      const current = contextRef.current;
      if (current.enabled && current.api === api && current.filterKey === result.filterKey) setSnapshot({ api, result });
    },
    (_error, range) => {
      const current = contextRef.current;
      if (current.enabled && current.api === api && current.filterKey === range.filterKey) unauthorizedRef.current?.();
    },
  ), [api]);
  const load = useCallback(() => {
    if (enabled) return loader.load(api, filters);
  }, [api, enabled, filters, loader]);
  useEffect(() => {
    if (enabled) load();
    else setSnapshot(null);
    return () => loader.cancel();
  }, [enabled, load, loader]);

  const current = enabled && snapshot?.api === api
    && snapshot.result.filterKey === requestFilterKey(filters);
  const result = current ? snapshot.result : null;
  return { result, load, logs: result?.logs || [], summary: result?.summary || null,
    error: result?.error || null, loading: enabled && (!current || result.loading) };
}
