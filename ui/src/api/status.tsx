import { createContext, useCallback, useContext, useEffect, useRef, useState } from 'react';
import type { ReactNode } from 'react';
import { api, isUnreachable, onReachability } from './client';
import type { HealthStatus } from './types';

export type Reachability = 'checking' | 'up' | 'down';

interface ApiStatus {
  reachability: Reachability;
  health: HealthStatus | null;
  healthOk: boolean;
  nextRetryAt: number | null;
  retrying: boolean;
  retryNow: () => void;
}

const ApiStatusContext = createContext<ApiStatus | null>(null);

const UP_POLL_MS = 30_000;
const RETRY_MIN_MS = 2_000;
const RETRY_MAX_MS = 30_000;
const HEALTH_TIMEOUT_MS = 8_000;

export function ApiStatusProvider({ children }: { children: ReactNode }) {
  const [reachability, setReachability] = useState<Reachability>('checking');
  const [health, setHealth] = useState<HealthStatus | null>(null);
  const [healthOk, setHealthOk] = useState(false);
  const [nextRetryAt, setNextRetryAt] = useState<number | null>(null);
  const [retrying, setRetrying] = useState(false);

  const mounted = useRef(false);
  const timer = useRef<number | undefined>(undefined);
  const backoff = useRef(RETRY_MIN_MS);
  const down = useRef(false);
  const inFlight = useRef(false);
  const check = useRef<() => void>(() => {});

  const schedule = useCallback((ms: number) => {
    if (!mounted.current) return;
    window.clearTimeout(timer.current);
    setNextRetryAt(down.current ? Date.now() + ms : null);
    timer.current = window.setTimeout(() => check.current(), ms);
  }, []);

  const enterDown = useCallback(() => {
    if (down.current) return;
    down.current = true;
    backoff.current = RETRY_MIN_MS;
    setReachability('down');
    setHealth(null);
    setHealthOk(false);
    // An in-flight probe reschedules itself on completion.
    if (!inFlight.current) schedule(backoff.current);
  }, [schedule]);

  // Only the health probe clears `down`, so a flapping API doesn't flicker between screens.
  const recover = useCallback(() => {
    down.current = false;
    backoff.current = RETRY_MIN_MS;
    setReachability('up');
    setNextRetryAt(null);
    schedule(UP_POLL_MS);
  }, [schedule]);

  check.current = () => {
    if (!mounted.current || inFlight.current) return;
    inFlight.current = true;
    const wasDown = down.current;
    setRetrying(wasDown);
    api.health(AbortSignal.timeout(HEALTH_TIMEOUT_MS)).then(
      (h) => {
        if (!mounted.current) return;
        setHealth(h);
        setHealthOk(true);
        recover();
      },
      (e) => {
        if (!mounted.current) return;
        if (isUnreachable(e)) {
          enterDown();
          backoff.current = wasDown ? Math.min(backoff.current * 2, RETRY_MAX_MS) : RETRY_MIN_MS;
          schedule(backoff.current);
          return;
        }
        setHealth(null);
        setHealthOk(false);
        recover();
      },
    ).finally(() => {
      inFlight.current = false;
      if (mounted.current) setRetrying(false);
    });
  };

  useEffect(() => {
    mounted.current = true;
    const off = onReachability((reachable) => {
      if (!reachable) {
        if (!down.current) check.current();
      } else if (!down.current) setReachability((r) => (r === 'checking' ? 'up' : r));
    });
    check.current();
    return () => {
      mounted.current = false;
      off();
      window.clearTimeout(timer.current);
    };
  }, [enterDown]);

  const retryNow = useCallback(() => {
    if (inFlight.current) return;
    window.clearTimeout(timer.current);
    check.current();
  }, []);

  return (
    <ApiStatusContext.Provider value={{ reachability, health, healthOk, nextRetryAt, retrying, retryNow }}>
      {children}
    </ApiStatusContext.Provider>
  );
}

export function useApiStatus(): ApiStatus {
  const ctx = useContext(ApiStatusContext);
  if (!ctx) throw new Error('useApiStatus must be used inside ApiStatusProvider');
  return ctx;
}
