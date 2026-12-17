import type { PointArgument } from '../api/types';

export function formatNumber(value: number): string {
  return new Intl.NumberFormat('zh-CN').format(value);
}

export function formatBytes(value: number): string {
  if (!Number.isFinite(value) || value < 0) return '不可用';
  if (value === 0) return '0 B';
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB'];
  const index = Math.min(units.length - 1, Math.floor(Math.log(value) / Math.log(1024)));
  return `${(value / 1024 ** index).toFixed(index === 0 ? 0 : 1)} ${units[index]}`;
}

export function formatRelativeTime(value?: string, nowMs = Date.now()): string {
  if (!value) return '—';
  const parsed = new Date(value).getTime();
  if (!Number.isFinite(parsed)) return value;
  const seconds = Math.max(0, Math.round((nowMs - parsed) / 1000));
  if (seconds < 5) return '刚刚';
  if (seconds < 60) return `${seconds} 秒前`;
  const minutes = Math.round(seconds / 60);
  if (minutes < 60) return `${minutes} 分钟前`;
  const hours = Math.round(minutes / 60);
  if (hours < 24) return `${hours} 小时前`;
  const days = Math.round(hours / 24);
  return `${days} 天前`;
}

export function formatDateTime(value?: string): string {
  if (!value) return '—';
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return value;
  return new Intl.DateTimeFormat('zh-CN', {
    year: 'numeric', month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit', second: '2-digit', hour12: false,
  }).format(date);
}

export function formatDuration(seconds: number): string {
  if (!Number.isFinite(seconds) || seconds < 0) return '—';
  const total = Math.floor(seconds);
  const days = Math.floor(total / 86400);
  const hours = Math.floor((total % 86400) / 3600);
  const minutes = Math.floor((total % 3600) / 60);
  const secs = total % 60;
  if (days > 0) return `${days} 天 ${String(hours).padStart(2, '0')}:${String(minutes).padStart(2, '0')}:${String(secs).padStart(2, '0')}`;
  return `${String(hours).padStart(2, '0')}:${String(minutes).padStart(2, '0')}:${String(secs).padStart(2, '0')}`;
}

export function formatDurationCompact(seconds: number): string {
  if (!Number.isFinite(seconds) || seconds < 0) return '—';
  const total = Math.floor(seconds);
  if (total < 60) return `${total} 秒`;
  const days = Math.floor(total / 86400);
  const hours = Math.floor((total % 86400) / 3600);
  const minutes = Math.floor((total % 3600) / 60);
  if (days > 0) return `${days} 天 ${hours} 小时`;
  if (hours > 0) return `${hours} 小时 ${minutes} 分`;
  const secs = total % 60;
  return secs > 0 ? `${minutes} 分 ${secs} 秒` : `${minutes} 分`;
}

export function elapsedSecondsSince(value?: string, endValue?: string, nowMs = Date.now()): number | undefined {
  if (!value) return undefined;
  const start = new Date(value).getTime();
  if (!Number.isFinite(start)) return undefined;
  const end = endValue ? new Date(endValue).getTime() : nowMs;
  if (!Number.isFinite(end)) return undefined;
  return Math.max(0, Math.round((end - start) / 1000));
}

export function displayValue(value: unknown): string {
  if (value === null || value === undefined) return '—';
  if (typeof value === 'boolean') return value ? 'true' : 'false';
  if (typeof value === 'object') return JSON.stringify(value);
  return String(value);
}

export function formatPointType(
  dataType: string,
  valueRank: number,
  nodeClass: string,
  inputArgs?: PointArgument[],
  outputArgs?: PointArgument[],
): string {
  if (nodeClass.toLowerCase() === 'method') {
    const ins = inputArgs?.map((arg) => arg.name || arg.dataType).join(', ') || '';
    const outs = outputArgs?.map((arg) => arg.name || arg.dataType).join(', ') || '';
    if (ins || outs) return `控制方法 (${ins || '无'} -> ${outs || '无'})`;
    return '控制方法';
  }
  const base = !dataType || dataType === 'Unknown' ? '未知类型' : dataType;
  if (valueRank >= 1) {
    return `${base}${'[]'.repeat(Math.min(valueRank, 3))}`;
  }
  return base;
}

export function shortSessionId(value: string): string {
  return value.length > 18 ? `${value.slice(0, 8)}…${value.slice(-6)}` : value;
}

