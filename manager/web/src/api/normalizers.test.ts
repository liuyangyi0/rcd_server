import { describe, expect, it } from 'vitest';
import { formatDuration, formatPointType } from '../lib/format';
import { statusCodeLabel, statusCodeTitle } from '../lib/labels';
import {
  normalizeAcknowledgeAllAlarms,
  normalizeAlarm,
  normalizeCommand,
  normalizeGroup,
  normalizeGroupSwitchResult,
  normalizeHealth,
  normalizeOverview,
  normalizePage,
  normalizePoint,
  normalizeSession,
  normalizeSource,
  normalizeSourceProbe,
  normalizeSystemInfo,
} from './normalizers';

describe('API normalizers', () => {
  it('maps /healthz checks and overall health status', () => {
    const health = normalizeHealth({
      ok: false,
      status: 'unhealthy',
      time: '2026-08-25T01:00:00Z',
      checks: { database: 'ok', upstream_catalog: 'failed to reconcile' },
    });
    expect(health.ok).toBe(false);
    expect(health.checks.database).toBe('ok');
    expect(health.checks.upstream_catalog).toBe('failed to reconcile');
  });

  it('maps the concrete Go session route and metadata shape', () => {
    const session = normalizeSession({
      id: 's-1',
      activated_at: '2026-08-24T01:00:00Z',
      last_seen_at: '2026-08-24T01:01:00Z',
      attached: false,
      security_policy: 'Basic256Sha256',
      security_mode: 'SignAndEncrypt',
      auth_mechanism: 'UserName',
      user_id: 'scada',
      subscription_count: 2,
      monitored_item_count: 120,
      timeout_ms: 60000,
      routes: { fire: { group_id: 'fire', source_id: 'rcd-a-02', revision: 7 } },
      client_name: '中控 SCADA',
      client_application_uri: 'urn:test:scada',
      remote_address: '10.0.0.5:50000',
    });
    expect(session.clientName).toBe('中控 SCADA');
    expect(session.clientApplicationUri).toBe('urn:test:scada');
    expect(session.authMechanism).toBe('UserName');
    expect(session.attached).toBe(false);
    expect(session.subscriptionCount).toBe(2);
    expect(session.monitoredItemCount).toBe(120);
    expect(session.selectedSources.fire).toBe('rcd-a-02');
    expect(session.routeRevisions.fire).toBe(7);
  });

  it('maps nested catalog node, source_ids, writable, arguments, rawStatusCode, and effectiveTimestamp fallback', () => {
    const point = normalizePoint({
      group_id: 'fire',
      source_ids: ['rcd-a-01', 'rcd-a-02'],
      selected_source_id: 'rcd-a-01',
      source_present: true,
      node: {
        key: { namespace_uri: 'urn:SerialServer', identifier: 'KKS-001' },
        browse_name: '1号主变温度',
        parent_path: 'Device1/Temp',
        data_type: 'Float',
        value_rank: 1,
        writable: true,
        retired: false,
      },
      sample: {
        type: 'Float',
        value: [12.5, 13.0],
        status_code: 0x80310000,
        server_timestamp: '2026-08-24T01:00:05Z',
        received_at: '2026-08-24T01:00:06Z',
      },
    });
    expect(point.nodeId).toBe('KKS-001');
    expect(point.browseName).toBe('1号主变温度');
    expect(point.parentPath).toBe('Device1/Temp');
    expect(point.writable).toBe(true);
    expect(point.valueRank).toBe(1);
    expect(point.sourceIds).toEqual(['rcd-a-01', 'rcd-a-02']);
    expect(point.statusCode).toBe('BadNoCommunication');
    expect(point.rawStatusCode).toBe('0x80310000');
    expect(point.effectiveTimestamp).toBe('2026-08-24T01:00:05Z');
    expect(formatPointType(point.dataType, point.valueRank, point.nodeClass)).toBe('Float[]');
    expect(statusCodeLabel(point.statusCode)).toBe('通信中断');
    expect(statusCodeTitle(point.statusCode, point.rawStatusCode)).toBe('通信中断（BadNoCommunication · 0x80310000）');
  });

  it('preserves Method node class and formats method argument signatures', () => {
    const point = normalizePoint({
      group_id: 'fire',
      node: {
        key: { identifier: 'COM1_SendCommand' },
        class: 'Method',
        browse_name: 'COM1_SendCommand',
        input_arguments: [{ name: 'HexData', data_type: 'String', value_rank: -1 }],
        output_arguments: [{ name: 'Result', data_type: 'String', value_rank: -1 }],
      },
      sample: { status_code: 0x80320000 },
    });
    expect(point.nodeClass).toBe('Method');
    expect(formatPointType(point.dataType, point.valueRank, point.nodeClass, point.inputArguments, point.outputArguments))
      .toBe('控制方法 (HexData -> Result)');
  });

  it('maps command telemetry including payload_preview, response, client_name, and duration', () => {
    const command = normalizeCommand({
      id: 'cmd-1',
      started_at: '2026-08-25T03:00:00.000Z',
      finished_at: '2026-08-25T03:00:00.091Z',
      kind: 'Write',
      state: 'Failed',
      status_code: 0x800a0000,
      payload_preview: 'AA5501',
      response: 'ERR',
      client_name: 'SCADA-1',
      remote_address: '10.0.0.5',
    });
    expect(command.durationMs).toBe(91);
    expect(command.statusCode).toBe('BadTimeout');
    expect(command.rawStatusCode).toBe('0x800A0000');
    expect(command.payloadPreview).toBe('AA5501');
    expect(command.response).toBe('ERR');
    expect(command.clientName).toBe('SCADA-1');
    expect(command.remoteAddress).toBe('10.0.0.5');
  });

  it('converts limit and offset into a UI page', () => {
    const result = normalizePage({ items: [{ id: 1 }], total: 101, limit: 50, offset: 100 }, (item) => item);
    expect(result.page).toBe(3);
    expect(result.pageSize).toBe(50);
    expect(result.total).toBe(101);
  });

  it('maps overview telemetry including last_lower_data_at, pending_commands, catalog_conflicts, and uptime', () => {
    const overview = normalizeOverview({
      group_count: 2,
      source_count: 6,
      connected_sources: 5,
      point_count: 10633,
      good_points: 10600,
      bad_points: 33,
      pending_commands: 1,
      catalog_conflicts: 2,
      session_count: 2,
      started_at: '2026-08-25T00:00:00Z',
      system_time: '2026-08-25T01:02:03Z',
      last_lower_data_at: '2026-08-25T01:02:01Z',
    });
    expect(overview.groupCount).toBe(2);
    expect(overview.pendingCommands).toBe(1);
    expect(overview.catalogConflicts).toBe(2);
    expect(overview.lastLowerDataAt).toBe('2026-08-25T01:02:01Z');
    expect(overview.uptimeSeconds).toBe(3723);
    expect(formatDuration(overview.uptimeSeconds)).toBe('01:02:03');
  });

  it('maps Group CommandPending status and member_source_ids, plus batch switch result', () => {
    const group = normalizeGroup({
      id: 'fire',
      name: '消防',
      status: 'CommandPending',
      member_source_ids: ['rcd-1', 'rcd-2'],
      pending_commands: 1,
      revision: 3,
    });
    expect(group.rawStatus).toBe('CommandPending');
    expect(group.status).toBe('warning');
    expect(group.memberSourceIds).toEqual(['rcd-1', 'rcd-2']);
    expect(group.sourceCount).toBe(2);

    const switchRes = normalizeGroupSwitchResult({
      group: { id: 'fire', name: '消防', default_source_id: 'rcd-2', revision: 4, status: 'Healthy' },
      updated_default: true,
      switched_sessions: 3,
      session_ids: ['s1', 's2', 's3'],
    });
    expect(switchRes.switchedSessions).toBe(3);
    expect(switchRes.group.defaultSourceId).toBe('rcd-2');

    const ackAll = normalizeAcknowledgeAllAlarms({ acknowledged_count: 5 });
    expect(ackAll.acknowledgedCount).toBe(5);
  });

  it('preserves extended source telemetry including latency, counts, timestamps, and status_code_counts', () => {
    const source = normalizeSource({
      id: 'rcd-a-01',
      group_id: 'fire',
      username: 'operator',
      has_password: true,
      enabled: true,
      catalog_state: 'CatalogConflict',
      connected_at: '2026-08-25T00:00:00Z',
      last_probe_latency_ms: 18,
      variable_count: 120,
      method_count: 4,
      status_code_counts: { '0x00000000': 115, '0x80310000': 5 },
      catalog_conflicts: [{
        kind: 'TypeMismatch', group_id: 'fire', identifier: 'KKS-001',
        source_ids: ['rcd-a-01', 'rcd-a-02'], message: 'data type differs',
      }],
    });
    expect(source.lastProbeLatencyMs).toBe(18);
    expect(source.variableCount).toBe(120);
    expect(source.methodCount).toBe(4);
    expect(source.statusCodeCounts['0x80310000']).toBe(5);
    expect(source.selectable).toBe(false);
  });

  it('normalizes operational alarm, source probe, and extended system diagnostics', () => {
    const alarm = normalizeAlarm({
      id: 4, source_id: 'rcd-a', kind: 'source.point_quality', severity: 'Warning', state: 'Open',
      occurrences: 3, opened_at: '2026-08-25T01:00:00Z', updated_at: '2026-08-25T01:02:00Z', revision: 2,
    });
    expect(alarm).toMatchObject({ id: 4, sourceId: 'rcd-a', kind: 'source.point_quality', occurrences: 3, revision: 2 });

    const probe = normalizeSourceProbe({
      source_id: 'rcd-a', ok: true, endpoint_count: 2, variable_count: 31, method_count: 1,
      duration_ms: 125, tested_at: '2026-08-25T01:00:00Z', stages: [{ name: 'DiscoverEndpoints', ok: true, duration_ms: 20 }],
    });
    expect(probe).toMatchObject({ sourceId: 'rcd-a', ok: true, endpointCount: 2, variableCount: 31 });

    const system = normalizeSystemInfo({
      opc_endpoint: 'opc.tcp://manager:4840',
      opc_listen: '0.0.0.0:4840',
      http_listen: '0.0.0.0:8080',
      http_allowed_hosts: ['10.10.1.5'],
      development: false,
      started_at: '2026-08-25T00:00:00Z',
      certificate: { error: 'certificate missing' },
      storage: { disk_free_bytes: 1024, max_audit_rows: 100000 },
      metrics: { goroutines: 20, dropped_event_notifications: 2 },
    });
    expect(system.opcListen).toBe('0.0.0.0:4840');
    expect(system.httpAllowedHosts).toEqual(['10.10.1.5']);
    expect(system.startedAt).toBe('2026-08-25T00:00:00Z');
    expect(system.certificate.error).toBe('certificate missing');
    expect(system.storage.diskFreeBytes).toBe(1024);
  });

  it('uses safe numeric fallbacks for empty strings, booleans, and null values', () => {
    const point = normalizePoint({ group_id: 'fire', node: { key: { identifier: 'KKS-1' } }, sample: { status_code: '' } });
    expect(point.statusCode).toBe('Unknown');

    const systemEmpty = normalizeSystemInfo({ storage: { disk_free_bytes: '' } });
    expect(systemEmpty.storage.diskFreeBytes).toBe(-1);

    const systemBool = normalizeSystemInfo({ storage: { disk_free_bytes: false } });
    expect(systemBool.storage.diskFreeBytes).toBe(-1);

    const alarm = normalizeAlarm({ id: 1, occurrences: '', revision: true, opened_at: '', updated_at: '' });
    expect(alarm.occurrences).toBe(1);
    expect(alarm.revision).toBe(0);
  });
});
