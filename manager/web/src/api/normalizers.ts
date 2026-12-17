import type {
  AcknowledgeAllAlarmsResult,
  Alarm,
  CommandAudit,
  Group,
  GroupSwitchResult,
  HealthState,
  HealthStatus,
  ManagementAudit,
  Overview,
  PageResult,
  Point,
  PointArgument,
  ServiceState,
  Source,
  SourceEvent,
  SourceProbeResult,
  SystemInfo,
  UaSession,
} from './types';

type UnknownRecord = Record<string, unknown>;

function record(value: unknown): UnknownRecord {
  return value && typeof value === 'object' ? (value as UnknownRecord) : {};
}

function first(source: UnknownRecord, ...keys: string[]): unknown {
  for (const key of keys) {
    if (source[key] !== undefined && source[key] !== null) return source[key];
  }
  return undefined;
}

function text(value: unknown, fallback = ''): string {
  if (typeof value === 'string') return value;
  if (typeof value === 'number' || typeof value === 'boolean') return String(value);
  return fallback;
}

function number(value: unknown, fallback = 0): number {
  if (typeof value === 'number' && Number.isFinite(value)) return value;
  if (typeof value === 'string') {
    const trimmed = value.trim();
    if (trimmed === '') return fallback;
    const parsed = Number(trimmed);
    return Number.isFinite(parsed) ? parsed : fallback;
  }
  return fallback;
}

function optionalNumber(value: unknown): number | undefined {
  if (value === undefined || value === null) return undefined;
  if (typeof value === 'boolean') return undefined;
  if (typeof value === 'string' && value.trim() === '') return undefined;
  const parsed = Number(value);
  return Number.isFinite(parsed) ? parsed : undefined;
}

function bool(value: unknown, fallback = false): boolean {
  if (typeof value === 'boolean') return value;
  if (typeof value === 'number') return value !== 0;
  if (typeof value === 'string') return ['true', '1', 'yes'].includes(value.toLowerCase());
  return fallback;
}

function stringList(value: unknown): string[] {
  return Array.isArray(value) ? value.map((item) => text(item)).filter(Boolean) : [];
}

function unwrap(payload: unknown): unknown {
  const body = record(payload);
  return body.data ?? payload;
}

function serviceState(value: unknown): ServiceState {
  const normalized = text(value, 'unknown').toLowerCase();
  if (['running', 'started', 'healthy', 'ok'].includes(normalized)) return 'running';
  if (['starting', 'initializing'].includes(normalized)) return 'starting';
  if (['stopped', 'down'].includes(normalized)) return 'stopped';
  if (['degraded', 'warning'].includes(normalized)) return 'degraded';
  return 'unknown';
}

function healthState(value: unknown): HealthState {
  const normalized = text(value, 'unknown').toLowerCase();
  if (['good', 'healthy', 'normal', 'connected', 'running', 'ok'].includes(normalized)) return 'good';
  if (['bad', 'abnormal', 'error', 'failed', 'disconnected', 'offline'].includes(normalized)) return 'bad';
  if (['warning', 'degraded', 'waiting', 'commandpending'].includes(normalized)) return 'warning';
  if (normalized === 'disabled') return 'disabled';
  return 'unknown';
}

function timestamp(value: unknown): string | undefined {
  const result = text(value);
  return result || undefined;
}

export function normalizeHealth(payload: unknown): HealthStatus {
  const body = record(unwrap(payload));
  const rawChecks = record(first(body, 'checks'));
  const checks: Record<string, string> = {};
  for (const [key, value] of Object.entries(rawChecks)) {
    checks[key] = text(value);
  }
  const ok = bool(first(body, 'ok'), false);
  return {
    ok,
    status: text(first(body, 'status'), ok ? 'ok' : 'unhealthy'),
    time: timestamp(first(body, 'time')),
    checks,
  };
}

