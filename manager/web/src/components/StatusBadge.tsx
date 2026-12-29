import type { HealthState } from '../api/types';
import { statusLabel } from '../lib/status';

interface StatusBadgeProps {
  state: HealthState;
  label?: string;
  compact?: boolean;
}

export function StatusBadge({ state, label, compact = false }: StatusBadgeProps) {
  return (
    <span className={`status-badge status-${state}${compact ? ' status-compact' : ''}`}>
      <span className="status-badge-dot" aria-hidden="true" />
      <span>{label ?? statusLabel(state)}</span>
    </span>
  );
}
