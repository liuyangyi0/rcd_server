const STATE_LABELS: Record<string, string> = {
  connected: '已连接',
  disconnected: '已断开',
  connecting: '连接中',
  reconnecting: '重连中',
  active: '已激活',
  inactive: '未激活',
  creating: '建立中',
  running: '运行中',
  stopped: '已停止',
  closed: '已关闭',
  enabled: '已启用',
  disabled: '已停用',
  unknown: '未知',
  ready: '就绪',
  cached: '本地缓存',
  discovering: '扫描中',
  catalogconflict: '点表冲突',
  healthy: '正常',
  degraded: '点位降级',
  commandpending: '命令锁定',
  waiting: '等待回执',
  received: '执行成功',
  succeeded: '执行成功',
  success: '执行成功',
  failed: '执行失败',
  timedout: '超时',
  open: '未恢复',
  resolved: '已恢复',
  warning: '警告',
  critical: '严重',
};

const OPERATION_LABELS: Record<string, string> = {
  write: '写点下发',
  call: '方法调用',
};

const STATUS_LABELS: Record<string, string> = {
  Good: '正常',
  Uncertain: '不确定',
  UncertainNoCommunicationLastUsableValue: '通信中断（沿用旧值）',
  UncertainLastUsableValue: '沿用上次有效值',
  UncertainSubstituteValue: '替代值',
  UncertainInitialValue: '初始不确定值',
  UncertainSensorNotAccurate: '传感器精度异常',
  BadUnexpectedError: '内部异常',
  BadInternalError: '服务端内部错误',
  BadResourceUnavailable: '资源不可用',
  BadCommunicationError: '通信错误',
  BadTimeout: '通信超时',
  BadNothingToDo: '无操作',
  BadUserAccessDenied: '访问被拒绝',
  BadIdentityTokenInvalid: '认证凭据无效',
  BadIdentityTokenRejected: '认证凭据被拒绝',
  BadNoCommunication: '通信中断',
  BadWaitingForInitialData: '等待首值',
  BadNodeIdUnknown: '点位不存在',
  BadNotWritable: '点位只读',
  BadNotSupported: '不支持此操作',
  BadWriteNotSupported: '不支持写入',
  BadTypeMismatch: '类型不匹配',
  BadConfigurationError: '配置错误',
  BadOutOfService: '已停用',
  BadInvalidArgument: '参数无效',
  BadConnectionClosed: '连接已关闭',
  BadServerNotConnected: '未连接服务端',
  BadWaitingForResponse: '等待命令回执',
  BadRequestInterrupted: '请求中断',
  Unknown: '未知',
};

const CONFLICT_KIND_LABELS: Record<string, string> = {
  CrossGroupDuplicate: '跨分组重复点位',
  DuplicateNode: '同源重复点位',
  TypeMismatch: '数据类型不一致',
  MethodSignature: '控制方法签名无效',
  CommandVariable: '写点命令类型无效',
  UpstreamRejected: '上级地址空间拒绝发布',
  NodeConflict: '点位定义冲突',
};

const HEALTH_CHECK_LABELS: Record<string, string> = {
  database: '本地数据库 (SQLite)',
  catalog_persistence: '点表持久化',
  upstream_catalog: '上级地址空间发布',
  command_persistence: '命令记录持久化',
  management_audit_persistence: '操作记录持久化',
  status_history_persistence: '连接与告警持久化',
};

const KIND_LABELS: Record<string, string> = {
  connection: '连接状态',
  session: '认证会话',
  subscription: '订阅状态',
  catalog: '点表状态',
  error: '错误事件',
  'source.connection': '采集源断连',
  'source.catalog': '点表冲突',
  'source.subscription': '订阅未激活',
  'source.point_quality': '点位质量异常',
  'source.data_stale': '数据更新停滞',
  'group.create': '新建分组',
  'group.update': '修改分组',
  'group.delete': '删除分组',
  'group.default_source': '修改分组默认源',
  'source.create': '添加采集源',
  'source.update': '修改采集源',
  'source.delete': '删除采集源',
  'source.probe': '测试连接',
  'source.probe_draft': '保存前测试连接',
  'source.reconnect': '重连采集源',
  'source.rediscover': '重连并扫描点表',
  'session.selection': '上位机切源',
  'alarm.acknowledge': '确认告警',
  'alarm.acknowledge_all': '全部确认告警',
  'alarm.silence': '静默告警',
  'configuration.import': '导入配置',
};

const PROBE_LABELS: Record<string, string> = {
  DiscoverEndpoints: '发现服务端点',
  ConnectAndActivateSession: '建立连接与认证',
  ResolveNamespaceArray: '解析命名空间',
  BrowseAndValidateCatalog: '浏览并校验点表',
};

export function stateLabel(value: string): string {
  const key = value.trim().toLowerCase();
  return STATE_LABELS[key] ?? value;
}

export function catalogStateLabel(value: string): string {
  const label = stateLabel(value);
  return label.startsWith('点表') ? label : `点表${label}`;
}

export function commandOperationLabel(value: string): string {
  const key = value.trim().toLowerCase();
  return OPERATION_LABELS[key] ?? value;
}

export function statusCodeLabel(value: string): string {
  if (!value) return '未知';
  if (STATUS_LABELS[value]) return STATUS_LABELS[value];
  const lower = value.toLowerCase();
  if (lower.startsWith('good')) return '正常';
  if (lower.startsWith('uncertain')) return '不确定';
  if (lower.startsWith('bad')) return '异常';
  if (/^0x[0-9a-f]{8}$/i.test(value)) {
    const severity = (Number.parseInt(value.slice(2), 16) >>> 30) & 0x3;
    if (severity === 0) return '正常';
    if (severity === 1) return '不确定';
    return '异常';
  }
  return value;
}

export function statusCodeTitle(code: string, rawHex?: string): string {
  const label = statusCodeLabel(code);
  const parts: string[] = [];
  if (code && code !== label) parts.push(code);
  if (rawHex && rawHex !== code) parts.push(rawHex);
  return parts.length > 0 ? `${label}（${parts.join(' · ')}）` : label;
}

export function conflictKindLabel(kind: string): string {
  return CONFLICT_KIND_LABELS[kind] ?? '点表冲突';
}

export function healthCheckLabel(key: string): string {
  return HEALTH_CHECK_LABELS[key] ?? key;
}

export function kindLabel(value: string): string {
  return KIND_LABELS[value] ?? value;
}

export function probeStageLabel(value: string): string {
  return PROBE_LABELS[value] ?? value;
}

export function isEncryptedSecurity(policy: string, mode: string): boolean {
  const p = policy.trim().toLowerCase();
  const m = mode.trim().toLowerCase();
  return Boolean(p && p !== 'none' && m && m !== 'none');
}

export function securityLabel(policy: string, mode: string): string {
  if (isEncryptedSecurity(policy, mode)) {
    return '加密通信 (Basic256Sha256)';
  }
  return '不加密';
}
