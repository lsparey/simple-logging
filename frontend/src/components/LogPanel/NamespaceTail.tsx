import { useCallback, useMemo, useState } from 'react';
import Box from '@mui/material/Box';
import Button from '@mui/material/Button';
import Chip from '@mui/material/Chip';
import TextField from '@mui/material/TextField';
import Typography from '@mui/material/Typography';
import StopIcon from '@mui/icons-material/Stop';
import LogList from './LogList.js';
import LiveStatusChip from './LiveStatusChip.js';
import { appendCapped, useLiveTail } from '../../hooks/useLiveTail.js';
import { useLogStore } from '../../store/logStore.js';

interface Props {
  namespace: string;
  onStop: () => void;
}

/**
 * A live tail of every pod in a namespace (StreamWorkloadLogs with no kind or
 * name). It shows only lines written from when it starts, with no history
 * or paging, and keeps its own state apart from the workload log view.
 */
export default function NamespaceTail({ namespace, onStop }: Props) {
  const darkMode = useLogStore((s) => s.darkMode);
  const [lines, setLines] = useState<string[]>([]);
  const [filter, setFilter] = useState('');
  const [autoScroll, setAutoScroll] = useState(true);

  const onLines = useCallback(
    (batch: string[]) => setLines((prev) => appendCapped(prev, batch, autoScroll)),
    [autoScroll],
  );
  const status = useLiveTail(namespace, '', '', true, onLines);

  const shown = useMemo(() => {
    if (!filter) return lines;
    const lower = filter.toLowerCase();
    return lines.filter((l) => l.toLowerCase().includes(lower));
  }, [lines, filter]);

  const handleScrollUp = useCallback(() => setAutoScroll(false), []);
  const handleScrollBottom = useCallback(() => setAutoScroll(true), []);

  return (
    <Box sx={{ flex: 1, display: 'flex', flexDirection: 'column', overflow: 'hidden' }}>
      <Box sx={{ display: 'flex', flexWrap: 'wrap', alignItems: 'center', gap: 1.5, px: 2, py: 1, borderBottom: 1, borderColor: 'divider' }}>
        <Chip label={`${namespace} · all pods`} size="small" variant="outlined" sx={{ fontFamily: 'monospace' }} />
        <LiveStatusChip status={status} />
        <TextField
          size="small"
          placeholder="Filter…"
          value={filter}
          onChange={(e) => setFilter(e.target.value)}
          sx={{ flex: 1, minWidth: 160 }}
        />
        <Button size="small" startIcon={<StopIcon />} onClick={onStop}>
          Stop
        </Button>
      </Box>
      {lines.length === 0 ? (
        <Box sx={{ flex: 1, display: 'flex', alignItems: 'center', justifyContent: 'center', color: 'text.disabled' }}>
          <Typography>Waiting for new log lines from pods in {namespace}…</Typography>
        </Box>
      ) : (
        <LogList
          lines={shown}
          darkMode={darkMode}
          autoScroll={autoScroll}
          liveEnabled
          liveStatus={status}
          lineCount={shown.length}
          onScrollUp={handleScrollUp}
          onScrollBottom={handleScrollBottom}
        />
      )}
    </Box>
  );
}
