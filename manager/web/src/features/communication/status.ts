import type { CommunicationPoint, CommunicationPort } from '../../api/communication';
import type { HealthState } from '../../api/types';

const labels: Record<string, string> = {
  Disabled: '已停用',
  Waiting: '等待打开',
  Open: '串口已打开',
  OpenFailed: '串口打开失败',
  Reconnecting: '等待重连',
  Disconnected: '串口连接断开',
  Stopped: '已停止',
  not_sent: '未开始写入',
  idle: '空闲',
  writing: '正在提交给驱动',
  draining: '等待实际发送完成',
  complete: '完整写出完成',
  uncertain: '发送结果未知',
  fragment: '接收片段',
  decoded: 'CRC / 解压 / 解析通过',
  decode_error: 'CRC通过，业务解析失败',
  envelope_error: '帧校验或解压失败',
  ignored: '不是当前任务的数据',
  port_disabled: '串口已停用',
  transmission_disabled: '发送已停用',
  missing_inputs: '输入尚未齐全',
  stale_inputs: '输入已过期',
  tx_result_unknown: '上次发送结果未知',
  Good: '有效（Good）',
  WaitingForData: '等待首值',
  WaitingValue: '等待首值',
  NoCommunication: '通信中断',
  Configuration: '配置 / 解析异常',
  OutOfService: '已停用',
  none: 'N 无校验',
  odd: 'O 奇校验',
  even: 'E 偶校验',
  mark: 'M 固定1',
  space: 'S 固定0',
};
export const label = (value: string) => labels[value] || value || '—';

export function receiveStateTone(state: string): HealthState {
  if (state === 'Open') return 'good';
  if (state === 'Waiting' || state === 'Reconnecting') return 'warning';
  if (state === 'OpenFailed' || state === 'Disconnected') return 'bad';
  return 'unknown';
}

export function frameStateTone(state: string): HealthState {
  if (state === 'decoded' || state === 'complete') return 'good';
  if (state === 'writing' || state === 'draining' || state === 'fragment') return 'warning';
  if (state === 'decode_error' || state === 'envelope_error' || state === 'uncertain') return 'bad';
  return 'unknown';
}

export function transmitStateTone(state: string, txResultUnknown: boolean): HealthState {
  if (txResultUnknown || state === 'uncertain') return 'bad';
  if (state === 'complete') return 'good';
  if (state === 'writing' || state === 'draining') return 'warning';
  return 'unknown';
}

export function candidateReady(port: CommunicationPort): boolean {
  const tx = port.transmit;
  return Boolean(port.enabled && tx?.transmit_enabled && tx.send_ready && !tx.tx_result_unknown &&
    tx.transmit_state !== 'uncertain' && tx.send_wait_reason !== 'maintenance');
}

// change_pending compares the current candidate bytes with the last completed
// write. It says nothing about the timing of client writes or an in-flight frame.
export function candidateSummary(port: CommunicationPort) {
  const tx = port.transmit;
  if (!tx || !candidateReady(port)) return '尚未就绪';
  if (tx.complete_writes === 0) {
    const defaultsOnly = tx.missing_input_policy === 'fill_normal' && tx.received_inputs === 0 &&
      tx.required_inputs > 0 && tx.filled_inputs === tx.required_inputs;
    return defaultsOnly ? '首次组包 · 全部使用默认值补齐' : '首次组包 · 尚无完整写出';
  }
  return tx.change_pending ? '候选包与上一包不同' : '未报告与上一包的差异';
}

export function transmissionSummary(port: CommunicationPort) {
  const tx = port.transmit;
  if (!tx) return '未配置发送';
  if (tx.tx_result_unknown || tx.transmit_state === 'uncertain')
    return '发送结果未知，已停止自动发送，请核对原事务';
  if (!port.enabled) return '串口已停用';
  if (!tx.transmit_enabled) return '发送已停用';
  if (tx.send_wait_reason === 'maintenance') return '维护中，暂停写入及发送';
  if (tx.transmit_state === 'not_sent') return '未开始写入，请检查串口或校验位设置';
  if (port.receive_state !== 'Open') return label(port.receive_state);
  if (tx.transmit_state === 'writing' || tx.transmit_state === 'draining') return label(tx.transmit_state);
  if (!tx.send_ready) return tx.send_wait_reason ? label(tx.send_wait_reason) : '等待发送条件';
  return candidateSummary(port) + (tx.change_pending && tx.send_on_change
    ? '，等待串口空闲'
    : '，等待发送周期和串口空闲');
}

export function inputMode(port: CommunicationPort) {
  const tx = port.transmit;
  if (!tx) return '未配置发送';
  if (tx.tx_result_unknown || tx.transmit_state === 'uncertain') return '结果未知，暂停写入';
  if (!port.enabled || !tx.transmit_enabled) return '发送已停用';
  if (tx.send_wait_reason === 'maintenance') return '维护中，暂停写入及发送';
  if (tx.input_mode === 'atomic') return '仅允许整包提交';
  if (tx.single_write_allowed === false) return '当前不可单点写入';
  return tx.input_mode === 'individual' ? '允许单点写入' : '写入模式未确认';
}

export function inputRevision(revision?: number | null) {
  if (revision == null) return '下级未提供';
  return Number.isSafeInteger(revision) && revision >= 0 ? String(revision) : '无法精确显示';
}

export function inputSource(point: CommunicationPoint, stale: boolean) {
  if (point.direction !== 'tx') return '';
  if (point.quality === 'Good') return stale ? '快照中的客户端输入' : '客户端输入';
  if (['Waiting', 'WaitingForData', 'WaitingValue'].includes(point.quality)) return '未写入 · 占位值';
  return point.source_timestamp ? '保留输入 · 请核对质量' : '输入来源未确认';
}

export function inputCoverage(port: CommunicationPort) {
  const tx = port.transmit;
  if (!tx) return '未配置发送';
  const expiry = tx.input_expiry_enabled ? `过期 ${tx.stale_inputs} 项` : '已写入值不过期';
  return `客户端已写入 ${tx.received_inputs}/${tx.required_inputs}，缺失 ${tx.missing_inputs} 项，${expiry}`;
}

export function inputPolicy(port: CommunicationPort) {
  const policy = port.transmit?.missing_input_policy;
  if (policy === 'require_complete') return '必须写齐全部输入，缺失时不会发送。';
  if (policy === 'fill_normal') return '默认补齐项仅用于组包。1→9 使用历史样本，可能含故障码。9→1 楼宇补正常，其余补零。补齐值不代表实测状态。';
  return policy ? '未识别的输入策略，请核对下级配置。' : '';
}

export function pendingFills(port: CommunicationPort) {
  const tx = port.transmit;
  return tx && candidateReady(port)
    ? tx.filled_inputs == null ? '下级未提供' : tx.filled_inputs + ' 项'
    : '尚未就绪';
}

export function pointAccess(point: CommunicationPoint, port: CommunicationPort, stale: boolean) {
  if (point.direction === 'rx') return '只读接收';
  if (stale) return '写入状态待确认';
  const mode = inputMode(port);
  return mode === '允许单点写入' && !point.writable ? '当前不可单点写入' : mode;
}

export function managerName(name: string) {
  return /^(DATA|RcdSync)\./.test(name) ? name.replaceAll('.', '_') : name;
}
