import { useCallback, useEffect, useRef, useState } from 'react';
import { APIRequestError } from '../../core/types';
import { useAuth } from '../auth/AuthContext';

/**
 * What a page about one object reads when it opens. Only the answer to the latest request
 * is kept, so a slow first answer cannot overwrite a later one.
 */
export function useLoad<T>(fetch: () => Promise<T>, failed: string, deps: unknown[]): {
  data: T | null;
  setData: (next: T | null) => void;
  error: string;
  setError: (next: string) => void;
  loading: boolean;
  reload: () => Promise<T | null>;
} {
  const [data, setData] = useState<T | null>(null);
  const [error, setError] = useState('');
  const [loading, setLoading] = useState(true);
  const seq = useRef(0);
  const reload = useCallback(async (): Promise<T | null> => {
    const mine = ++seq.current;
    setLoading(true);
    setError('');
    try {
      const got = await fetch();
      if (mine !== seq.current) return null;
      setData(got);
      return got;
    } catch (err) {
      if (mine !== seq.current) return null;
      setError(err instanceof APIRequestError ? err.message : failed);
      return null;
    } finally {
      if (mine === seq.current) setLoading(false);
    }
  }, deps);
  useEffect(() => {
    void reload();
  }, [reload]);
  return { data, setData, error, setError, loading, reload };
}

/** A page about one object belongs to the space it was opened in: switching space leaves it for the list. */
export function useLeaveOnSpaceChange(navigate: (subpath: string, replace?: boolean) => void, listPath: string): void {
  const { workspaceEpoch } = useAuth();
  const opened = useRef(workspaceEpoch);
  useEffect(() => {
    if (opened.current !== workspaceEpoch) navigate(listPath, true);
  }, [workspaceEpoch, navigate, listPath]);
}
