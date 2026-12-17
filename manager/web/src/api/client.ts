import {
  normalizeAcknowledgeAllAlarms,
  normalizeAlarm,
  normalizeCommand,
  normalizeGroup,
  normalizeGroupSwitchResult,
  normalizeHealth,
  normalizeList,
  normalizeManagementAudit,
  normalizeOverview,
  normalizePage,
  normalizePoint,
  normalizeSession,
  normalizeSource,
  normalizeSourceEvent,
  normalizeSourceProbe,
  normalizeSystemInfo,
} from './normalizers';
import type {
  AcknowledgeAllAlarmsResult,
  Alarm,
  ApiFailure,
  CommandAudit,
  Group,
  GroupInput,
  GroupSwitchInput,
  GroupSwitchResult,
  HealthStatus,
  ListParams,
  ManagementAudit,
  Overview,
  PageResult,
  Point,
  RevisionMutation,
  Source,
  SourceEvent,
  SourceInput,
  SourceProbeDraftInput,
  SourceProbeResult,
  SystemInfo,
  UaSession,
} from './types';

export const API_BASE = '/api/v1';

export class ApiError extends Error {
  readonly status: number;
  readonly code?: string;
  readonly detail?: string;

  constructor(status: number, body: ApiFailure, fallback: string) {
    super(body.message || fallback);
    this.name = 'ApiError';
    this.status = status;
    this.code = body.code;
    this.detail = body.detail;
  }
}

export function queryString(params: ListParams): string {
  const query = new URLSearchParams();
  const limit = params.pageSize ?? 50;
  const page = Math.max(1, params.page ?? 1);
  query.set('limit', String(limit));
  query.set('offset', String((page - 1) * limit));
  if (params.query) query.set('q', params.query);
  if (params.groupId) query.set('group_id', params.groupId);
  if (params.sourceId) query.set('source_id', params.sourceId);
  if (params.routeSourceId) query.set('route_source_id', params.routeSourceId);
  if (params.sessionId) query.set('session_id', params.sessionId);
  if (params.status) query.set('status', params.status);
  if (params.kind) query.set('kind', params.kind);
  const value = query.toString();
  return value ? `?${value}` : '';
}

async function parseResponse(response: Response): Promise<unknown> {
  if (response.status === 204) return undefined;
  const contentType = response.headers.get('content-type') ?? '';
  if (contentType.includes('application/json')) return response.json();
  const text = await response.text();
  return text ? { message: text } : undefined;
}

async function request(path: string, init: RequestInit = {}): Promise<unknown> {
  let response: Response;
  try {
    const method = (init.method ?? 'GET').toUpperCase();
    const isMutating = method !== 'GET' && method !== 'HEAD';
    response = await fetch(`${API_BASE}${path}`, {
      ...init,
      credentials: 'same-origin',
      headers: {
        Accept: 'application/json',
        ...(isMutating ? { 'X-RCD-Request': 'web' } : {}),
        ...(init.body ? { 'Content-Type': 'application/json' } : {}),
        ...init.headers,
      },
    });
  } catch (error) {
    throw new ApiError(0, { code: 'network_error', message: '无法连接管理服务', detail: error instanceof Error ? error.message : undefined }, '无法连接管理服务');
  }

  const body = await parseResponse(response);
  if (!response.ok) {
    const envelope = body && typeof body === 'object' ? (body as { error?: ApiFailure }) : {};
    const failure = envelope.error ?? (body && typeof body === 'object' ? (body as ApiFailure) : {});
    if (!failure.detail && failure.details !== undefined && failure.details !== null) {
      failure.detail = typeof failure.details === 'string' ? failure.details : JSON.stringify(failure.details);
    }
    throw new ApiError(response.status, failure, `管理服务返回 HTTP ${response.status}`);
  }
  return body;
}

function encodeSegment(value: string): string {
  return encodeURIComponent(value);
}

