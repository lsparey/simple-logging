import { useEffect, useRef, useState } from 'react';
import { logClient } from '../grpc/client.js';

export type LiveTailStatus = 'connecting' | 'live' | 'reconnecting';

/** Lines kept while following the tail; older ones are dropped. */
export const LIVE_TAIL_MAX_LINES = 5000;
/** Lines kept while the user has scrolled up, so what they're reading stays put. */
export const LIVE_TAIL_MAX_LINES_PAUSED = 50_000;

/**
 * How long a stream with no lines must stay open to count as live. Its headers
 * alone don't show that, as the server can still report an error after them.
 */
const SETTLE_MS = 1500;
const MIN_RETRY_MS = 1000;
const MAX_RETRY_MS = 30_000;

/** Appends batch to lines, dropping the oldest beyond the limit. */
export function appendCapped(lines: string[], batch: string[], following: boolean): string[] {
  const max = following ? LIVE_TAIL_MAX_LINES : LIVE_TAIL_MAX_LINES_PAUSED;
  const next = lines.concat(batch);
  return next.length > max ? next.slice(-max) : next;
}

/** The line shown in the log where the tail was interrupted. */
export function gapLine(from: Date, to: Date): string {
  return `${to.toISOString()} --- live tail reconnected; lines since ${from.toISOString()} may be missing here (turn Live off to load them) ---`;
}

/**
 * Tails a workload, or every pod in the namespace if kind and name are empty,
 * while enabled. Lines go to onLines in batches. If the stream ends for any
 * reason it is reopened, backing off from 1s to 30s.
 */
export function useLiveTail(
  namespace: string | null,
  kind: string,
  name: string,
  enabled: boolean,
  onLines: (lines: string[]) => void,
): LiveTailStatus {
  const [status, setStatus] = useState<LiveTailStatus>('connecting');
  const onLinesRef = useRef(onLines);
  useEffect(() => {
    onLinesRef.current = onLines;
  }, [onLines]);

  useEffect(() => {
    if (!enabled || !namespace) return;
    const controller = new AbortController();
    const { signal } = controller;

    // Flush once per animation frame, so that a burst of lines is one render.
    const buffer: string[] = [];
    let rafId: number | null = null;
    const push = (line: string) => {
      buffer.push(line);
      rafId ??= requestAnimationFrame(() => {
        rafId = null;
        onLinesRef.current(buffer.splice(0));
      });
    };

    (async () => {
      setStatus('connecting');
      let retryMs = MIN_RETRY_MS;
      let lostAt: Date | null = null;
      while (!signal.aborted) {
        let open = false;
        let settleTimer: ReturnType<typeof setTimeout> | undefined;
        const opened = () => {
          if (open || signal.aborted) return;
          open = true;
          setStatus('live');
          if (lostAt) push(gapLine(lostAt, new Date()));
          lostAt = null;
          retryMs = MIN_RETRY_MS;
        };
        // The server sends its headers as soon as the tail is running.
        const onHeader = () => {
          settleTimer = setTimeout(opened, SETTLE_MS);
        };
        try {
          const request = kind || name ? { namespace, kind, name } : { namespace };
          for await (const msg of logClient.streamWorkloadLogs(request, { signal, onHeader })) {
            if (signal.aborted) return;
            opened();
            push(msg.line);
          }
        } catch (err) {
          if (!signal.aborted) console.warn('[live tail] connection lost', err);
        }
        clearTimeout(settleTimer);
        if (signal.aborted) return;
        if (open) lostAt = new Date();
        setStatus('reconnecting');
        const wait = retryMs;
        retryMs = Math.min(retryMs * 2, MAX_RETRY_MS);
        await new Promise<void>((resolve) => {
          const timer = setTimeout(done, wait);
          function done() {
            clearTimeout(timer);
            signal.removeEventListener('abort', done);
            resolve();
          }
          signal.addEventListener('abort', done);
        });
      }
    })();

    return () => {
      controller.abort();
      if (rafId !== null) cancelAnimationFrame(rafId);
    };
  }, [enabled, namespace, kind, name]);

  return status;
}
