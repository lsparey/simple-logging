/**
 * Mock ConnectRPC server that implements LogService with fixture data.
 * Run by Playwright's webServer config before E2E tests start.
 *
 * Supports the Connect protocol (used by the frontend's createConnectTransport)
 * via @connectrpc/connect-node, plus a manual CORS wrapper so the Vite dev
 * server (port 5173) can reach it (port 8081) without proxy configuration.
 */
import { createServer } from 'node:http';
import type { IncomingMessage, ServerResponse } from 'node:http';
import { connectNodeAdapter } from '@connectrpc/connect-node';
import { Code, ConnectError, type ConnectRouter } from '@connectrpc/connect';
import { LogService } from '../src/gen/simplelog/v1/log_service_pb.js';

// ---------------------------------------------------------------------------
// Fixture data
// ---------------------------------------------------------------------------

const NAMESPACES = ['default', 'kube-system'];

interface WorkloadFixture {
  kind: string;
  name: string;
  namespace: string;
  active: boolean;
  jsonLogging: boolean;
  pods: string[];
}

const WORKLOADS: Record<string, WorkloadFixture[]> = {
  default: [
    { kind: 'Deployment', name: 'web-app', namespace: 'default', active: true, jsonLogging: false, pods: ['web-app-6d8c7f'] },
    { kind: 'Deployment', name: 'api-server', namespace: 'default', active: false, jsonLogging: false, pods: ['api-server-5b4c9e'] },
    { kind: 'StatefulSet', name: 'cache', namespace: 'default', active: true, jsonLogging: false, pods: ['cache-0'] },
    { kind: 'Pod', name: 'standalone-pod', namespace: 'default', active: true, jsonLogging: false, pods: ['standalone-pod'] },
  ],
  'kube-system': [
    { kind: 'Deployment', name: 'coredns', namespace: 'kube-system', active: true, jsonLogging: false, pods: ['coredns-7d4f8b'] },
  ],
};

const INDEXES: Array<{ key: string }> = [
  { key: 'companyUuid' },
];

const LOG_FILES = [
  { namespace: 'default', name: 'web-app-6d8c7f.log', sizeBytes: 1536n, kind: 'Log', modifiedAtUnixMs: 1780912800000n, subject: 'default / web-app-6d8c7f' },
  { namespace: 'default', name: 'api-server-5b4c9e.log', sizeBytes: 2048n, kind: 'Log', modifiedAtUnixMs: 1780916400000n, subject: 'default / api-server-5b4c9e' },
  { namespace: 'kube-system', name: 'coredns-7d4f8b.log', sizeBytes: 512n, kind: 'Log', modifiedAtUnixMs: 1780920000000n, subject: 'kube-system / coredns-7d4f8b' },
  { namespace: '.indexes', name: 'indexes.json', sizeBytes: 256n, kind: 'Index', modifiedAtUnixMs: 1780923600000n, subject: 'Index manifest' },
  { namespace: '.indexes', name: 'keys/Y29tcGFueVV1aWQ/values/a1/company-1.jsonl', sizeBytes: 768n, kind: 'Index', modifiedAtUnixMs: 1780927200000n, subject: 'companyUuid = company-1' },
];

const INDEX_LOG_LINES = [
  '2024-01-15T10:00:00Z [default/web-app-6d8c7f/app] {"level":"INFO","companyUuid":"company-1","userUuid":"user-1","message":"indexed web request"}',
  '2024-01-15T10:00:01Z [default/api-server-5b4c9e/app] {"level":"INFO","companyUuid":"company-1","userUuid":"user-2","message":"indexed api request"}',
  '2024-01-15T10:00:02Z [default/web-app-6d8c7f/app] {"level":"INFO","companyUuid":"company-2","userUuid":"user-1","message":"other company request"}',
];

function indexValues(key: string): Array<{ value: string; count: bigint }> {
  const counts = new Map<string, number>();
  for (const line of INDEX_LOG_LINES) {
    const match = line.match(/\{.*\}$/);
    if (!match) continue;
    const parsed = JSON.parse(match[0]) as Record<string, unknown>;
    const value = parsed[key];
    if (typeof value !== 'string' && typeof value !== 'number' && typeof value !== 'boolean') continue;
    const text = String(value);
    counts.set(text, (counts.get(text) ?? 0) + 1);
  }
  return [...counts.entries()]
    .sort(([aValue, aCount], [bValue, bCount]) => bCount - aCount || aValue.localeCompare(bValue))
    .map(([value, count]) => ({ value, count: BigInt(count) }));
}

