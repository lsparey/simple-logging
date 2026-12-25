import Chip from '@mui/material/Chip';
import type { LiveTailStatus } from '../../hooks/useLiveTail.js';

const CHIPS = {
  connecting: { label: 'Connecting…', color: 'default' },
  live: { label: 'Live', color: 'success' },
  reconnecting: { label: 'Reconnecting…', color: 'warning' },
} as const;

export default function LiveStatusChip({ status }: { status: LiveTailStatus }) {
  const { label, color } = CHIPS[status];
  return <Chip label={label} size="small" color={color} role="status" />;
}