export function normalizeOverview(payload: unknown): Overview {
  const body = record(unwrap(payload));
  const downstream = record(first(body, 'downstream', 'sources'));
  const quality = record(first(body, 'data_quality', 'dataQuality', 'quality'));
  const selection = record(first(body, 'recent_selection', 'recentSelection'));
  const startedAt = timestamp(first(body, 'started_at', 'startedAt'));
  const systemTime = timestamp(first(body, 'system_time', 'systemTime'));
  const startedMs = startedAt ? new Date(startedAt).getTime() : Number.NaN;
  const systemMs = systemTime ? new Date(systemTime).getTime() : Number.NaN;
  const referenceMs = Number.isFinite(systemMs) ? systemMs : Date.now();
  const uptimeSeconds = Number.isFinite(startedMs)
    ? Math.max(0, Math.round((referenceMs - startedMs) / 1000))
    : number(first(body, 'uptime_seconds', 'uptimeSeconds', 'uptime'));
  const directSourceCount = number(first(body, 'source_count', 'sourceCount', 'total_sources', 'totalSources'));
  const directConnectedCount = number(first(body, 'connected_sources', 'connectedSources'));
  const directPointCount = number(first(body, 'point_count', 'pointCount', 'total_points', 'totalPoints'));
  const overviewQualityKnown = ['good', 'bad', 'good_points', 'goodPoints', 'bad_points', 'badPoints'].some(
    (key) => quality[key] !== undefined || body[key] !== undefined,
  );
  const deviating = optionalNumber(first(body, 'deviating_sessions', 'deviatingSessions'));
  return {
    managerState: first(body, 'manager_state', 'managerState', 'state', 'status') === undefined
      ? 'running'
      : serviceState(first(body, 'manager_state', 'managerState', 'state', 'status')),
    uptimeSeconds,
    opcEndpoint: text(first(body, 'opc_endpoint', 'opcEndpoint', 'endpoint'), '—'),
    groupCount: number(first(body, 'group_count', 'groupCount')),
    connectedSources: number(first(downstream, 'connected', 'connected_sources', 'connectedSources', 'good'), directConnectedCount),
    abnormalSources: number(first(downstream, 'abnormal', 'abnormal_sources', 'abnormalSources', 'bad'), Math.max(0, directSourceCount - directConnectedCount)),
    unknownSources: number(first(downstream, 'unknown', 'unknown_sources', 'unknownSources')),
    totalSources: number(first(downstream, 'total', 'total_sources', 'totalSources'), directSourceCount),
    goodPoints: number(first(quality, 'good', 'good_points', 'goodPoints'), number(first(body, 'good_points', 'goodPoints'))),
    badPoints: number(first(quality, 'bad', 'bad_points', 'badPoints'), number(first(body, 'bad_points', 'badPoints'))),
    totalPoints: number(first(quality, 'total', 'total_points', 'totalPoints'), directPointCount),
    qualityKnown: overviewQualityKnown,
    pendingCommands: number(first(body, 'pending_commands', 'pendingCommands')),
    catalogConflicts: number(first(body, 'catalog_conflicts', 'catalogConflicts')),
    recentSelectionAt: timestamp(first(selection, 'at', 'selected_at', 'selectedAt', 'last_selected_at', 'lastSelectedAt') ?? first(body, 'recent_selection_at', 'recentSelectionAt')),
    recentSelectionCount: number(first(selection, 'count', 'switch_count', 'switchCount'), number(first(body, 'recent_selection_count', 'recentSelectionCount'))),
    sessionCount: number(first(body, 'session_count', 'sessionCount', 'active_sessions', 'activeSessions', 'sessions')),
    deviatingSessions: deviating,
    subscriptionCount: number(first(body, 'subscription_count', 'subscriptionCount', 'subscriptions')),
    openAlarms: number(first(body, 'open_alarms', 'openAlarms')),
    unacknowledgedAlarms: number(first(body, 'unacknowledged_alarms', 'unacknowledgedAlarms')),
    version: text(first(body, 'version', 'build_version'), '—'),
    gitSha: text(first(body, 'git_sha', 'gitSha', 'commit'), '—'),
    startedAt,
    systemTime,
    lastLowerDataAt: timestamp(first(body, 'last_lower_data_at', 'lastLowerDataAt')),
    webApiState: text(first(body, 'web_api_state', 'webApiState'), '正常'),
  };
}

