import { createContext, useCallback, useEffect, useReducer } from 'react';

export const ConsoleResourcesContext = createContext(null);

export function useConsoleResources(store, keys, enabled = true) {
  const [, rerender] = useReducer(value => value + 1, 0);
  const key = keys.join(',');
  useEffect(() => store.subscribe(rerender), [store]);
  useEffect(() => {
    if (!enabled) return undefined;
    const resources = key.split(',').filter(Boolean);
    const ensure = () => resources.forEach(name => { const value = store.get(name); if (value.stale && !value.loading && !value.error) void store.load(name); });
    const unsubscribe = store.subscribe(ensure);
    ensure();
    const timer = setInterval(() => resources.forEach(name => void store.load(name, { force: true })), 30000);
    return () => { unsubscribe(); clearInterval(timer); store.cancel(resources); };
  }, [store, key, enabled]);
  const refresh = useCallback(() => Promise.all(key.split(',').filter(Boolean).map(name => store.load(name, { force: true }))), [store, key]);
  return { get: name => enabled ? store.get(name) : { data: null, loading: false, error: null, version: 0 }, refresh };
}
