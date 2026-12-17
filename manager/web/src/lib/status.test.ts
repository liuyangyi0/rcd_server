import { describe, expect, it } from 'vitest';
import type { Source } from '../api/types';
import { formatPointType, generateStableId, normalizeOpcEndpointInput, validateOpcEndpoint } from './format';
import { catalogStateLabel, commandOperationLabel, conflictKindLabel, kindLabel, securityLabel } from './labels';
import { connectionBadgeState, isActiveState, isBadStatus, sourceHealth, sourceHealthLabel, statusTone } from './status';

const makeSource = (overrides: Partial<Source> = {}): Source => ({
  id: 'source-a',
  name: '主网关 A',
  groupId: 'group-a',
  endpoint: 'opc.tcp://127.0.0.1:4840',
  securityPolicy: 'None',
  securityMode: 'None',
  hasPassword: false,
  enabled: true,
  connectionState: 'Connected',
  sessionState: 'Active',
  subscriptionState: 'Active',
  catalogState: 'Ready',
  selectable: true,
  catalogConflicts: [],
  variableCount: 31,
  methodCount: 1,
  statusCodeCounts: {},
  reconnectCount: 0,
  monitoredCount: 31,
  goodPoints: 31,
  badPoints: 0,
  totalPoints: 31,
  revision: 1,
  ...overrides,
});