export function normalizeGroup(payload: unknown): Group {
  const body = record(payload);
  const points = record(first(body, 'points', 'point_quality', 'pointQuality'));
  const statusValue = first(body, 'status', 'health', 'selected_source_state', 'selectedSourceState');
  const memberSourceIds = stringList(first(body, 'member_source_ids', 'memberSourceIds'));
  const rawStatus = text(statusValue, 'Healthy');
  return {
    id: text(first(body, 'id', 'group_id', 'groupId')),
    name: text(first(body, 'name', 'display_name', 'displayName'), text(first(body, 'id', 'group_id', 'groupId'))),
    defaultSourceId: text(first(body, 'default_source_id', 'defaultSourceId')),
    selectedSourceId: text(first(body, 'selected_source_id', 'selectedSourceId')) || undefined,
    selectionRevision: number(first(body, 'selection_revision', 'selectionRevision', 'revision')),
    memberSourceIds,
    sourceCount: number(first(body, 'source_count', 'sourceCount', 'member_count', 'memberCount'), memberSourceIds.length),
    healthySources: optionalNumber(first(body, 'healthy_sources', 'healthySources')),
    goodPoints: number(first(points, 'good', 'good_points', 'goodPoints'), number(first(body, 'good_points', 'goodPoints'))),
    badPoints: number(first(points, 'bad', 'bad_points', 'badPoints'), number(first(body, 'bad_points', 'badPoints'))),
    totalPoints: number(first(points, 'total', 'total_points', 'totalPoints'), number(first(body, 'total_points', 'totalPoints'))),
    qualityKnown: ['good', 'bad', 'good_points', 'goodPoints', 'bad_points', 'badPoints'].some((key) => points[key] !== undefined || body[key] !== undefined),
    pendingCommandCount: number(first(body, 'pending_command_count', 'pendingCommandCount', 'pending_commands', 'pendingCommands')),
    lastSelectedAt: timestamp(first(body, 'last_selected_at', 'lastSelectedAt')),
    createdAt: timestamp(first(body, 'created_at', 'createdAt')),
    updatedAt: timestamp(first(body, 'updated_at', 'updatedAt')),
    status: healthState(statusValue),
    rawStatus,
  };
}

export function normalizeSource(payload: unknown): Source {
  const body = record(payload);
  const points = record(first(body, 'points', 'point_quality', 'pointQuality'));
  const rawConflicts = first(body, 'catalog_conflicts', 'catalogConflicts');
  const catalogConflicts = Array.isArray(rawConflicts)
    ? rawConflicts.map((value) => {
      const conflict = record(value);
      return {
        kind: text(first(conflict, 'kind')),
        groupId: text(first(conflict, 'group_id', 'groupId')),
        identifier: text(first(conflict, 'identifier')),
        sourceIds: stringList(first(conflict, 'source_ids', 'sourceIds')),
        message: text(first(conflict, 'message')),
      };
    })
    : [];
  const rawStatusCounts = record(first(body, 'status_code_counts', 'statusCodeCounts'));
  const statusCodeCounts: Record<string, number> = {};
  for (const [key, value] of Object.entries(rawStatusCounts)) {
    const count = optionalNumber(value);
    if (count !== undefined) statusCodeCounts[key] = count;
  }
  const enabled = bool(first(body, 'enabled'), true);
  const catalogState = text(first(body, 'catalog_state', 'catalogState'), 'Unknown');
  const explicitSelectable = first(body, 'selectable');
  const selectable = explicitSelectable !== undefined
    ? bool(explicitSelectable)
    : (enabled && ['ready', 'cached'].includes(catalogState.toLowerCase()));
  return {
    id: text(first(body, 'id', 'source_id', 'sourceId')),
    name: text(first(body, 'name', 'display_name', 'displayName'), text(first(body, 'id', 'source_id', 'sourceId'))),
    groupId: text(first(body, 'group_id', 'groupId')),
    endpoint: text(first(body, 'endpoint', 'endpoint_url', 'endpointUrl')),
    securityPolicy: text(first(body, 'security_policy', 'securityPolicy'), 'None'),
    securityMode: text(first(body, 'security_mode', 'securityMode'), 'None'),
    username: text(first(body, 'username')) || undefined,
    hasPassword: bool(first(body, 'has_password', 'hasPassword')),
    enabled,
    connectionState: text(first(body, 'connection_state', 'connectionState'), 'Unknown'),
    sessionState: text(first(body, 'session_state', 'sessionState'), 'Unknown'),
    subscriptionState: text(first(body, 'subscription_state', 'subscriptionState'), 'Unknown'),
    catalogState,
    selectable,
    catalogConflicts,
    lastDataAt: timestamp(first(body, 'last_data_at', 'lastDataAt', 'last_success_at', 'lastSuccessAt')),
    lastProbeAt: timestamp(first(body, 'last_probe_at', 'lastProbeAt')),
    lastProbeLatencyMs: optionalNumber(first(body, 'last_probe_latency_ms', 'lastProbeLatencyMs')),
    connectedAt: timestamp(first(body, 'connected_at', 'connectedAt')),
    disconnectedAt: timestamp(first(body, 'disconnected_at', 'disconnectedAt')),
    catalogDiscoveredAt: timestamp(first(body, 'catalog_discovered_at', 'catalogDiscoveredAt')),
    variableCount: number(first(body, 'variable_count', 'variableCount')),
    methodCount: number(first(body, 'method_count', 'methodCount')),
    statusCodeCounts,
    lastError: text(first(body, 'last_error', 'lastError')) || undefined,
    reconnectCount: number(first(body, 'reconnect_count', 'reconnectCount')),
    monitoredCount: number(first(body, 'monitored_count', 'monitoredCount', 'subscription_count', 'subscriptionCount')),
    goodPoints: number(first(points, 'good', 'good_points', 'goodPoints'), number(first(body, 'good_points', 'goodPoints'))),
    badPoints: number(first(points, 'bad', 'bad_points', 'badPoints'), number(first(body, 'bad_points', 'badPoints'))),
    totalPoints: number(first(points, 'total', 'total_points', 'totalPoints'), number(first(body, 'total_points', 'totalPoints', 'point_count', 'pointCount'))),
    qualityKnown: bool(first(body, 'quality_known', 'qualityKnown'), ['good', 'bad', 'good_points', 'goodPoints', 'bad_points', 'badPoints'].some((key) => points[key] !== undefined || body[key] !== undefined)),
    revision: number(first(body, 'revision', 'config_revision', 'configRevision')),
    createdAt: timestamp(first(body, 'created_at', 'createdAt')),
    updatedAt: timestamp(first(body, 'updated_at', 'updatedAt')),
  };
}

