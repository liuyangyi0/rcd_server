import { describe, expect, it } from 'vitest';
import { stateLabel, statusCodeHex, statusCodeLabel } from './labels';

describe('OPC UA status labels', () => {
  it('translates calculation communication quality', () => {
    expect(statusCodeLabel(statusCodeHex(0x80310000))).toContain('通信中断');
    expect(statusCodeLabel(statusCodeHex(0x80310000))).toContain('BadNoCommunication');
  });

  it('describes Good severity with the lower notification overflow bit', () => {
    const label = statusCodeLabel(statusCodeHex(0x00000080));
    expect(label).toContain('正常');
    expect(label).toContain('Good');
    expect(label).toContain('通知队列溢出');
  });

  it('translates the internal command completion state', () => {
    expect(stateLabel('Received')).toBe('成功');
    expect(stateLabel('CommandPending')).toBe('命令执行中');
    expect(stateLabel('Degraded')).toBe('降级');
    expect(stateLabel('Healthy')).toBe('正常');
    expect(stateLabel('domestic')).toBe('国产');
    expect(stateLabel('legacy_russian')).toBe('俄供');
    expect(stateLabel('never_queried')).toBe('未查询');
  });
});