export const api = {
  async health(): Promise<HealthStatus> {
    let response: Response;
    try {
      response = await fetch('/healthz', {
        credentials: 'same-origin',
        headers: { Accept: 'application/json' },
      });
    } catch (error) {
      throw new ApiError(0, { code: 'network_error', message: '无法连接管理服务', detail: error instanceof Error ? error.message : undefined }, '无法连接管理服务');
    }
    const body = await parseResponse(response);
    // /healthz returns HTTP 503 with structured checks JSON when degraded.
    if (body && typeof body === 'object' && ('ok' in body || 'checks' in body)) {
      return normalizeHealth(body);
    }
    if (!response.ok) {
      throw new ApiError(response.status, { message: `健康检查接口返回 HTTP ${response.status}` }, `健康检查接口返回 HTTP ${response.status}`);
    }
    return normalizeHealth(body);
  },

  async overview(): Promise<Overview> {
    return normalizeOverview(await request('/overview'));
  },

  async groups(): Promise<Group[]> {
    return normalizeList(await request('/groups'), normalizeGroup);
  },

  async createGroup(input: GroupInput): Promise<Group> {
    return normalizeGroup(await request('/groups', {
      method: 'POST',
      body: JSON.stringify({ id: input.id, name: input.name ?? input.id }),
    }));
  },

  async updateGroup(groupId: string, input: GroupInput): Promise<Group> {
    return normalizeGroup(await request(`/groups/${encodeSegment(groupId)}`, {
      method: 'PUT',
      headers: { 'If-Match': `"${input.revision}"` },
      body: JSON.stringify({ id: input.id, name: input.name ?? input.id }),
    }));
  },

  async deleteGroup(groupId: string, revision: number): Promise<void> {
    await request(`/groups/${encodeSegment(groupId)}`, { method: 'DELETE', headers: { 'If-Match': `"${revision}"` } });
  },

  async switchGroupSource(groupId: string, input: GroupSwitchInput): Promise<GroupSwitchResult> {
    const headers: Record<string, string> = {};
    if (input.revision !== undefined) {
      headers['If-Match'] = `"${input.revision}"`;
    } else if (input.updateDefault) {
      throw new ApiError(428, { code: 'revision_required', message: 'revision is required when update_default is true' }, '缺少版本校验参数');
    }
    return normalizeGroupSwitchResult(await request(`/groups/${encodeSegment(groupId)}/switch`, {
      method: 'PUT',
      headers,
      body: JSON.stringify({
        source_id: input.sourceId,
        update_default: input.updateDefault,
        apply_all_sessions: input.applyAllSessions,
        session_ids: input.sessionIds ?? [],
      }),
    }));
  },

  async sources(): Promise<Source[]> {
    return normalizeList(await request('/sources'), normalizeSource);
  },

  async createSource(input: SourceInput): Promise<Source> {
    return normalizeSource(await request('/sources', { method: 'POST', body: JSON.stringify(sourceMutation(input)) }));
  },

  async updateSource(sourceId: string, input: SourceInput): Promise<Source> {
    return normalizeSource(await request(`/sources/${encodeSegment(sourceId)}`, {
      method: 'PUT',
      headers: { 'If-Match': `"${input.revision}"` },
      body: JSON.stringify(sourceMutation(input)),
    }));
  },

  async deleteSource(sourceId: string, revision: number): Promise<void> {
    await request(`/sources/${encodeSegment(sourceId)}`, { method: 'DELETE', headers: { 'If-Match': `"${revision}"` } });
  },

  async probeSource(sourceId: string): Promise<SourceProbeResult> {
    return normalizeSourceProbe(await request(`/sources/${encodeSegment(sourceId)}/probe`, { method: 'POST' }));
  },

  async probeSourceDraft(input: SourceProbeDraftInput): Promise<SourceProbeResult> {
    return normalizeSourceProbe(await request('/sources/probe', {
      method: 'POST',
      body: JSON.stringify({
        source_id: input.sourceId || undefined,
        endpoint: input.endpoint,
        security_policy: input.securityPolicy,
        security_mode: input.securityMode,
        username: input.username || undefined,
        password: input.password,
      }),
    }));
  },

  async restartSource(sourceId: string, revision: number, rediscover = false): Promise<Source> {
    const operation = rediscover ? 'rediscover' : 'reconnect';
    return normalizeSource(await request(`/sources/${encodeSegment(sourceId)}/${operation}`, {
      method: 'POST', headers: { 'If-Match': `"${revision}"` },
    }));
  },

  async sessions(): Promise<UaSession[]> {
    return normalizeList(await request('/sessions'), normalizeSession);
  },

  async points(params: ListParams): Promise<PageResult<Point>> {
    return normalizePage(await request(`/points${queryString(params)}`), normalizePoint);
  },

  pointsExportUrl(params: ListParams): string {
    return `${API_BASE}/points/export${queryString({ ...params, page: 1, pageSize: 1000 })}`;
  },

  async commands(params: ListParams): Promise<PageResult<CommandAudit>> {
    return normalizePage(await request(`/commands${queryString(params)}`), normalizeCommand);
  },

  async alarms(params: ListParams): Promise<PageResult<Alarm>> {
    return normalizePage(await request(`/alarms${queryString(params)}`), normalizeAlarm);
  },

  async acknowledgeAlarm(id: number, revision: number): Promise<Alarm> {
    return normalizeAlarm(await request(`/alarms/${id}/acknowledgement`, {
      method: 'PUT', headers: { 'If-Match': `"${revision}"` }, body: '{}',
    }));
  },

  async acknowledgeAllAlarms(): Promise<AcknowledgeAllAlarmsResult> {
    return normalizeAcknowledgeAllAlarms(await request('/alarms/acknowledge-all', { method: 'POST' }));
  },

  async sourceEvents(params: ListParams): Promise<PageResult<SourceEvent>> {
    return normalizePage(await request(`/source-events${queryString(params)}`), normalizeSourceEvent);
  },

  async managementAudit(params: ListParams): Promise<PageResult<ManagementAudit>> {
    return normalizePage(await request(`/management-audit${queryString(params)}`), normalizeManagementAudit);
  },

  async systemInfo(): Promise<SystemInfo> {
    return normalizeSystemInfo(await request('/system'));
  },

  async selectSessionSource(sessionId: string, groupId: string, input: RevisionMutation): Promise<void> {
    await request(`/sessions/${encodeSegment(sessionId)}/groups/${encodeSegment(groupId)}/selection`, {
      method: 'PUT',
      headers: { 'If-Match': `"${input.revision}"` },
      body: JSON.stringify({ source_id: input.sourceId }),
    });
  },

  async setDefaultSource(groupId: string, input: RevisionMutation): Promise<Group> {
    return normalizeGroup(
      await request(`/groups/${encodeSegment(groupId)}/default-source`, {
        method: 'PUT',
        headers: { 'If-Match': `"${input.revision}"` },
        body: JSON.stringify({ source_id: input.sourceId }),
      }),
    );
  },
};