export function normalizeSession(payload: unknown): UaSession {
  const body = record(payload);
  const selected = record(first(body, 'selected_sources', 'selectedSources', 'routes'));
  const selectedSources: Record<string, string> = {};
  const routeRevisions: Record<string, number> = {};
  for (const [key, value] of Object.entries(selected)) {
    const route = record(value);
    selectedSources[key] = route.source_id !== undefined || route.sourceId !== undefined ? text(first(route, 'source_id', 'sourceId')) : text(value);
    routeRevisions[key] = number(first(route, 'revision'), 1);
  }
  const rawDeviations = first(body, 'deviations');
  return {
    id: text(first(body, 'id', 'session_id', 'sessionId')),
    clientName: text(first(body, 'client_name', 'clientName', 'application_name', 'applicationName', 'client_application_uri', 'clientApplicationURI'), '未命名上位机'),
    clientApplicationUri: text(first(body, 'client_application_uri', 'clientApplicationURI')) || undefined,
    remoteAddress: text(first(body, 'remote_address', 'remoteAddress', 'remote'), '—'),
    connectedAt: timestamp(first(body, 'connected_at', 'connectedAt', 'activated_at', 'activatedAt')),
    lastSeenAt: timestamp(first(body, 'last_seen_at', 'lastSeenAt')),
    attached: bool(first(body, 'attached'), true),
    securityPolicy: text(first(body, 'security_policy', 'securityPolicy')) || undefined,
    securityMode: text(first(body, 'security_mode', 'securityMode')) || undefined,
    authMechanism: text(first(body, 'auth_mechanism', 'authMechanism')) || undefined,
    userId: text(first(body, 'user_id', 'userId')) || undefined,
    subscriptionCount: number(first(body, 'subscription_count', 'subscriptionCount')),
    monitoredItemCount: number(first(body, 'monitored_item_count', 'monitoredItemCount')),
    timeoutMs: optionalNumber(first(body, 'timeout_ms', 'timeoutMs')),
    selectionRevision: number(first(body, 'selection_revision', 'selectionRevision', 'revision'), Math.max(1, ...Object.values(routeRevisions))),
    selectedSources,
    routeRevisions,
    deviations: Array.isArray(rawDeviations) ? stringList(rawDeviations) : undefined,
  };
}

function normalizeArguments(raw: unknown): PointArgument[] {
  if (!Array.isArray(raw)) return [];
  return raw.map((item) => {
    const arg = record(item);
    return {
      name: text(first(arg, 'name')),
      dataType: text(first(arg, 'data_type', 'dataType'), 'String'),
      valueRank: number(first(arg, 'value_rank', 'valueRank'), -1),
    };
  });
}

