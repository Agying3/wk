export const resourcePaths = { status: '/status', models: '/admin/models', config: '/admin/config', accounts: '/admin/accounts', groups: '/admin/groups', options: '/admin/playground/options' };

export function resourcesForMutation(path, options = {}, configSnapshot = null) {
  const pathname = String(path).split('?')[0];
  if (pathname === '/admin/config') {
    let patch; try { patch = JSON.parse(options.body); } catch { return ['config', 'status', 'models', 'options']; }
    if (!patch || typeof patch !== 'object') return ['config', 'status', 'models', 'options'];
    const current = { ...(configSnapshot || {}), ...(configSnapshot?.schedule || {}) };
    const routing = ['schedule', 'checkin_hours', 'keepalive_hours', 'travel_hours', 'activity_hours', 'checkin_enabled', 'keepalive_enabled', 'travel_enabled', 'activity_enabled', 'autoenroll_growth_tasks', 'autoenroll', 'upstream', 'region']
      .some(key => Object.hasOwn(patch, key) && JSON.stringify(patch[key]) !== JSON.stringify(current[key]));
    return routing ? ['config', 'status', 'models', 'options'] : ['config'];
  }
  if (/^\/admin\/(?:accounts?|providers|groups|keys|collection|credits|checkin|keepalive|growth|codearts|raccoon|reqproxy)(?:\/|$)/.test(pathname)) {
    let patch; try { patch = JSON.parse(options.body); } catch { /* Conservative for multipart and old endpoints. */ }
    const keys = Object.keys(patch || {});
    const labelOnly = keys.length > 0 && keys.every(key => ['label', 'nickname', 'policy_revision', 'label_revision'].includes(key));
    return labelOnly ? ['accounts', 'status', 'options'] : ['accounts', 'groups', 'status', 'models', 'options'];
  }
  return [];
}

// One store per in-memory identity. Resources deduplicate independently, and
// invalidation supersedes an in-flight snapshot rather than accepting stale data.
export function createConsoleResources(api) {
  const entries = new Map(), listeners = new Set();
  let disposed = false;
  const entry = key => {
    if (!entries.has(key)) entries.set(key, { data: null, error: null, loading: false, stale: true, revision: 0, version: 0 });
    return entries.get(key);
  };
  const emit = () => listeners.forEach(listener => listener());
  const store = {
    get: entry,
    subscribe(listener) { listeners.add(listener); return () => listeners.delete(listener); },
    async load(key, { force = false } = {}) {
      if (disposed) return;
      const current = entry(key);
      if (current.promise && !force) return current.promise;
      if (!current.stale && !force) return current.data;
      const revision = ++current.revision;
      current.controller?.abort();
      const controller = new AbortController(); current.controller = controller;
      current.loading = true; current.error = null;
      const promise = Promise.resolve().then(() => api(resourcePaths[key], { signal: controller.signal, cache: 'no-store' })).then(data => {
        if (!disposed && !controller.signal.aborted && revision === current.revision) {
          current.data = data; current.stale = false; current.version++;
        }
        return data;
      }).catch(error => {
        if (!disposed && !controller.signal.aborted && revision === current.revision) { current.error = error; current.stale = true; }
        // Query failures belong to their own resource; never reject a sibling.
      }).finally(() => {
        if (revision === current.revision) { current.loading = false; current.promise = null; emit(); }
      });
      current.promise = promise; emit();
      return promise;
    },
    invalidate(keys) {
      for (const key of new Set(keys)) { const value = entry(key); value.stale = true; value.error = null; value.revision++; value.controller?.abort(); value.promise = null; value.loading = false; }
      emit();
    },
    cancel(keys) {
      for (const key of keys) { const value = entry(key); value.revision++; value.controller?.abort(); value.promise = null; value.loading = false; }
    },
    dispose() { disposed = true; store.cancel([...entries.keys()]); entries.clear(); listeners.clear(); },
  };
  return store;
}

export const pageResources = section => [...new Set(['status', ...({ dashboard: [], models: ['models'], playground: ['models'], requests: ['models'], accounts: ['config'], 'auto-enroll': ['config'], settings: ['config'] }[section] || [])])];
export const pageRefreshResources = section => [...pageResources(section), ...({ pool: ['accounts', 'groups'], playground: ['options'] }[section] || [])];

// A submitted job may have returned before it changed any snapshot. Completion
// is a distinct invalidation boundary, even if an earlier read was successful.
export async function refreshCompletedAccountJob(store) {
  const keys = ['accounts', 'groups', 'status', 'models', 'options'];
  store.invalidate(keys);
  await Promise.all(keys.map(key => store.load(key)));
}
