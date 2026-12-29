import type { CommandAudit } from '../../api/types';

const reasons: Record<string, string> = {
  ack_timeout: '等待 ACK 超时',
  ack_mismatch: '收到数据但未匹配 00 50 50',
  ack_io_error: '读取 ACK 时串口 I/O 错误',
  port_not_open: '串口未打开',
  write_failed: '串口发送失败（可能只写出部分字节）',
  deadline_expired: '命令执行期限已到',
  SentUnconfirmed: '完整写出，旧接口不等待设备 ACK',
  Accepted: '下级已接收',
  Executing: '执行中',
  AckReceived: '收到设备 ACK',
  Failed: '下级未获得成功确认',
  Expired: '执行期限已到',
  Unknown: '执行中断，结果未知',
  Sending: '开始发送',
  WaitingForAck: '等待 ACK',
};

export interface CommandTraceToneInput {
  history_gap?: boolean;
  persistence_pending?: boolean;
  snapshot?: {
    phase: string;
    audit_incomplete: boolean;
  };
}

export function evidenceLabel(value: string) {
  return Object.prototype.hasOwnProperty.call(reasons, value) ? reasons[value] : value || '未提供';
}

export function resendCount(sent: number) {
  return Math.max(0, sent - 1);
}

function isSuccessResult(result: string): boolean {
  return /^(received|succeeded|success)$/i.test(result);
}

function isWaitingResult(result: string): boolean {
  return result === 'Waiting' || result === 'Running';
}

function isFailurePhase(phase?: string): boolean {
  return phase === 'Failed' || phase === 'Expired' || phase === 'Unknown';
}

export function commandStateBadgeClass(result: string): string {
  if (isSuccessResult(result)) return 'status-badge status-compact status-good';
  if (result === 'Queued') return 'status-badge status-compact cmd-state-queued';
  if (isWaitingResult(result)) return 'status-badge status-compact status-warning cmd-state-waiting';
  return 'status-badge status-compact status-bad cmd-state-bad';
}

export function commandRowTone(command: CommandAudit): 'bad' | 'warning' | '' {
  const { result, tracking } = command;
  if (!isSuccessResult(result) && result !== 'Queued' && !isWaitingResult(result)) return 'bad';
  if (isFailurePhase(tracking?.phase)) return 'bad';
  if (
    isWaitingResult(result) ||
    tracking?.persistencePending ||
    tracking?.auditIncomplete ||
    tracking?.historyGap ||
    tracking?.phase === 'SentUnconfirmed'
  ) {
    return 'warning';
  }
  return '';
}

export function commandVerdictTone(
  command: CommandAudit,
  trace?: CommandTraceToneInput,
): 'bad' | 'warning' | 'queued' | 'good' {
  const { result } = command;
  const snapshot = trace?.snapshot;
  if (!isSuccessResult(result) && result !== 'Queued' && !isWaitingResult(result)) return 'bad';
  if (isFailurePhase(snapshot?.phase)) return 'bad';
  if (
    isWaitingResult(result) ||
    trace?.persistence_pending ||
    trace?.history_gap ||
    snapshot?.audit_incomplete ||
    snapshot?.phase === 'SentUnconfirmed'
  ) {
    return 'warning';
  }
  if (result === 'Queued') return 'queued';
  if (isSuccessResult(result)) return 'good';
  return 'bad';
}

export function attemptStageClass(attempt: { sent: boolean; result: string }): 'stage-ok' | 'stage-warn' | 'stage-bad' {
  if (attempt.result === 'AckReceived') return 'stage-ok';
  if (
    attempt.result === 'write_failed' ||
    attempt.result === 'port_not_open' ||
    attempt.result === 'ack_io_error' ||
    attempt.result === 'deadline_expired' ||
    attempt.result === 'Failed' ||
    attempt.result === 'Expired' ||
    attempt.result === 'Unknown'
  ) {
    return 'stage-bad';
  }
  return 'stage-warn';
}

export function snapshotStageClass(phase: string): 'stage-ok' | 'stage-warn' | 'stage-bad' {
  if (phase === 'AckReceived') return 'stage-ok';
  if (isFailurePhase(phase)) return 'stage-bad';
  return 'stage-warn';
}

export function managerCompleteStageClass(result: string): 'stage-ok' | 'stage-warn' | 'stage-bad' {
  if (isSuccessResult(result)) return 'stage-ok';
  if (result === 'Queued' || isWaitingResult(result)) return 'stage-warn';
  return 'stage-bad';
}
