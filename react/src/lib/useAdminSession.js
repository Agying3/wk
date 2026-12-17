import { useCallback, useEffect, useRef, useState } from 'react';
import { clearLegacyCredentials, createAdminSession, unlockAdmin } from './adminSession.js';

clearLegacyCredentials();

export function useAdminSession() {
  const [locked, setLocked] = useState(false), [draft, setDraft] = useState(''), [unlocking, setUnlocking] = useState(false);
  const [receipt, setReceipt] = useState(null), [generation, setGeneration] = useState(0);
  const active = useRef(null), unlockAttempt = useRef(null), lockRef = useRef(null);
  const create = key => createAdminSession(key, { onUnauthorized: () => lockRef.current(), onReceipt: setReceipt });
  const [session, setSession] = useState(() => { const next = create(''); active.current = next; return next; });
  const lock = useCallback(() => {
    active.current?.dispose();
    unlockAttempt.current?.abort(); unlockAttempt.current = null;
    setUnlocking(false); setLocked(true); setDraft(''); setReceipt(null);
  }, []);
  lockRef.current = lock;
  const unlock = useCallback(async () => {
    if (unlockAttempt.current) return false;
    const controller = new AbortController(); unlockAttempt.current = controller; setUnlocking(true);
    try {
      const key = await unlockAdmin(draft, globalThis.fetch, controller.signal);
      if (unlockAttempt.current !== controller) return false;
      active.current?.dispose();
      const next = create(key); active.current = next; setSession(next);
      setGeneration(value => value + 1); setLocked(false); setDraft(''); setReceipt(null);
      return true;
    } finally {
      if (unlockAttempt.current === controller) { unlockAttempt.current = null; setUnlocking(false); }
    }
  }, [draft]);
  // Verify the initial cookie through the existing admin read once. Subsequent
  // polls remain scoped to the active page's resources. Old 404s stay optional.
  useEffect(() => { void session.resources.load('config'); }, [session]);
  useEffect(() => () => { active.current?.dispose(); unlockAttempt.current?.abort(); }, []);
  return { ...session, locked, draft, setDraft, unlocking, unlock, lock, receipt, dismissReceipt: () => setReceipt(null), generation };
}
