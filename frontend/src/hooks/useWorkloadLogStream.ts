import { useCallback, useEffect } from 'react';
import { useLogStore } from '../store/logStore.js';
import { appendCapped, useLiveTail, type LiveTailStatus } from './useLiveTail.js';

/**
 * Tails the selected workload into the log store while enabled. following
 * says whether the view is scrolled to the newest line.
 */
export function useWorkloadLogStream(
  namespace: string | null,
  kind: string | null,
  name: string | null,
  enabled: boolean,
  following: boolean,
): LiveTailStatus {
  const active = enabled && !!namespace && !!kind && !!name;

  useEffect(() => {
    if (active) useLogStore.getState().setMode('live');
  }, [active, namespace, kind, name]);

  const onLines = useCallback(
    (batch: string[]) => useLogStore.setState((s) => ({ lines: appendCapped(s.lines, batch, following) })),
    [following],
  );
  return useLiveTail(namespace, kind ?? '', name ?? '', active, onLines);
}
