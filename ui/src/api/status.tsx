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

export function ApiStatusProvider({ children }: { children: ReactNode }) {
  const [reachability, setReachability] = useState<Reachability>('checking');
  const [health, setHealth] = useState<HealthStatus | null>(null);
  const [healthOk, setHealthOk] = useState(false);
  const [nextRetryAt, setNextRetryAt] = useState<number | null>(null);
  const [retrying, setRetrying] = useState(false);

  const timer = useRef<number | undefined>(undefined);
  const backoff = useRef(RETRY_MIN_MS);
  const down = useRef(false);
  const inFlight = useRef(false);
  const check = useRef<() => void>(() => {});

  const schedule = useCallback((ms: number) => {
    window.clearTimeout(timer.current);
    setNextRetryAt(down.current ? Date.now() + ms : null);
    timer.current = window.setTimeout(() => check.current(), ms);
  }, []);

  const markDown = useCallback(() => {
    if (down.current) return;
    down.current = true;
    backoff.current = RETRY_MIN_MS;
    setReachability('down');
    setHealthOk(false);
    schedule(backoff.current);
  }, [schedule]);

  const markUp = useCallback(() => {
    if (!down.current) {
      setReachability((r) => (r === 'checking' ? 'up' : r));
      return;
    }
    down.current = false;
    backoff.current = RETRY_MIN_MS;
    setReachability('up');
    setNextRetryAt(null);
    schedule(UP_POLL_MS);
  }, [schedule]);

  check.current = () => {
    if (inFlight.current) return;
    inFlight.current = true;
    const wasDown = down.current;
    setRetrying(wasDown);
    api.health().then(
      (h) => {
        setHealth(h);
        setHealthOk(true);
        markUp();
        schedule(UP_POLL_MS);
      },
      (e) => {
        if (isUnreachable(e)) {
          markDown();
          if (wasDown) {
            backoff.current = Math.min(backoff.current * 2, RETRY_MAX_MS);
            schedule(backoff.current);
          }
          return;
        }
        setHealthOk(false);
        markUp();
        schedule(UP_POLL_MS);
      },
    ).finally(() => {
      inFlight.current = false;
      setRetrying(false);
    });
  };

  useEffect(() => {
    const off = onReachability((reachable) => (reachable ? markUp() : markDown()));
    check.current();
    return () => {
      off();
      window.clearTimeout(timer.current);
    };
  }, [markUp, markDown]);

  const retryNow = useCallback(() => {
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