/**
 * Generates 2160 log lines spanning 3 days (2024-01-13 to 2024-01-15).
 *
 * Per day × per hour:
 *   - 20 evenly-spaced "log entry N" lines at distinct timestamps.
 *   - 10 "burst N" lines all sharing the same HH:00:00 timestamp, simulating
 *     a real-world burst of concurrent writes at the same second.
 *
 * Layout (3 × 24 × 30 = 2160 lines total, indexed 0–2159):
 *   Day 1 (2024-01-13): indices   0 –  719
 *   Day 2 (2024-01-14): indices 720 – 1439
 *   Day 3 (2024-01-15): indices 1440 – 2159
 *
 * The last page loaded by the frontend (loadLastPage=true, pageSize=200)
 * covers indices 1960–2159, all from 2024-01-15. Known landmarks:
 *   - First entry on last page: index 1960 →
 *       "2024-01-15T17:30:30Z INFO log entry 1961 from <source>"
 *   - Last burst block (hour 23, indices 2150–2159):
 *       "2024-01-15T23:00:00Z INFO burst 1..10 from <source>"
 *   - Very first line (index 0, never on last page):
 *       "2024-01-13T00:00:00Z INFO log entry 1 from <source>"
 */
function generateLogLines(source: string): string[] {
  const lines: string[] = [];
  const days = ['2024-01-13', '2024-01-14', '2024-01-15'];

  for (const day of days) {
    for (let h = 0; h < 24; h++) {
      const hh = h.toString().padStart(2, '0');

      // 20 normal entries spread across the hour
      for (let i = 0; i < 20; i++) {
        const mm = Math.floor((i / 20) * 60).toString().padStart(2, '0');
        const ss = ((i * 3) % 60).toString().padStart(2, '0');
        lines.push(`${day}T${hh}:${mm}:${ss}Z INFO log entry ${lines.length + 1} from ${source}`);
      }

      // 10 burst lines – all share the same timestamp (simulates concurrent writes)
      for (let b = 0; b < 10; b++) {
        lines.push(`${day}T${hh}:00:00Z INFO burst ${b + 1} from ${source}`);
      }
    }
  }

  return lines; // 3 × 24 × 30 = 2160 lines
}

// Eagerly build the fixture for every source so page() calls are O(1).
const LOG_LINES = new Map<string, string[]>();

function logLinesFor(source: string): string[] {
  if (!LOG_LINES.has(source)) {
    LOG_LINES.set(source, generateLogLines(source));
  }
  return LOG_LINES.get(source)!;
}

/**
 * Returns a paginated slice of allLines.
 *
 * Token convention (mirrors the real server):
 *   prevPageToken = String(startIndex of the returned slice)
 *
 * Callers use prevPageToken as pageToken on the next request to load the
 * page that ends immediately before the previously returned slice, allowing
 * backwards pagination (load-older).
 *
 * When pageToken = "X", the server returns allLines[X-200 .. X-1].
 * When loadLastPage = true, the server returns the last 200 lines.
 */
function getPage(
  allLines: string[],
  req: { loadLastPage?: boolean; pageToken?: string; pageSize?: number },
): { lines: string[]; nextPageToken: string; prevPageToken: string } {
  const n = allLines.length;
  const size = Math.min(req.pageSize ?? 200, 200);

  let endIndex: number;
  if (req.loadLastPage) {
    endIndex = n;
  } else if (req.pageToken) {
    endIndex = parseInt(req.pageToken, 10);
    if (isNaN(endIndex) || endIndex > n) endIndex = n;
  } else {
    endIndex = Math.min(size, n);
  }

  const startIndex = Math.max(0, endIndex - size);
  return {
    lines: allLines.slice(startIndex, endIndex),
    nextPageToken: '',
    prevPageToken: startIndex > 0 ? String(startIndex) : '',
  };
}

// ---------------------------------------------------------------------------
// Service implementation
// ---------------------------------------------------------------------------