describe('source status and industrial labels', () => {
  it('returns disabled for disabled sources so they are never counted as abnormal', () => {
    const disabled = makeSource({ enabled: false, connectionState: 'Disconnected', badPoints: 10 });
    expect(sourceHealth(disabled)).toBe('disabled');
    expect(sourceHealthLabel(disabled)).toBe('已停用');
    expect(connectionBadgeState('Disconnected', false)).toBe('disabled');
  });

  it('flags connected sources with badPoints > 0 as warning (点位降级) instead of green', () => {
    const degraded = makeSource({ goodPoints: 1, badPoints: 30, totalPoints: 31 });
    expect(sourceHealth(degraded)).toBe('warning');
    expect(sourceHealthLabel(degraded)).toBe('点位降级');

    const healthy = makeSource({ goodPoints: 31, badPoints: 0, totalPoints: 31 });
    expect(sourceHealth(healthy)).toBe('good');
    expect(sourceHealthLabel(healthy)).toBe('正常');
  });

  it('treats connected active sources with Cached catalogs and 0 bad points as healthy', () => {
    expect(isActiveState('Active')).toBe(true);
    expect(isActiveState('Running')).toBe(true);
    expect(isActiveState('Inactive')).toBe(false);
    expect(sourceHealth(makeSource({ catalogState: 'Cached' }))).toBe('good');
    expect(sourceHealth(makeSource({ connectionState: 'Disconnected', catalogState: 'Cached' }))).toBe('bad');
    expect(sourceHealth(makeSource({ catalogState: 'CatalogConflict' }))).toBe('bad');
    expect(sourceHealth(makeSource({ catalogState: 'Cached', lastError: 'BadNoCommunication' }))).toBe('bad');
  });

  it('ties connectionBadgeState strictly to connectionState', () => {
    expect(connectionBadgeState('Connected', true)).toBe('good');
    expect(connectionBadgeState('Connecting', true)).toBe('warning');
    expect(connectionBadgeState('Disconnected', true)).toBe('bad');
  });

  it('does not report a connected source as healthy when Session or subscription is inactive', () => {
    expect(sourceHealth(makeSource({ sessionState: 'Inactive' }))).toBe('bad');
    expect(sourceHealth(makeSource({ subscriptionState: 'Inactive' }))).toBe('bad');
    expect(sourceHealth(makeSource({ subscriptionState: 'Creating' }))).toBe('warning');
  });

  it('classifies Good, Uncertain, Unknown, and Bad status codes accurately', () => {
    expect(isBadStatus('Good')).toBe(false);
    expect(isBadStatus('0x00000000')).toBe(false);
    expect(statusTone('Good')).toBe('good');

    expect(isBadStatus('BadNoCommunication')).toBe(true);
    expect(isBadStatus('0x80010000')).toBe(true);
    expect(isBadStatus('0xC0010000')).toBe(true);

    expect(isBadStatus('0x40920000')).toBe(true);
    expect(statusTone('UncertainInitialValue')).toBe('warning');
    expect(statusTone('0x40920000')).toBe('warning');

    expect(isBadStatus('Unknown')).toBe(true);
    expect(statusTone('Unknown')).toBe('unknown');
  });

  it('translates all 6 catalog conflict kinds, command operations, and new operational alarm kinds', () => {
    expect(conflictKindLabel('CrossGroupDuplicate')).toBe('跨分组重复点位');
    expect(conflictKindLabel('DuplicateNode')).toBe('同源重复点位');
    expect(conflictKindLabel('TypeMismatch')).toBe('数据类型不一致');
    expect(conflictKindLabel('MethodSignature')).toBe('控制方法签名无效');
    expect(conflictKindLabel('CommandVariable')).toBe('写点命令类型无效');
    expect(conflictKindLabel('UpstreamRejected')).toBe('上级地址空间拒绝发布');
    expect(commandOperationLabel('Write')).toBe('写点下发');
    expect(commandOperationLabel('Call')).toBe('方法调用');
    expect(kindLabel('source.point_quality')).toBe('点位质量异常');
    expect(kindLabel('source.data_stale')).toBe('数据更新停滞');
  });

  it('normalizes bare IP/host endpoints and generates compliant ASCII IDs', () => {
    expect(normalizeOpcEndpointInput('10.10.1.21')).toBe('opc.tcp://10.10.1.21:4840/');
    expect(normalizeOpcEndpointInput('10.10.1.21:4841')).toBe('opc.tcp://10.10.1.21:4841/');
    expect(normalizeOpcEndpointInput('OPC.TCP://10.10.1.21:4840/UA')).toBe('opc.tcp://10.10.1.21:4840/UA');
    expect(validateOpcEndpoint('10.10.1.21').valid).toBe(true);
    expect(validateOpcEndpoint('0.0.0.0:4840').valid).toBe(false);
    expect(validateOpcEndpoint('http://10.10.1.21:8080').valid).toBe(false);
    expect(validateOpcEndpoint('10.10.1.21:99999').valid).toBe(false);

    expect(generateStableId('group', '一号机消防系统', [])).toBe('group-1');
    expect(generateStableId('group', '一号机消防系统', ['group-1'])).toBe('group-2');
    expect(generateStableId('source', '备采集网关 B', [])).toBe('source-b');
    expect(generateStableId('group', 'Fire Panel A', [])).toBe('fire-panel-a');
    expect(generateStableId('group', 'Fire Panel A', ['fire-panel-a'])).toBe('fire-panel-a-1');
  });

  it('tightens OPC endpoint validation for IPv6, full-width colons, spaces, all-zero addresses, and non-ASCII hosts', () => {
    expect(validateOpcEndpoint('10.10.1.21：4840').valid).toBe(false);
    expect(validateOpcEndpoint('10.10.1.21：4840').error).toContain('全角冒号');
    expect(validateOpcEndpoint('10.10.1.21 4840').valid).toBe(false);
    expect(validateOpcEndpoint('10.10.1.21 4840').error).toContain('空格');
    expect(validateOpcEndpoint('中文主机:4840').valid).toBe(false);
    expect(validateOpcEndpoint('999.1.2.3:4840').valid).toBe(false);
    expect(validateOpcEndpoint('[::]:4840').valid).toBe(false);
    expect(validateOpcEndpoint('[::0]:4840').valid).toBe(false);
    expect(validateOpcEndpoint('[0:0:0:0:0:0:0:0]:4840').valid).toBe(false);
    expect(validateOpcEndpoint('::0').valid).toBe(false);
    expect(validateOpcEndpoint('[not-ipv6]:4840').valid).toBe(false);
    expect(validateOpcEndpoint('opc.tcp://::1:4840').valid).toBe(false);
    expect(validateOpcEndpoint('opc.tcp://::1:4840').error).toContain('方括号');

    expect(validateOpcEndpoint('::1')).toEqual({ valid: true, normalized: 'opc.tcp://[::1]:4840/' });
    expect(validateOpcEndpoint('fe80::1')).toEqual({ valid: true, normalized: 'opc.tcp://[fe80::1]:4840/' });
    expect(validateOpcEndpoint('[::1]:4841')).toEqual({ valid: true, normalized: 'opc.tcp://[::1]:4841/' });
    expect(validateOpcEndpoint('plc-01.plant.local:4840')).toEqual({ valid: true, normalized: 'opc.tcp://plc-01.plant.local:4840/' });
  });

  it('avoids double-prefixing 点表 in catalogStateLabel and uses clear security/type labels', () => {
    expect(catalogStateLabel('CatalogConflict')).toBe('点表冲突');
    expect(catalogStateLabel('Ready')).toBe('点表就绪');
    expect(catalogStateLabel('Discovering')).toBe('点表扫描中');
    expect(securityLabel('None', 'None')).toBe('不加密');
    expect(securityLabel('Basic256Sha256', 'SignAndEncrypt')).toBe('加密通信 (Basic256Sha256)');
    expect(formatPointType('Unknown', -1, 'Variable')).toBe('未知类型');
    expect(formatPointType('', -1, 'Variable')).toBe('未知类型');
  });
});