export function normalizePoint(payload: unknown): Point {
  const body = record(payload);
  const node = record(first(body, 'node'));
  const key = record(first(node, 'key'));
  const sample = record(first(body, 'sample'));
  const identifier = text(first(key, 'identifier', 'id'));
  const statusValue = first(sample, 'status_code', 'statusCode') ?? first(body, 'status_code', 'statusCode', 'status');
  const sourceTimestamp = timestamp(first(sample, 'source_timestamp', 'sourceTimestamp') ?? first(body, 'source_timestamp', 'sourceTimestamp'));
  const serverTimestamp = timestamp(first(sample, 'server_timestamp', 'serverTimestamp') ?? first(body, 'server_timestamp', 'serverTimestamp'));
  const receivedAt = timestamp(first(sample, 'received_at', 'receivedAt') ?? first(body, 'received_at', 'receivedAt'));
  const effectiveTimestamp = sourceTimestamp || serverTimestamp || receivedAt;
  const parsedStatus = parseStatusCode(statusValue);
  return {
    nodeId: text(first(body, 'node_id', 'nodeId', 'kks', 'id'), identifier),
    namespaceUri: text(first(key, 'namespace_uri', 'namespaceUri')) || undefined,
    browseName: text(first(body, 'browse_name', 'browseName', 'name'), text(first(node, 'browse_name', 'browseName'), identifier)),
    parentPath: text(first(node, 'parent_path', 'parentPath')) || undefined,
    nodeClass: text(first(body, 'node_class', 'nodeClass'), text(first(node, 'class', 'kind', 'node_class', 'nodeClass'), 'Variable')),
    groupId: text(first(body, 'group_id', 'groupId')),
    sourceIds: stringList(first(body, 'source_ids', 'sourceIds')),
    selectedSourceId: text(first(body, 'selected_source_id', 'selectedSourceId', 'source_id', 'sourceId')) || undefined,
    dataType: text(first(body, 'data_type', 'dataType'), text(first(node, 'data_type', 'dataType'), text(first(sample, 'type'), 'Unknown'))),
    valueRank: number(first(node, 'value_rank', 'valueRank'), number(first(body, 'value_rank', 'valueRank'), -1)),
    writable: bool(first(node, 'writable', 'is_writable'), bool(first(body, 'writable'))),
    inputArguments: normalizeArguments(first(node, 'input_arguments', 'inputArguments')),
    outputArguments: normalizeArguments(first(node, 'output_arguments', 'outputArguments')),
    value: first(sample, 'value') ?? first(body, 'value', 'display_value', 'displayValue'),
    statusCode: parsedStatus.name,
    rawStatusCode: parsedStatus.hex,
    sourceTimestamp,
    serverTimestamp,
    receivedAt,
    effectiveTimestamp,
    epoch: optionalNumber(first(sample, 'epoch')),
    sourcePresent: bool(first(body, 'source_present', 'sourcePresent', 'available_in_selected_source'), Object.keys(sample).length > 0),
    deleted: bool(first(body, 'deleted', 'retired', 'out_of_service', 'outOfService'), bool(first(node, 'retired'))),
  };
}

export function normalizeCommand(payload: unknown): CommandAudit {
  const body = record(payload);
  const rawStatus = first(body, 'status_code', 'statusCode');
  const createdAt = text(first(body, 'created_at', 'createdAt', 'started_at', 'startedAt'));
  const completedAt = timestamp(first(body, 'completed_at', 'completedAt', 'finished_at', 'finishedAt'));
  const explicitDuration = first(body, 'duration_ms', 'durationMs');
  let durationMs = explicitDuration === undefined ? undefined : optionalNumber(explicitDuration);
  if (durationMs === undefined && createdAt && completedAt) {
    const elapsed = new Date(completedAt).getTime() - new Date(createdAt).getTime();
    if (Number.isFinite(elapsed)) durationMs = Math.max(0, Math.round(elapsed));
  }
  const parsedStatus = rawStatus === undefined ? undefined : parseStatusCode(rawStatus);
  return {
    id: text(first(body, 'id', 'command_id', 'commandId')),
    createdAt,
    completedAt,
    timeoutAt: timestamp(first(body, 'timeout_at', 'timeoutAt')),
    sessionId: text(first(body, 'session_id', 'sessionId')) || undefined,
    groupId: text(first(body, 'group_id', 'groupId')),
    sourceId: text(first(body, 'source_id', 'sourceId')),
    port: text(first(body, 'port', 'port_id', 'portId')),
    operation: text(first(body, 'operation', 'method', 'kind'), 'Write'),
    result: text(first(body, 'result', 'status', 'state'), 'Unknown'),
    statusCode: parsedStatus?.name,
    rawStatusCode: parsedStatus?.hex,
    durationMs,
    error: text(first(body, 'error', 'last_error', 'lastError')) || undefined,
    payloadPreview: text(first(body, 'payload_preview', 'payloadPreview')) || undefined,
    response: text(first(body, 'response')) || undefined,
    clientName: text(first(body, 'client_name', 'clientName')) || undefined,
    remoteAddress: text(first(body, 'remote_address', 'remoteAddress')) || undefined,
  };
}

