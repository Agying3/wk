// A list response contains display-only secrets. Omit an unchanged URL rather
// than sending a masked value back as a replacement credential.
export function subscriptionUpdate(values, original) {
  const update = { ...values };
  if (update.url === original.url) delete update.url;
  return update;
}

export const growthRecoveryError = body => typeof body?.recovery_error === 'string' ? body.recovery_error : '';

export function createProxyJobTracker() {
  const observed = new Set(), notified = new Set();
  return {
    read(jobs, optimistic, starting, now = Date.now()) {
      const running = {}, completed = [];
      for (const job of jobs) {
        if (job.state === 'running' && !notified.has(job.id)) {
          observed.add(job.id);
          running[job.kind] = job;
          delete optimistic[job.id];
        } else if (['done', 'error'].includes(job.state)) {
          if (!notified.has(job.id) && (observed.has(job.id) || optimistic[job.id])) {
            notified.add(job.id);
            completed.push(job);
          }
          observed.delete(job.id);
          delete optimistic[job.id];
        }
      }
      for (const [id, info] of Object.entries(optimistic)) {
        if (now - info.at > 30000) delete optimistic[id];
        else if (!running[info.kind]) running[info.kind] = { kind: info.kind, state: 'running' };
      }
      for (const kind of Object.keys(starting)) {
        if (!running[kind]) running[kind] = { kind, state: 'running' };
      }
      return { running, completed };
    },
  };
}

// Used by component queries: cancelled or superseded requests cannot publish
// data, errors, or a loading=false transition for a different selection.
export function createLatestQuery(receive) {
  let revision = 0, controller;
  return {
    cancel() { revision++; controller?.abort(); },
    async load(key, request) {
      const current = ++revision;
      controller?.abort();
      const active = new AbortController(); controller = active;
      receive({ key, data: null, loading: true, error: '' });
      try {
        const data = await request(active.signal);
        if (current === revision && !active.signal.aborted) receive({ key, data, loading: false, error: '' });
      } catch (error) {
        if (current === revision && !active.signal.aborted) receive({ key, data: null, loading: false, error: error.message || '读取失败' });
      }
    },
  };
}

export function createScheduleDraft() {
  const dirty = new Set();
  return {
    changed(values) { Object.keys(values).forEach(key => dirty.add(key)); },
    sync(config) {
      const values = { checkin: (config.checkin_hours || []).join(','), keepalive: (config.keepalive_hours || []).join(','),
        travel: (config.travel_hours || []).join(','), activity: (config.activity_hours || []).join(',') };
      return Object.fromEntries(Object.entries(values).filter(([key]) => !dirty.has(key)));
    },
    saved(submitted, current) {
      for (const key of Object.keys(submitted)) {
        if (current[key] === submitted[key]) dirty.delete(key);
      }
    },
  };
}