export function hasSignificantWhitespace(value: string): boolean {
  return value !== value.trim() || /\s{2,}/.test(value);
}

export const STABLE_ID_PATTERN = /^[A-Za-z0-9_.-]{1,64}$/;

export function isValidStableId(value: string): boolean {
  return STABLE_ID_PATTERN.test(value.trim());
}

export function generateStableId(prefix: string, name: string, existingIds: string[] = []): string {
  const taken = new Set(existingIds.map((item) => item.toLowerCase()));
  const trimmed = name.trim();
  const hasNonAscii = /[^\x20-\x7e]/.test(trimmed);
  const asciiSlug = trimmed
    .toLowerCase()
    .replace(/[^a-z0-9_.-]+/g, '-')
    .replace(/^[-_.]+|[-_.]+$/g, '')
    .slice(0, 48);

  let primaryCandidate = '';
  if (!hasNonAscii && asciiSlug.length >= 2 && STABLE_ID_PATTERN.test(asciiSlug)) {
    primaryCandidate = asciiSlug;
  } else if (asciiSlug.length >= 1) {
    const prefixed = `${prefix}-${asciiSlug}`.slice(0, 56);
    if (STABLE_ID_PATTERN.test(prefixed)) {
      primaryCandidate = prefixed;
    }
  }

  if (primaryCandidate && !taken.has(primaryCandidate.toLowerCase())) {
    return primaryCandidate;
  }

  const base = primaryCandidate || prefix;
  for (let index = 1; index <= 999; index += 1) {
    const candidate = `${base}-${index}`;
    if (!taken.has(candidate.toLowerCase())) {
      return candidate;
    }
  }
  return `${prefix}-${Date.now().toString(36).slice(-6)}`;
}

/**
 * Normalizes user-entered OPC UA endpoint text.
 * - Keeps already-prefixed `opc.tcp://...` intact (lowercasing scheme only) so editing existing sources does not unexpectedly change the endpoint string.
 * - Converts bare IP/host (`10.10.1.21`, `10.10.1.21:4840`, `[::1]:4841`, `host/path`) into `opc.tcp://<host>:<port>/<path>` with default port `4840`.
 */
function isValidIpv4Host(host: string): boolean {
  const parts = host.split('.');
  if (parts.length !== 4) return false;
  return parts.every((part) => /^(?:0|[1-9]\d{0,2})$/.test(part) && Number(part) <= 255);
}

function isValidIpv6Host(inner: string): boolean {
  if (!inner || inner.length > 45) return false;
  if (!/^[0-9a-fA-F:.]+$/.test(inner)) return false;
  const doubleColons = inner.split('::');
  if (doubleColons.length > 2) return false;
  if ((inner.startsWith(':') && !inner.startsWith('::')) || (inner.endsWith(':') && !inner.endsWith('::'))) {
    return false;
  }
  const parseSide = (side: string, allowIpv4Tail: boolean): number | null => {
    if (!side) return 0;
    const parts = side.split(':');
    let count = 0;
    for (let i = 0; i < parts.length; i += 1) {
      const part = parts[i];
      if (allowIpv4Tail && i === parts.length - 1 && part.includes('.')) {
        if (!isValidIpv4Host(part)) return null;
        count += 2;
      } else if (/^[0-9a-fA-F]{1,4}$/.test(part)) {
        count += 1;
      } else {
        return null;
      }
    }
    return count;
  };
  if (doubleColons.length === 1) {
    return parseSide(inner, true) === 8;
  }
  const left = parseSide(doubleColons[0], false);
  const right = parseSide(doubleColons[1], true);
  if (left === null || right === null) return false;
  return left + right < 8;
}

function isUnspecifiedIpv6(inner: string): boolean {
  return /^[0:]+$/.test(inner);
}