export function normalizeAlarm(payload: unknown): Alarm {
  const body = record(payload);
  return {
    id: number(first(body, 'id')),
    sourceId: text(first(body, 'source_id', 'sourceId')) || undefined,
    groupId: text(first(body, 'group_id', 'groupId')) || undefined,
    kind: text(first(body, 'kind')),
    severity: text(first(body, 'severity')),
    state: text(first(body, 'state')),
    message: text(first(body, 'message')),
    occurrences: number(first(body, 'occurrences'), 1),
    acknowledgedAt: timestamp(first(body, 'acknowledged_at', 'acknowledgedAt')),
    acknowledgedBy: text(first(body, 'acknowledged_by', 'acknowledgedBy')) || undefined,
    openedAt: text(first(body, 'opened_at', 'openedAt')),
    updatedAt: text(first(body, 'updated_at', 'updatedAt')),
    resolvedAt: timestamp(first(body, 'resolved_at', 'resolvedAt')),
    revision: number(first(body, 'revision')),
  };
}

export function normalizeSourceEvent(payload: unknown): SourceEvent {
  const body = record(payload);
  return {
    id: number(first(body, 'id')),
    sourceId: text(first(body, 'source_id', 'sourceId')),
    kind: text(first(body, 'kind')),
    previous: text(first(body, 'previous')) || undefined,
    current: text(first(body, 'current')),
    message: text(first(body, 'message')) || undefined,
    occurredAt: text(first(body, 'occurred_at', 'occurredAt')),
  };
}

export function normalizeManagementAudit(payload: unknown): ManagementAudit {
  const body = record(payload);
  return {
    id: number(first(body, 'id')),
    kind: text(first(body, 'kind')),
    actor: text(first(body, 'actor')),
    target: text(first(body, 'target')),
    revision: number(first(body, 'revision')),
    details: record(first(body, 'details')),
    occurredAt: text(first(body, 'occurred_at', 'occurredAt')),
  };
}

export function normalizeSourceProbe(payload: unknown): SourceProbeResult {
  const body = record(payload);
  const stages = first(body, 'stages');
  return {
    sourceId: text(first(body, 'source_id', 'sourceId')),
    endpoint: text(first(body, 'endpoint')),
    ok: bool(first(body, 'ok')),
    error: text(first(body, 'error')) || undefined,
    endpointCount: number(first(body, 'endpoint_count', 'endpointCount')),
    namespaceCount: number(first(body, 'namespace_count', 'namespaceCount')),
    variableCount: number(first(body, 'variable_count', 'variableCount')),
    methodCount: number(first(body, 'method_count', 'methodCount')),
    durationMs: number(first(body, 'duration_ms', 'durationMs')),
    testedAt: text(first(body, 'tested_at', 'testedAt')),
    stages: Array.isArray(stages)
      ? stages.map((value) => {
        const stage = record(value);
        return {
          name: text(first(stage, 'name')),
          ok: bool(first(stage, 'ok')),
          message: text(first(stage, 'message')) || undefined,
          durationMs: number(first(stage, 'duration_ms', 'durationMs')),
        };
      })
      : [],
  };
}

export function normalizeGroupSwitchResult(payload: unknown): GroupSwitchResult {
  const body = record(unwrap(payload));
  return {
    group: normalizeGroup(first(body, 'group')),
    updatedDefault: bool(first(body, 'updated_default', 'updatedDefault')),
    switchedSessions: number(first(body, 'switched_sessions', 'switchedSessions')),
    sessionIds: stringList(first(body, 'session_ids', 'sessionIds')),
  };
}

export function normalizeAcknowledgeAllAlarms(payload: unknown): AcknowledgeAllAlarmsResult {
  const body = record(unwrap(payload));
  return {
    acknowledgedCount: number(first(body, 'acknowledged_count', 'acknowledgedCount')),
  };
}

