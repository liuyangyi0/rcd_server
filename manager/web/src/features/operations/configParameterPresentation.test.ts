import { describe, expect, it } from 'vitest';
import type { ConfigField } from '../../api/operations';
import { parameterInactiveReason, parameterOption, parameterPresentation } from './configParameterPresentation';

function syncField(port: number, leaf: string, value: number | boolean | string): ConfigField {
  return { path: ['ports', port, 'synchronization', leaf], key: `ports.${port + 1}.synchronization.${leaf}`,
    label: leaf, hint: '', kind: typeof value === 'boolean' ? 'boolean' : typeof value === 'number' ? 'integer' : 'string',
    value, options: [], inherited: false, readonly: false };
}

describe('synchronization parameter presentation', () => {
  it('shows the configurable header gap in common synchronization settings', () => {
    const field = { ...syncField(0, 'first_byte_gap_ms', 50), label: '首字节发送间隔（ms）', hint: '默认50，范围5–500' };
    expect(parameterPresentation(field)).toMatchObject({ common: true, group: '同步发送', label: field.label, hint: field.hint });
  });
  it('does not relabel unrelated enabled fields as serial switches', () => {
    const logging = { ...syncField(0, 'enabled', false), path: ['logging', 'http_push', 'enabled'], key: 'logging.http_push.enabled', label: '启用日志推送' };
    expect(parameterPresentation(logging)).toMatchObject({ label: '启用日志推送', group: '日志', common: false });
    expect(parameterPresentation({ ...logging, path: ['ports', 0, 'tasks', 0, 'enabled'], key: 'ports.1.tasks.1.enabled' })).toMatchObject({ label: '接收数据', group: '通信角色与启停', common: true });
  });
  it('labels all parity choices consistently for lowercase communication and original acquisition settings', () => {
    const field={...syncField(0,'parity','space'),path:['ports',0,'parity']};
    for(const [key,label] of [['none','N / None'],['odd','O / Odd'],['even','E / Even'],['mark','M / Mark'],['space','S / Space']]) {
      expect(parameterOption(field,key)).toContain(label);
      expect(parameterOption(field,key[0].toUpperCase()+key.slice(1))).toContain(label);
    }
  });
  it('scopes the inactive expiry setting to the same physical port', () => {
    const a = syncField(0, 'snapshot_max_age_ms', 15000);
    const b = syncField(1, 'snapshot_max_age_ms', 15000);
    const enabledA = syncField(0, 'input_expiry_enabled', false);
    const enabledB = syncField(1, 'input_expiry_enabled', true);
    const fields = [a, b, enabledA, enabledB];
    expect(parameterInactiveReason(a, fields, {})).toContain('已关闭');
    expect(parameterInactiveReason(b, fields, {})).toBe('');
    expect(parameterInactiveReason(a, fields, { [enabledA.key]: 'true' })).toBe('');
    expect(parameterInactiveReason(b, fields, { [enabledB.key]: 'false' })).toContain('已关闭');
    expect(parameterInactiveReason(a, [a], {})).toBe('');
  });

  it('keeps every policy in common settings and spells out the effect of each choice', () => {
    for (const leaf of ['send_on_change', 'missing_input_policy', 'input_expiry_enabled']) {
      expect(parameterPresentation(syncField(0, leaf, false))).toMatchObject({ group: '同步发送', common: true });
    }
    expect(parameterOption(syncField(0, 'send_on_change', false), false)).toBe('仅按周期发送');
    expect(parameterOption(syncField(0, 'send_on_change', true), true)).toContain('并保留周期发送');
    expect(parameterOption(syncField(0, 'missing_input_policy', 'fill_normal'), 'fill_normal')).toBe('按发送方向补齐默认数据');
    expect(parameterOption(syncField(0, 'input_expiry_enabled', false), false)).toBe('不检查有效期');
  });

  it('maps acquisition http_push.batch_interval_ms, duplicate_to_stderr, server section, serial.baud_rate, and Chinese option labels', () => {
    const batchInterval: ConfigField = {
      path: ['logging', 'http_push', 'batch_interval_ms'],
      key: 'logging.http_push.batch_interval_ms',
      label: 'logging.http_push.batch_interval_ms',
      hint: '',
      kind: 'integer',
      value: 500,
      options: [],
      inherited: true,
      readonly: false,
    };
    expect(parameterPresentation(batchInterval)).toMatchObject({ label: '日志上传间隔（ms）', group: '日志', common: false });

    const legacyFlushInterval: ConfigField = {
      ...batchInterval,
      path: ['logging', 'http_push', 'flush_interval_ms'],
      key: 'logging.http_push.flush_interval_ms',
      label: 'logging.http_push.flush_interval_ms',
    };
    expect(parameterPresentation(legacyFlushInterval)).toMatchObject({ label: '日志上传间隔（ms）', group: '日志', common: false });

    const stderrMirror: ConfigField = {
      path: ['logging', 'duplicate_to_stderr'],
      key: 'logging.duplicate_to_stderr',
      label: 'logging.duplicate_to_stderr',
      hint: '',
      kind: 'string',
      value: 'none',
      options: ['none', 'error', 'warn', 'info', 'debug', 'trace', 'all'],
      inherited: true,
      readonly: false,
    };
    expect(parameterPresentation(stderrMirror)).toMatchObject({ label: '标准错误镜像级别', group: '日志', common: false });
    expect(parameterOption(stderrMirror, 'none')).toContain('关闭');
    expect(parameterOption(stderrMirror, 'warn')).toContain('警告');

    const acqBaud: ConfigField = {
      path: ['serial', 'baud_rate'],
      key: 'serial.baud_rate',
      label: '全局默认波特率（兼容字段，未生效）',
      hint: '',
      kind: 'integer',
      value: 9600,
      options: [],
      inherited: false,
      readonly: true,
    };
    expect(parameterPresentation(acqBaud)).toMatchObject({ group: '串口与通信', common: false });
    expect(parameterPresentation({ ...acqBaud, readonly: false })).toMatchObject({ group: '串口与通信', common: false });
    expect(parameterPresentation({ ...acqBaud, label: '波特率', readonly: false })).toMatchObject({
      label: '全局默认波特率（兼容字段，未生效）',
      group: '串口与通信',
      common: false,
    });

    const commBaud: ConfigField = {
      path: ['ports', 0, 'baud_rate'],
      key: 'ports.1.baud_rate',
      label: '波特率',
      hint: '',
      kind: 'integer',
      value: 9600,
      options: [],
      inherited: false,
      readonly: false,
    };
    expect(parameterPresentation(commBaud)).toMatchObject({ group: '串口与通信', common: true });

    const runOn: ConfigField = {
      path: ['server', 'run_on'],
      key: 'server.run_on',
      label: '本机部署角色',
      hint: '',
      kind: 'string',
      value: 'primary',
      options: ['primary', 'secondary'],
      inherited: false,
      readonly: false,
    };
    const currentRun: ConfigField = { ...runOn, path: ['server', 'current_run'], key: 'server.current_run', label: '串口轮询主备角色' };
    expect(parameterPresentation(runOn)).toMatchObject({ group: '主备与网络', common: false });
    expect(parameterOption(runOn, 'primary')).toContain('主机');
    expect(parameterOption(runOn, 'secondary')).toContain('备机');
    expect(parameterOption(currentRun, 'primary')).toContain('主动轮询');
    expect(parameterOption(currentRun, 'secondary')).toContain('被动监听');

    const dataBits: ConfigField = { ...acqBaud, path: ['serial', 'data_bits'], key: 'serial.data_bits', kind: 'string', value: 'Eight', readonly: false };
    const stopBits: ConfigField = { ...acqBaud, path: ['serial', 'stop_bits'], key: 'serial.stop_bits', kind: 'string', value: 'One', readonly: false };
    const logLevel: ConfigField = { ...stderrMirror, path: ['logging', 'level'], key: 'logging.level', value: 'warn,rcd_server=info' };
    expect(parameterOption(dataBits, 'Five')).toBe('5 位（Five）');
    expect(parameterOption(dataBits, 'Eight')).toBe('8 位（Eight）');
    expect(parameterOption(stopBits, 'One')).toBe('1 位（One）');
    expect(parameterOption(stopBits, 'Two')).toBe('2 位（Two）');
    expect(parameterOption(logLevel, 'warn,rcd_server=info')).toContain('常规运行信息');
    expect(parameterOption(logLevel, 'warn,rcd_server=debug')).toContain('调试日志');
  });
});