function routes(router: ConnectRouter) {
  router.service(LogService, {
    listNamespaces() {
      return { namespaces: NAMESPACES };
    },

    listWorkloads(req) {
      return { workloads: WORKLOADS[req.namespace] ?? [] };
    },

    // Every pod individually, regardless of ownership — derived from the
    // same WORKLOADS fixture, so a pod owned by a Deployment (e.g.
    // web-app-6d8c7f) appears here too, not just under its Deployment.
    listPods(req) {
      const workloads = WORKLOADS[req.namespace] ?? [];
      const pods = workloads.flatMap((w) =>
        w.pods.map((podName) => ({
          name: podName,
          namespace: req.namespace,
          active: w.active,
          jsonLogging: w.jsonLogging,
          containers: ['app'],
        })),
      );
      return { pods };
    },

    getWorkloadLogs(req) {
      return getPage(logLinesFor(req.name), {
        loadLastPage: req.loadLastPage,
        pageToken: req.pageToken,
        pageSize: req.pageSize,
      });
    },

    async *streamWorkloadLogs(req, ctx) {
      for (let i = 0; i < 5; i++) {
        // An empty kind and name is the namespace-wide tail.
        const source = req.name || `every pod in ${req.namespace}`;
        yield { line: `2024-01-15T10:00:0${i}Z INFO live workload line ${i + 1} from ${source}` };
        await new Promise<void>((resolve) => setTimeout(resolve, 200));
      }
      // A tail stays open until the client stops it.
      await new Promise<void>((resolve) => ctx.signal.addEventListener('abort', () => resolve()));
    },

    listLogFiles() {
      return {
        files: LOG_FILES,
        totalSizeBytes: LOG_FILES.reduce((total, file) => total + file.sizeBytes, 0n),
        totalLogFileCount: LOG_FILES.filter((file) => file.kind === 'Log').length,
        totalIndexFileCount: LOG_FILES.filter((file) => file.kind === 'Index').length,
      };
    },

    getStats() {
      return {
        startedAtUnixMs: 1780912800000n,
        streamsActiveFile: 4n,
        streamsActiveApi: 1n,
        linesWrittenTotal: 1200n,
        bytesWrittenTotal: 98304n,
        linesDroppedTotal: 0n,
        apiReconnectsTotal: 2n,
      };
    },

    listIndexes() {
      return { indexes: INDEXES };
    },

    createIndex(req) {
      if (!INDEXES.some((idx) => idx.key === req.key)) {
        INDEXES.push({ key: req.key });
      }
      return { index: { key: req.key } };
    },

    deleteIndex(req) {
      const idx = INDEXES.findIndex((index) => index.key === req.key);
      if (idx >= 0) {
        INDEXES.splice(idx, 1);
      }
      return {};
    },

    listIndexValues(req) {
      return { values: indexValues(req.key) };
    },

    getIndexLogs(req) {
      const matches = INDEX_LOG_LINES
        .filter((line) => line.includes(`"${req.key}":"${req.value}"`));
      return getPage(matches, {
        loadLastPage: req.loadLastPage,
        pageToken: req.pageToken,
        pageSize: req.pageSize,
      });
    },

    async *searchLogs(req) {
      let matcher: (line: string) => boolean;
      if (req.regex) {
        let re: RegExp;
        try {
          re = new RegExp(req.query);
        } catch {
          throw new ConnectError('invalid regex', Code.InvalidArgument);
        }
        matcher = (line) => re.test(line);
      } else {
        const lowerQuery = req.query.toLowerCase();
        matcher = (line) => line.toLowerCase().includes(lowerQuery);
      }

      const sources: Array<{ namespace: string; pod: string }> = [];
      if (req.workloadKind && req.workloadName) {
        sources.push({ namespace: req.namespace, pod: req.workloadName });
      } else {
        const namespaces = req.namespace ? [req.namespace] : NAMESPACES;
        for (const ns of namespaces) {
          for (const w of WORKLOADS[ns] ?? []) sources.push({ namespace: ns, pod: w.name });
        }
      }

      const maxResults = req.maxResults || 1000;
      let sent = 0;
      for (const source of sources) {
        const allLines = logLinesFor(source.pod);
        const ordered = req.newestFirst ? [...allLines].reverse() : allLines;
        for (const line of ordered) {
          if (!matcher(line)) continue;
          if (sent >= maxResults) {
            yield { truncated: true };
            return;
          }
          yield { line, namespace: source.namespace, pod: source.pod, container: 'app' };
          sent++;
        }
      }
    },
  });
}

// ---------------------------------------------------------------------------
// HTTP server with CORS wrapper
// ---------------------------------------------------------------------------

const connectHandler = connectNodeAdapter({ routes });

function withCors(req: IncomingMessage, res: ServerResponse) {
  res.setHeader('Access-Control-Allow-Origin', '*');
  res.setHeader('Access-Control-Allow-Methods', 'POST, OPTIONS');
  res.setHeader(
    'Access-Control-Allow-Headers',
    [
      'Content-Type',
      'Connect-Protocol-Version',
      'Connect-Accept-Encoding',
      'Connect-Content-Encoding',
      'Accept-Encoding',
      'X-Grpc-Web',
      'X-User-Agent',
      'Grpc-Timeout',
    ].join(', '),
  );
  res.setHeader('Access-Control-Expose-Headers', 'Grpc-Status, Grpc-Message, Content-Type');

  if (req.method === 'OPTIONS') {
    res.writeHead(204);
    res.end();
    return;
  }

  if (req.method === 'GET' && (req.url === '/' || req.url === '/health')) {
    res.writeHead(200);
    res.end('ok');
    return;
  }

  if (req.method === 'GET' && req.url?.startsWith('/download')) {
    handleDownload(req, res);
    return;
  }

  connectHandler(req, res);
}

/** Mirrors the real server's GET /download?ns=&pod=&kind=&name=&container=&from=&to= endpoint. */
function handleDownload(req: IncomingMessage, res: ServerResponse) {
  const url = new URL(req.url!, 'http://localhost');
  const ns = url.searchParams.get('ns');
  const pod = url.searchParams.get('pod');
  const kind = url.searchParams.get('kind');
  const name = url.searchParams.get('name');
  if (!ns || !(pod || (kind && name))) {
    res.writeHead(400);
    res.end('ns and (pod, or kind and name) are required');
    return;
  }
  const identifier = pod ?? `${kind}-${name}`;
  const source = pod ?? name!;
  const lines = logLinesFor(source);

  res.writeHead(200, {
    'Content-Type': 'text/plain; charset=utf-8',
    'Content-Disposition': `attachment; filename="${ns}_${identifier}.log"`,
  });
  res.end(lines.join('\n') + '\n');
}

const PORT = 8081;
const server = createServer(withCors);
server.listen(PORT, () => {
  console.log(`Mock ConnectRPC server listening on http://localhost:${PORT}`);
});