export function normalizeSystemInfo(payload: unknown): SystemInfo {
  const body = record(payload);
  const certificate = record(first(body, 'certificate'));
  const storage = record(first(body, 'storage'));
  const metrics = record(first(body, 'metrics'));
  const timeouts = record(first(body, 'timeouts'));
  const limits = record(first(body, 'limits'));
  return {
    opcEndpoint: text(first(body, 'opc_endpoint', 'opcEndpoint')),
    opcListen: text(first(body, 'opc_listen', 'opcListen')) || undefined,
    httpListen: text(first(body, 'http_listen', 'httpListen')),
    httpAllowedHosts: stringList(first(body, 'http_allowed_hosts', 'httpAllowedHosts')),
    development: bool(first(body, 'development')),
    startedAt: timestamp(first(body, 'started_at', 'startedAt')),
    version: text(first(body, 'version')) || undefined,
    dataDirectory: text(first(body, 'data_directory', 'dataDirectory')),
    databasePath: text(first(body, 'database_path', 'databasePath')),
    logDirectory: text(first(body, 'log_directory', 'logDirectory')),
    commandTimeoutMs: number(first(body, 'command_timeout_ms', 'commandTimeoutMs') ?? first(timeouts, 'command_timeout_ms', 'commandTimeoutMs')),
    pendingTimeoutMs: number(first(body, 'pending_timeout_ms', 'pendingTimeoutMs') ?? first(timeouts, 'pending_timeout_ms', 'pendingTimeoutMs')),
    samplingIntervalMs: number(first(body, 'sampling_interval_ms', 'samplingIntervalMs') ?? first(timeouts, 'sampling_interval_ms', 'samplingIntervalMs')),
    publishingIntervalMs: number(first(body, 'publishing_interval_ms', 'publishingIntervalMs') ?? first(timeouts, 'publishing_interval_ms', 'publishingIntervalMs')),
    maxSources: number(first(body, 'max_sources', 'maxSources') ?? first(limits, 'max_sources', 'maxSources')),
    maxSessions: number(first(body, 'max_sessions', 'maxSessions') ?? first(limits, 'max_sessions', 'maxSessions')),
    certificate: {
      error: text(first(certificate, 'error')) || undefined,
      subject: text(first(certificate, 'subject')),
      serialNumber: text(first(certificate, 'serial_number', 'serialNumber')),
      sha256: text(first(certificate, 'sha256')),
      notBefore: text(first(certificate, 'not_before', 'notBefore')),
      notAfter: text(first(certificate, 'not_after', 'notAfter')),
      daysRemaining: number(first(certificate, 'days_remaining', 'daysRemaining')),
      validNow: bool(first(certificate, 'valid_now', 'validNow')),
      expiryWarning: bool(first(certificate, 'expiry_warning', 'expiryWarning')),
      applicationUris: stringList(first(certificate, 'application_uris', 'applicationUris')),
    },
    storage: {
      dataDirectoryBytes: number(first(storage, 'data_directory_bytes', 'dataDirectoryBytes')),
      databaseBytes: number(first(storage, 'database_bytes', 'databaseBytes')),
      logBytes: number(first(storage, 'log_bytes', 'logBytes')),
      diskFreeBytes: number(first(storage, 'disk_free_bytes', 'diskFreeBytes'), -1),
      auditRetentionDays: number(first(storage, 'audit_retention_days', 'auditRetentionDays')),
      maxAuditRows: number(first(storage, 'max_audit_rows', 'maxAuditRows')),
    },
    metrics: {
      goroutines: number(first(metrics, 'goroutines')),
      allocatedBytes: number(first(metrics, 'allocated_bytes', 'allocatedBytes')),
      heapObjects: number(first(metrics, 'heap_objects', 'heapObjects')),
      refreshQueueDepth: number(first(metrics, 'refresh_queue_depth', 'refreshQueueDepth')),
      dirtyCatalogs: number(first(metrics, 'dirty_catalogs', 'dirtyCatalogs')),
      dirtyCommands: number(first(metrics, 'dirty_commands', 'dirtyCommands')),
      dirtyAudits: number(first(metrics, 'dirty_audits', 'dirtyAudits')),
      dirtyStatusEvents: number(first(metrics, 'dirty_status_events', 'dirtyStatusEvents')),
      dirtyStatusAlarms: number(first(metrics, 'dirty_status_alarms', 'dirtyStatusAlarms')),
      eventSubscribers: number(first(metrics, 'event_subscribers', 'eventSubscribers')),
      droppedEventNotifications: number(first(metrics, 'dropped_event_notifications', 'droppedEventNotifications')),
    },
  };
}

export function normalizeList<T>(payload: unknown, mapper: (item: unknown) => T): T[] {
  const unwrapped = unwrap(payload);
  if (Array.isArray(unwrapped)) return unwrapped.map(mapper);
  const body = record(unwrapped);
  const items = first(body, 'items', 'results', 'rows');
  return Array.isArray(items) ? items.map(mapper) : [];
}