function isValidAsciiHostname(host: string): boolean {
  if (!host || host.length > 253) return false;
  if (/^[0-9.]+$/.test(host)) return isValidIpv4Host(host);
  return host.split('.').every((label) => /^[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?$/.test(label));
}

export function normalizeOpcEndpointInput(raw: string): string {
  const trimmed = raw.trim();
  if (!trimmed) return '';
  if (trimmed.includes('：') || /\s/.test(trimmed)) {
    return trimmed;
  }
  if (/^opc\.tcp:\/\//i.test(trimmed)) {
    return `opc.tcp://${trimmed.slice('opc.tcp://'.length)}`;
  }
  // Reject other explicit schemes such as http:// or https://
  if (/^[a-zA-Z][a-zA-Z0-9+.-]*:\/\//.test(trimmed)) {
    return trimmed;
  }
  const slashIndex = trimmed.indexOf('/');
  const authority = slashIndex === -1 ? trimmed : trimmed.slice(0, slashIndex);
  const path = slashIndex === -1 ? '/' : trimmed.slice(slashIndex) || '/';
  if (!authority) return trimmed;

  // IPv6 bracketed authority: [::1] or [::1]:4841
  if (authority.startsWith('[')) {
    const close = authority.indexOf(']');
    if (close === -1) return `opc.tcp://${trimmed}`;
    const rest = authority.slice(close + 1);
    if (!rest) return `opc.tcp://${authority}:4840${path}`;
    return `opc.tcp://${authority}${path}`;
  }

  // Unbracketed multi-colon authority: auto-bracket if it is a valid bare IPv6 literal (e.g. ::1, fe80::1).
  const colonCount = (authority.match(/:/g) ?? []).length;
  if (colonCount >= 2) {
    if (isValidIpv6Host(authority)) {
      return `opc.tcp://[${authority}]:4840${path}`;
    }
    return `opc.tcp://${trimmed}`;
  }

  const colonIndex = authority.lastIndexOf(':');
  if (colonIndex === -1) {
    return `opc.tcp://${authority}:4840${path}`;
  }
  const hostPart = authority.slice(0, colonIndex);
  const portPart = authority.slice(colonIndex + 1);
  if (!hostPart || !portPart) {
    return `opc.tcp://${trimmed}`;
  }
  return `opc.tcp://${hostPart}:${portPart}${path}`;
}

export function validateOpcEndpoint(raw: string): { valid: boolean; normalized: string; error?: string } {
  const trimmed = raw.trim();
  if (!trimmed) return { valid: false, normalized: '', error: '请输入服务地址' };
  if (trimmed.includes('：')) {
    return { valid: false, normalized: trimmed, error: '服务地址包含中文全角冒号“：”，请改为英文半角冒号“:”' };
  }
  if (/\s/.test(trimmed)) {
    return { valid: false, normalized: trimmed, error: '服务地址不能包含空格' };
  }
  const normalized = normalizeOpcEndpointInput(trimmed);
  if (!normalized.startsWith('opc.tcp://')) {
    return { valid: false, normalized, error: '仅支持 opc.tcp:// 协议地址或直接填写 IP[:端口]' };
  }
  const afterScheme = normalized.slice('opc.tcp://'.length);
  const authority = afterScheme.split(/[/?#]/, 1)[0] ?? '';
  if (!authority.startsWith('[') && (authority.match(/:/g) ?? []).length >= 2) {
    return { valid: false, normalized, error: 'IPv6 地址请使用方括号包裹，例如 opc.tcp://[::1]:4840/' };
  }
  const match = /^opc\.tcp:\/\/(\[[0-9a-fA-F:.]+\]|[A-Za-z0-9.-]+)(?::(\d+))?(?:\/[^\s?#]*)?$/.exec(normalized);
  if (!match) {
    return { valid: false, normalized, error: '请输入合法的服务地址，例如 10.10.1.21 或 opc.tcp://10.10.1.21:4840/' };
  }
  const host = match[1].toLowerCase();
  if (host.startsWith('[')) {
    const inner = host.slice(1, -1);
    if (!isValidIpv6Host(inner)) {
      return { valid: false, normalized, error: '请输入合法的 IPv6 地址，例如 [::1]:4840' };
    }
    if (isUnspecifiedIpv6(inner)) {
      return { valid: false, normalized, error: '服务地址不能使用通配地址 0.0.0.0 或 ::' };
    }
  } else {
    if (!isValidAsciiHostname(host)) {
      return { valid: false, normalized, error: '请输入合法的 ASCII 主机名或 IPv4 地址' };
    }
    if (host === '0.0.0.0') {
      return { valid: false, normalized, error: '服务地址不能使用通配地址 0.0.0.0 或 ::' };
    }
  }
  if (match[2] !== undefined) {
    const port = Number.parseInt(match[2], 10);
    if (!Number.isInteger(port) || port < 1 || port > 65535) {
      return { valid: false, normalized, error: '端口号必须在 1 到 65535 之间' };
    }
  }
  return { valid: true, normalized };
}
