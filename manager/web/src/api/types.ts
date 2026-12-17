export type ServiceState = 'running' | 'starting' | 'stopped' | 'degraded' | 'unknown';
export type HealthState = 'good' | 'bad' | 'warning' | 'disabled' | 'unknown';

export interface HealthStatus {
  ok: boolean;
  status: string;
  time?: string;
  checks: Record<string, string>;
}

export interface Overview {
  managerState: ServiceState;
  uptimeSeconds: number;
  opcEndpoint: string;
  groupCount: number;
  connectedSources: number;
  abnormalSources: number;
  unknownSources: number;
  totalSources: number;
  goodPoints: number;
  badPoints: number;
  totalPoints: number;
  qualityKnown?: boolean;
  pendingCommands: number;
  catalogConflicts: number;
  recentSelectionAt?: string;
  recentSelectionCount: number;
  sessionCount: number;
  deviatingSessions?: number;
  subscriptionCount: number;
  openAlarms: number;
  unacknowledgedAlarms: number;
  version: string;
  gitSha: string;
  startedAt?: string;
  systemTime?: string;
  lastLowerDataAt?: string;
  webApiState: string;
}

export interface Group {
  id: string;
  name: string;
  defaultSourceId: string;
  selectedSourceId?: string;
  selectionRevision: number;
  memberSourceIds: string[];
  sourceCount: number;
  healthySources?: number;
  goodPoints: number;
  badPoints: number;
  totalPoints: number;
  qualityKnown?: boolean;
  pendingCommandCount: number;
  lastSelectedAt?: string;
  createdAt?: string;
  updatedAt?: string;
  status: HealthState;
  rawStatus: string;
}

export interface CatalogConflict {
  kind: string;
  groupId: string;
  identifier: string;
  sourceIds: string[];
  message: string;
}

export interface Source {
  id: string;
  name: string;
  groupId: string;
  endpoint: string;
  securityPolicy: string;
  securityMode: string;
  username?: string;
  hasPassword: boolean;
  enabled: boolean;
  connectionState: string;
  sessionState: string;
  subscriptionState: string;
  catalogState: string;
  selectable: boolean;
  catalogConflicts: CatalogConflict[];
  lastDataAt?: string;
  lastProbeAt?: string;
  lastProbeLatencyMs?: number;
  connectedAt?: string;
  disconnectedAt?: string;
  catalogDiscoveredAt?: string;
  variableCount: number;
  methodCount: number;
  statusCodeCounts: Record<string, number>;
  lastError?: string;
  reconnectCount: number;
  monitoredCount: number;
  goodPoints: number;
  badPoints: number;
  totalPoints: number;
  qualityKnown?: boolean;
  revision: number;
  createdAt?: string;
  updatedAt?: string;
}

export interface UaSession {
  id: string;
  clientName: string;
  clientApplicationUri?: string;
  remoteAddress: string;
  connectedAt?: string;
  lastSeenAt?: string;
  attached: boolean;
  securityPolicy?: string;
  securityMode?: string;
  authMechanism?: string;
  userId?: string;
  subscriptionCount: number;
  monitoredItemCount: number;
  timeoutMs?: number;
  selectionRevision: number;
  selectedSources: Record<string, string>;
  routeRevisions: Record<string, number>;
  deviations?: string[];
}

export interface PointArgument {
  name: string;
  dataType: string;
  valueRank: number;
}

export interface Point {
  nodeId: string;
  namespaceUri?: string;
  browseName: string;
  parentPath?: string;
  nodeClass: string;
  groupId: string;
  sourceIds: string[];
  selectedSourceId?: string;
  dataType: string;
  valueRank: number;
  writable: boolean;
  inputArguments: PointArgument[];
  outputArguments: PointArgument[];
  value?: unknown;
  statusCode: string;
  rawStatusCode?: string;
  sourceTimestamp?: string;
  serverTimestamp?: string;
  receivedAt?: string;
  effectiveTimestamp?: string;
  epoch?: number;
  sourcePresent: boolean;
  deleted: boolean;
}

export interface CommandAudit {
  id: string;
  createdAt: string;
  completedAt?: string;
  timeoutAt?: string;
  sessionId?: string;
  groupId: string;
  sourceId: string;
  port: string;
  operation: string;
  result: string;
  statusCode?: string;
  rawStatusCode?: string;
  durationMs?: number;
  error?: string;
  payloadPreview?: string;
  response?: string;
  clientName?: string;
  remoteAddress?: string;
}

