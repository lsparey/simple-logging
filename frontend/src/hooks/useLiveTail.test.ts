import { act, renderHook } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { appendCapped, LIVE_TAIL_MAX_LINES, LIVE_TAIL_MAX_LINES_PAUSED, useLiveTail } from './useLiveTail.js';
import { logClient } from '../grpc/client.js';

vi.mock('../grpc/client.js', () => ({ logClient: { streamWorkloadLogs: vi.fn() } }));
const streamWorkloadLogs = vi.mocked(logClient.streamWorkloadLogs);

/** One connection, controlled by the test. */
class Connection {
  signal?: AbortSignal;
  onHeader?: (h: Headers) => void;
  private wake = () => {};
  private queue: Array<{ line: string } | Error | 'end'> = [];

  send(item: { line: string } | Error | 'end') {
    this.queue.push(item);
    this.wake();
  }

  async *[Symbol.asyncIterator]() {
    this.signal?.addEventListener('abort', () => this.send(new Error('aborted')));
    for (;;) {
      while (this.queue.length === 0) await new Promise<void>((resolve) => { this.wake = resolve; });
      const item = this.queue.shift()!;
      if (item === 'end') return;
      if (item instanceof Error) throw item;
      yield item;
    }
  }
}

let connections: Connection[];

beforeEach(() => {
  vi.useFakeTimers();
  vi.spyOn(console, 'warn').mockImplementation(() => {});
  connections = [];
  streamWorkloadLogs.mockReset();
  streamWorkloadLogs.mockImplementation((_req, opts) => {
    const connection = new Connection();
    connection.signal = opts?.signal;
    connection.onHeader = opts?.onHeader;
    connections.push(connection);
    return connection as unknown as ReturnType<typeof logClient.streamWorkloadLogs>;
  });
});
afterEach(() => {
  vi.useRealTimers();
  vi.restoreAllMocks();
});

const advance = (ms: number) => act(() => vi.advanceTimersByTimeAsync(ms));

function start() {
  const lines: string[] = [];
  const hook = renderHook(({ enabled }) => useLiveTail('default', 'Deployment', 'web', enabled, (l) => lines.push(...l)), {
    initialProps: { enabled: true },
  });
  return { ...hook, lines };
}

describe('useLiveTail', () => {
  it('is live once the server answers, even before any line', async () => {
    const { result } = start();
    expect(result.current).toBe('connecting');
    act(() => connections[0].onHeader!(new Headers()));
    await advance(2000);
    expect(result.current).toBe('live');
  });

  it.each([['an error', new Error('network')], ['a clean end', 'end' as const]])('reconnects after %s and marks the gap', async (_name, ending) => {
    const { result, lines } = start();
    connections[0].send({ line: 'one' });
    await advance(50);
    connections[0].send(ending);
    await advance(50);
    expect(result.current).toBe('reconnecting');
    expect(connections).toHaveLength(1);

    await advance(1000);
    expect(connections).toHaveLength(2);
    connections[1].send({ line: 'two' });
    await advance(50);
    expect(result.current).toBe('live');
    expect(lines).toHaveLength(3);
    expect(lines[0]).toBe('one');
    expect(lines[1]).toMatch(/live tail reconnected; lines since .* may be missing/);
    expect(lines[2]).toBe('two');
  });

  it('backs off while the server stays away, without marking a gap before it was ever live', async () => {
    const { lines } = start();
    for (const wait of [1000, 2000, 4000]) {
      const before = connections.length;
      connections[before - 1].send(new Error('refused'));
      await advance(wait - 100);
      expect(connections).toHaveLength(before);
      await advance(200);
      expect(connections).toHaveLength(before + 1);
    }
    connections.at(-1)!.send({ line: 'one' });
    await advance(50);
    expect(lines).toEqual(['one']);
  });

  it('does not count headers followed by an error as a connection', async () => {
    const { result, lines } = start();
    connections[0].send({ line: 'one' });
    await advance(50);
    connections[0].send(new Error('network'));
    await advance(1100);
    for (const wait of [2000, 4000, 8000]) {
      const connection = connections.at(-1)!;
      act(() => connection.onHeader!(new Headers()));
      connection.send(new Error('not found'));
      await advance(50);
      expect(result.current).toBe('reconnecting');
      const before = connections.length;
      await advance(wait - 200);
      expect(connections).toHaveLength(before);
      await advance(300);
      expect(connections).toHaveLength(before + 1);
    }
    expect(lines).toEqual(['one']);
  });

  it('stops for good when disabled, even while waiting to reconnect', async () => {
    const { rerender } = start();
    connections[0].send(new Error('network'));
    await advance(50);
    rerender({ enabled: false });
    await advance(60_000);
    expect(connections).toHaveLength(1);
    expect(connections[0].signal!.aborted).toBe(true);
  });
});

describe('appendCapped', () => {
  it('drops the oldest lines, keeping more while the user is reading back', () => {
    const full = Array.from({ length: LIVE_TAIL_MAX_LINES }, (_, i) => `${i}`);
    const following = appendCapped(full, ['new'], true);
    expect(following).toHaveLength(LIVE_TAIL_MAX_LINES);
    expect(following[0]).toBe('1');
    expect(following.at(-1)).toBe('new');

    expect(appendCapped(full, ['new'], false)).toHaveLength(LIVE_TAIL_MAX_LINES + 1);
    const reading = Array.from({ length: LIVE_TAIL_MAX_LINES_PAUSED }, () => 'x');
    expect(appendCapped(reading, ['new'], false)).toHaveLength(LIVE_TAIL_MAX_LINES_PAUSED);
  });
});
