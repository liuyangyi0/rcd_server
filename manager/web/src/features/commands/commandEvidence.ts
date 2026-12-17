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

export function evidenceLabel(value: string) {
  return Object.hasOwn(reasons, value) ? reasons[value] : value || '未提供';
}

export function resendCount(sent: number) {
  return Math.max(0, sent - 1);
}
