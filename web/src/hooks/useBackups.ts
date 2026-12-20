import { useCallback, useEffect, useState } from 'react';
import { fetchBackups } from '../api';
import type { BackupOverview } from '../types';
import { useInterval } from './useInterval';

// useBackups keeps the backup overview fresh: the sidebar counts from it on
// every page, so it is read everywhere, and faster while a job is running.
export function useBackups() {
  const [overview, setOverview] = useState<BackupOverview | null>(null);
  const [error, setError] = useState<string | null>(null);

  const refresh = useCallback(async () => {
    try {
      setOverview(await fetchBackups());
      setError(null);
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    }
  }, []);

  useEffect(() => {
    void refresh();
  }, [refresh]);

  const running = overview?.jobs.some(j => j.state === 'running') ?? false;
  useInterval(refresh, running ? 3000 : 15000);

  return { overview, error, refresh };
}