export interface PageResult<T> {
  items: T[];
  page: number;
  pageSize: number;
  total: number;
}

export interface ListParams {
  page?: number;
  pageSize?: number;
  query?: string;
  groupId?: string;
  sourceId?: string;
  routeSourceId?: string;
  sessionId?: string;
  status?: string;
  kind?: string;
}

export interface Alarm {
  id: number;
  sourceId?: string;
  groupId?: string;
  kind: string;
  severity: string;
  state: string;
  message: string;
  occurrences: number;
  acknowledgedAt?: string;
  acknowledgedBy?: string;
  openedAt: string;
  updatedAt: string;
  resolvedAt?: string;
  revision: number;
}

export interface SourceEvent {
  id: number;
  sourceId: string;
  kind: string;
  previous?: string;
  current: string;
  message?: string;
  occurredAt: string;
}

export interface ManagementAudit {
  id: number;
  kind: string;
  actor: string;
  target: string;
  revision: number;
  details?: Record<string, unknown>;
  occurredAt: string;
}

export interface SourceProbeStage {
  name: string;
  ok: boolean;
  message?: string;
  durationMs: number;
}

export interface SourceProbeResult {
  sourceId: string;
  endpoint: string;
  ok: boolean;
  error?: string;
  endpointCount: number;
  namespaceCount: number;
  variableCount: number;
  methodCount: number;
  durationMs: number;
  stages: SourceProbeStage[];
  testedAt: string;
}

export interface SourceProbeDraftInput {
  sourceId?: string;
  endpoint: string;
  securityPolicy: string;
  securityMode: string;
  username?: string;
  password?: string;
}

export type GroupSwitchInput =
  | {
    sourceId: string;
    updateDefault: true;
    applyAllSessions: boolean;
    sessionIds?: string[];
    revision: number;
  }
  | {
    sourceId: string;
    updateDefault: false;
    applyAllSessions: boolean;
    sessionIds?: string[];
    revision?: number;
  };

export interface GroupSwitchResult {
  group: Group;
  updatedDefault: boolean;
  switchedSessions: number;
  sessionIds: string[];
}

export interface AcknowledgeAllAlarmsResult {
  acknowledgedCount: number;
}

export interface SystemInfo {
  opcEndpoint: string;
  opcListen?: string;
  httpListen: string;
  httpAllowedHosts: string[];
  development: boolean;
  startedAt?: string;
  version?: string;
  dataDirectory: string;
  databasePath: string;
  logDirectory: string;
  commandTimeoutMs: number;
  pendingTimeoutMs: number;
  samplingIntervalMs: number;
  publishingIntervalMs: number;
  maxSources: number;
  maxSessions: number;
  certificate: {
    error?: string;
    subject: string;
    serialNumber: string;
    sha256: string;
    notBefore: string;
    notAfter: string;
    daysRemaining: number;
    validNow: boolean;
    expiryWarning: boolean;
    applicationUris: string[];
  };
  storage: {
    dataDirectoryBytes: number;
    databaseBytes: number;
    logBytes: number;
    diskFreeBytes: number;
    auditRetentionDays: number;
    maxAuditRows: number;
  };
  metrics: {
    goroutines: number;
    allocatedBytes: number;
    heapObjects: number;
    refreshQueueDepth: number;
    dirtyCatalogs: number;
    dirtyCommands: number;
    dirtyAudits: number;
    dirtyStatusEvents: number;
    dirtyStatusAlarms: number;
    eventSubscribers: number;
    droppedEventNotifications: number;
  };
}

export interface RevisionMutation {
  sourceId: string;
  revision: number;
}

export interface GroupInput {
  id: string;
  name?: string;
  revision?: number;
}

export interface SourceInput {
  id: string;
  name?: string;
  groupId: string;
  endpoint: string;
  username?: string;
  password?: string;
  securityPolicy?: string;
  securityMode?: string;
  enabled?: boolean;
  revision?: number;
}

export interface EventEnvelope {
  type: string;
  groupId?: string;
  sourceId?: string;
  sessionId?: string;
  revision?: number;
  occurredAt?: string;
}

export interface ApiFailure {
  code?: string;
  message?: string;
  detail?: string;
  details?: unknown;
}