function sourceMutation(input: SourceInput) {
  return {
    id: input.id,
    group_id: input.groupId,
    name: input.name ?? input.id,
    endpoint: input.endpoint,
    security_policy: input.securityPolicy ?? 'None',
    security_mode: input.securityMode ?? 'None',
    username: input.username || undefined,
    password: input.password,
    enabled: input.enabled ?? true,
  };
}

function translateInvalidRequestHint(raw?: string): string | undefined {
  if (!raw) return undefined;
  const lower = raw.toLowerCase();
  if (lower.includes('endpoint') && lower.includes('unspecified')) return '服务地址不能使用 0.0.0.0 或 ::';
  if (lower.includes('endpoint') && lower.includes('port')) return '服务地址端口必须在 1-65535 之间';
  if (lower.includes('endpoint')) return '服务地址必须是有效的 opc.tcp:// 地址';
  if (lower.includes('security')) return '仅支持不加密或 Basic256Sha256 签名加密';
  if (lower.includes('disabled source cannot be restarted')) return '已停用的采集源无法重连，请先在编辑中启用';
  if (lower.includes('source does not belong to group')) return '所选采集源不属于该分组';
  if (lower.includes('maximum')) return '已达到允许配置的最大采集源数量上限';
  if (lower.includes('only letters, digits')) return '标识 (ID) 仅支持英文字母、数字、点(.)、下划线(_)和连字符(-)';
  if (lower.includes('1-64 characters')) return '标识 (ID) 长度必须为 1-64 个字符';
  if (lower.includes('must not be empty')) return '必填字段不能为空';
  return raw;
}

const ERROR_CODE_MESSAGES: Record<string, string> = {
  network_error: '无法连接管理服务，请检查服务是否正常运行及网络连接',
  revision_conflict: '数据已被其他操作修改（版本冲突），请点击“刷新最新版本”或刷新页面后重试',
  pending_command: '当前分组存在等待回执的控制命令，请待命令完成或超时后再试',
  resource_in_use: '目标正被分组默认源或在线上位机使用，无法删除或变更；请先调整默认源或切换上位机选源',
  source_not_selectable: '该采集源已停用或点表尚未就绪（扫描中/存在冲突），暂不可选',
  already_exists: '该标识 (ID) 已存在，请展开高级设置修改标识后重试',
  not_found: '目标对象不存在或上位机连接已断开，请刷新页面后重试',
  cross_origin_write: '跨站写入保护已拦截本次操作，请从管理台原地址刷新后重试',
  too_many_subscribers: '实时推送连接数已达上限，请关闭多余的管理台标签页后重试',
  too_many_requests: '当前并发连接测试请求过多，请稍后重试',
  shutting_down: '管理服务正在停止或重启，请稍后刷新页面',
  revision_required: '缺少版本校验参数，请刷新页面后重试',
  invalid_revision: '版本校验参数无效，请刷新页面后重试',
  invalid_json: '请求数据格式有误，请刷新页面后重试',
  json_required: '请求内容类型无效，请刷新页面后重试',
  invalid_page: '分页参数无效，请调整页码或每页条数',
  invalid_id: '记录编号无效，请刷新页面后重试',
  internal_error: '管理服务内部处理失败，请稍后重试或到“系统维护”下载诊断包排查',
};

export function apiErrorMessage(error: unknown): string {
  if (error instanceof ApiError) {
    if (error.code === 'invalid_request') {
      const hint = translateInvalidRequestHint(error.message);
      return hint ? `输入参数校验未通过：${hint}` : '输入参数校验未通过，请检查填写内容';
    }
    if (error.code && ERROR_CODE_MESSAGES[error.code]) {
      return ERROR_CODE_MESSAGES[error.code];
    }
    if (error.status === 0) return ERROR_CODE_MESSAGES.network_error;
    if (error.status === 409) return '操作与当前运行状态冲突（可能存在版本变更、执行中命令或资源被占用），请刷新后重试';
    if (error.status === 404) return ERROR_CODE_MESSAGES.not_found;
    if (error.status === 422) return '输入参数校验未通过，请检查填写内容';
    if (error.status >= 500) return ERROR_CODE_MESSAGES.internal_error;
    return error.detail ? `${error.message}：${error.detail}` : error.message;
  }
  return error instanceof Error ? error.message : '发生未知错误，请稍后重试';
}
