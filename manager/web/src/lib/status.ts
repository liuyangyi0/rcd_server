import type { HealthState, Source } from '../api/types';

export function isActiveState(value: string): boolean {
  const normalized = value.trim().toLowerCase();
  return normalized === 'active' || normalized === 'running';
}

export function isConnectedState(value: string): boolean {
  const normalized = value.trim().toLowerCase();
  return normalized.includes('connected') && !normalized.includes('disconnected');
}

export function connectionBadgeState(connectionState: string, enabled = true): HealthState {
  if (!enabled) return 'disabled';
  const normalized = connectionState.trim().toLowerCase();
  if (isConnectedState(normalized)) return 'good';
  if (normalized.includes('connecting') || normalized.includes('reconnect')) return 'warning';
  if (normalized.includes('disconnected') || normalized.includes('closed') || normalized.includes('failed')) return 'bad';
  return 'unknown';
}

export function catalogBadgeState(catalogState: string, enabled = true): HealthState {
  if (!enabled) return 'disabled';
  const normalized = catalogState.trim().toLowerCase();
  if (normalized === 'ready' || normalized === 'cached') return 'good';
  if (normalized === 'discovering') return 'warning';
  if (normalized.includes('conflict') || normalized.includes('error')) return 'bad';
  return 'unknown';
}

export function sourceHealth(source?: Source): HealthState {
  if (!source) return 'unknown';
  if (!source.enabled) return 'disabled';
  const connection = source.connectionState.trim().toLowerCase();
  const session = source.sessionState.trim().toLowerCase();
  const subscription = source.subscriptionState.trim().toLowerCase();
  const catalog = source.catalogState.trim().toLowerCase();
  const hasConflict = catalog.includes('conflict') || (source.catalogConflicts?.length ?? 0) > 0;
  const hasError = Boolean(source.lastError && source.lastError.trim() !== '');

  if (hasConflict) return 'bad';

  const connected = isConnectedState(connection);
  const catalogSelectable = ['ready', 'cached', 'valid', 'complete'].some((part) => catalog.includes(part));

  if (connected && isActiveState(session) && isActiveState(subscription) && catalogSelectable) {
    if (hasError) return 'bad';
    if (source.badPoints > 0) return 'warning';
    return 'good';
  }

  if (
    !hasError &&
    (connection.includes('connecting') ||
      connection.includes('reconnect') ||
      subscription.includes('creating') ||
      (connected && catalog === 'discovering'))
  ) {
    return 'warning';
  }

  return 'bad';
}

export function sourceHealthLabel(source?: Source): string {
  if (!source) return '未知';
  const health = sourceHealth(source);
  if (health === 'disabled') return '已停用';
  if (health === 'good') return '正常';
  if (health === 'bad') return '异常';
  if (health === 'warning') {
    const connected = isConnectedState(source.connectionState);
    if (connected && isActiveState(source.sessionState) && isActiveState(source.subscriptionState) && source.badPoints > 0) {
      return '点位降级';
    }
    if (source.catalogState.trim().toLowerCase() === 'discovering') {
      return '扫描中';
    }
    return '连接中';
  }
  return '未知';
}

export function sourceSelectable(source?: Source): boolean {
  if (!source) return false;
  return source.enabled && ['ready', 'cached'].includes(source.catalogState.trim().toLowerCase());
}

export function statusLabel(state: HealthState): string {
  if (state === 'good') return '正常';
  if (state === 'bad') return '异常';
  if (state === 'warning') return '降级';
  if (state === 'disabled') return '已停用';
  return '未知';
}

export function statusTone(code: string): HealthState {
  const normalized = code.trim().toLowerCase();
  if (!normalized || normalized === 'unknown') return 'unknown';
  if (normalized.startsWith('uncertain')) return 'warning';
  // Backend operational quality totals accept only severity 00 as Good.
  // Uncertain (01) is warning; Bad (10) and reserved (11) are bad.
  if (/^0x[0-9a-f]{8}$/.test(normalized)) {
    const severity = (Number.parseInt(normalized.slice(2), 16) >>> 30) & 0x3;
    if (severity === 0) return 'good';
    if (severity === 1) return 'warning';
    return 'bad';
  }
  if (normalized.startsWith('good')) return 'good';
  return 'bad';
}

export function isBadStatus(code: string): boolean {
  return statusTone(code) !== 'good';
}
