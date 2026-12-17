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
});