export function normalizePage<T>(payload: unknown, mapper: (item: unknown) => T): PageResult<T> {
  const unwrapped = unwrap(payload);
  if (Array.isArray(unwrapped)) {
    const items = unwrapped.map(mapper);
    return { items, page: 1, pageSize: items.length || 50, total: items.length };
  }
  const body = record(unwrapped);
  const pagination = record(first(body, 'pagination', 'meta'));
  const rawItems = first(body, 'items', 'results', 'rows');
  const items = Array.isArray(rawItems) ? rawItems.map(mapper) : [];
  const backendLimit = number(first(body, 'limit'), number(first(pagination, 'limit')));
  const backendOffset = number(first(body, 'offset'), number(first(pagination, 'offset')));
  const normalizedPageSize = number(first(body, 'page_size', 'pageSize'), number(first(pagination, 'page_size', 'pageSize'), backendLimit || items.length || 50));
  return {
    items,
    pageSize: normalizedPageSize,
    page: backendLimit > 0 ? Math.floor(backendOffset / backendLimit) + 1 : number(first(body, 'page', 'page_number', 'pageNumber'), number(first(pagination, 'page', 'page_number', 'pageNumber'), 1)),
    total: number(first(body, 'total', 'total_count', 'totalCount'), number(first(pagination, 'total', 'total_count', 'totalCount'), items.length)),
  };
}

export const STATUS_CODE_NAMES = new Map<number, string>([
  [0x00000000, 'Good'],
  [0x40000000, 'Uncertain'],
  [0x408f0000, 'UncertainNoCommunicationLastUsableValue'],
  [0x40900000, 'UncertainLastUsableValue'],
  [0x40910000, 'UncertainSubstituteValue'],
  [0x40920000, 'UncertainInitialValue'],
  [0x40930000, 'UncertainSensorNotAccurate'],
  [0x80010000, 'BadUnexpectedError'],
  [0x80020000, 'BadInternalError'],
  [0x80040000, 'BadResourceUnavailable'],
  [0x80050000, 'BadCommunicationError'],
  [0x800a0000, 'BadTimeout'],
  [0x800c0000, 'BadNothingToDo'],
  [0x801f0000, 'BadUserAccessDenied'],
  [0x80200000, 'BadIdentityTokenInvalid'],
  [0x80210000, 'BadIdentityTokenRejected'],
  [0x80310000, 'BadNoCommunication'],
  [0x80320000, 'BadWaitingForInitialData'],
  [0x80340000, 'BadNodeIdUnknown'],
  [0x803b0000, 'BadNotWritable'],
  [0x803d0000, 'BadNotSupported'],
  [0x80730000, 'BadWriteNotSupported'],
  [0x80740000, 'BadTypeMismatch'],
  [0x80890000, 'BadConfigurationError'],
  [0x808d0000, 'BadOutOfService'],
  [0x80ab0000, 'BadInvalidArgument'],
  [0x80ad0000, 'BadConnectionClosed'],
  [0x80ae0000, 'BadServerNotConnected'],
  [0x80b20000, 'BadWaitingForResponse'],
  [0x80b70000, 'BadRequestInterrupted'],
]);

const NAME_TO_HEX = new Map<string, string>(
  [...STATUS_CODE_NAMES.entries()].map(([code, name]) => [name, formatHexCode(code)]),
);

function formatHexCode(code: number): string {
  return `0x${(code >>> 0).toString(16).padStart(8, '0').toUpperCase()}`;
}

export function parseStatusCode(value: unknown): { name: string; hex?: string } {
  const numeric = optionalNumber(value);
  if (numeric !== undefined && numeric >= 0) {
    const unsigned = numeric >>> 0;
    const hex = formatHexCode(unsigned);
    const known = STATUS_CODE_NAMES.get(unsigned);
    return { name: known ?? hex, hex };
  }
  const asText = text(value).trim();
  if (!asText) return { name: 'Unknown' };
  if (/^0x[0-9a-f]{8}$/i.test(asText)) {
    const unsigned = Number.parseInt(asText.slice(2), 16) >>> 0;
    const hex = formatHexCode(unsigned);
    const known = STATUS_CODE_NAMES.get(unsigned);
    return { name: known ?? hex, hex };
  }
  return { name: asText, hex: NAME_TO_HEX.get(asText) };
}
