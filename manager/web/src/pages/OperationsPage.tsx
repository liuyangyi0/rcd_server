import { useEffect, useMemo, useState } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import { Check, CheckCheck, Download, RefreshCw, Search } from 'lucide-react';
import { useSearchParams } from 'react-router-dom';
import { ApiError, apiErrorMessage, queryString } from '../api/client';
import {
  queryKeys,
  useAcknowledgeAlarm,
  useAcknowledgeAllAlarms,
  useAlarms,
  useCommands,
  useGroups,
  useManagementAudit,
  useOverview,
  useSourceEvents,
  useSources,
} from '../api/queries';
import type { ManagementAudit } from '../api/types';
import { EmptyState, ErrorState, LoadingState } from '../components/PageState';
import { PageHeader } from '../components/PageHeader';
import { Pagination } from '../components/Pagination';
import { StatusBadge } from '../components/StatusBadge';
import {
  elapsedSecondsSince,
  formatDateTime,
  formatDurationCompact,
  shortSessionId,
} from '../lib/format';
import { commandOperationLabel, kindLabel, stateLabel, statusCodeLabel, statusCodeTitle } from '../lib/labels';
import { statusTone } from '../lib/status';
import { useServerOffsetMs } from '../hooks/useServerClock';

const DEFAULT_PAGE_SIZE = 50;
const ALLOWED_PAGE_SIZES = [50, 100, 200] as const;

type Tab = 'alarms' | 'commands' | 'events' | 'audit';

const EVENT_KIND_OPTIONS = [
  { value: '', label: '全部类型' },
  { value: 'connection', label: '连接状态' },
  { value: 'session', label: '认证会话' },
  { value: 'subscription', label: '订阅状态' },
  { value: 'catalog', label: '点表状态' },
  { value: 'error', label: '错误事件' },
] as const;

const AUDIT_KIND_OPTIONS = [
  { value: '', label: '全部操作' },
  { value: 'group.default_source', label: '修改分组默认源' },
  { value: 'session.selection', label: '上位机切源' },
  { value: 'group.create', label: '新建分组' },
  { value: 'group.update', label: '修改分组' },
  { value: 'group.delete', label: '删除分组' },
  { value: 'source.create', label: '添加采集源' },
  { value: 'source.update', label: '修改采集源' },
  { value: 'source.delete', label: '删除采集源' },
  { value: 'source.probe', label: '测试连接' },
  { value: 'source.probe_draft', label: '保存前测试连接' },
  { value: 'source.reconnect', label: '重连采集源' },
  { value: 'source.rediscover', label: '重连并扫描点表' },
  { value: 'alarm.acknowledge', label: '确认告警' },
  { value: 'alarm.acknowledge_all', label: '全部确认告警' },
  { value: 'configuration.import', label: '导入配置' },
] as const;

export default function OperationsPage() {
  const queryClient = useQueryClient();
  const [params, setParams] = useSearchParams();
  const serverOffsetMs = useServerOffsetMs();

  const rawTab = params.get('tab') ?? 'alarms';
  const tab: Tab = (['alarms', 'commands', 'events', 'audit'].includes(rawTab) ? rawTab : 'alarms') as Tab;
  const page = Math.max(1, Number(params.get('page') ?? 1) || 1);
  const rawLimit = Number(params.get('limit') ?? DEFAULT_PAGE_SIZE);
  const pageSize = (ALLOWED_PAGE_SIZES as readonly number[]).includes(rawLimit) ? rawLimit : DEFAULT_PAGE_SIZE;
  const query = params.get('q') ?? '';
  const groupId = params.get('group') ?? '';
  const sourceId = params.get('source') ?? '';
  const kind = params.get('kind') ?? '';
  const rawState = params.get('state');
  const alarmState = tab === 'alarms' ? (rawState === null ? 'Open' : (rawState || 'all')) : '';
  const commandStatus = params.get('status') ?? '';

  const [draft, setDraft] = useState(query);
  const [pendingAckIds, setPendingAckIds] = useState<Set<number>>(() => new Set());
  const [feedback, setFeedback] = useState('');
  const [nowMs, setNowMs] = useState(() => Date.now());
  const calibratedNowMs = nowMs + serverOffsetMs;

  const overview = useOverview();
  const groupsQuery = useGroups();
  const sourcesQuery = useSources();
  const groups = groupsQuery.data ?? [];
  const sources = sourcesQuery.data ?? [];

  const groupSources = useMemo(
    () => sources.filter((source) => !groupId || source.groupId === groupId),
    [groupId, sources],
  );
  const sourceById = useMemo(() => new Map(sources.map((source) => [source.id, source])), [sources]);
  const sourceNames = useMemo(() => new Map(sources.map((source) => [source.id, source.name || source.id])), [sources]);
  const groupNames = useMemo(() => new Map(groups.map((group) => [group.id, group.name || group.id])), [groups]);

  const alarmParams = { page, pageSize, query, sourceId, status: alarmState === 'all' ? '' : alarmState };
  const commandParams = { page, pageSize, query, groupId, sourceId, status: commandStatus };
  const eventParams = { page, pageSize, query, sourceId, kind };
  const auditParams = { page, pageSize, query, kind };

  const alarms = useAlarms(alarmParams, tab === 'alarms');
  const commands = useCommands(commandParams, tab === 'commands');
  const events = useSourceEvents(eventParams, tab === 'events');
  const audit = useManagementAudit(auditParams, tab === 'audit');

  const acknowledge = useAcknowledgeAlarm();
  const acknowledgeAll = useAcknowledgeAllAlarms();
  const mutationError = acknowledge.error ?? acknowledgeAll.error;

  useEffect(() => setDraft(query), [query]);
  useEffect(() => {
    acknowledge.reset();
    acknowledgeAll.reset();
    setFeedback('');
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [tab]);

  const hasWaitingCommands = useMemo(
    () => tab === 'commands' && (commands.data?.items ?? []).some((item) => item.result.toLowerCase() === 'waiting'),
    [commands.data?.items, tab],
  );

  // Live ticker while commands are Waiting so elapsed wait time updates smoothly
  useEffect(() => {
    if (!hasWaitingCommands) return;
    setNowMs(Date.now());
    const timer = window.setInterval(() => setNowMs(Date.now()), 1000);
    return () => window.clearInterval(timer);
  }, [hasWaitingCommands]);

  const activeQuery = tab === 'alarms' ? alarms : tab === 'commands' ? commands : tab === 'events' ? events : audit;

  const update = (next: Record<string, string | number | undefined>, replace = false) => {
    setParams((prev) => {
      const value = new URLSearchParams(prev);
      for (const [key, item] of Object.entries(next)) {
        if (
          item === undefined
          || item === ''
          || (key === 'page' && item === 1)
          || (key === 'limit' && item === DEFAULT_PAGE_SIZE)
        ) {
          value.delete(key);
        } else {
          value.set(key, String(item));
        }
      }
      return value;
    }, replace ? { replace: true } : undefined);
  };

  useEffect(() => {
    const data = activeQuery.data;
    if (activeQuery.isFetching || !data || data.total <= 0) return;
    const totalPages = Math.max(1, Math.ceil(data.total / (data.pageSize || pageSize)));
    if (page > totalPages) {
      update({ page: totalPages }, true);
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [activeQuery.data, activeQuery.isFetching, page, pageSize, tab]);

  const anyAckPending = acknowledge.isPending || acknowledgeAll.isPending || pendingAckIds.size > 0;

  const handleAcknowledgeOne = async (id: number, revision: number) => {
    if (anyAckPending) return;
    acknowledgeAll.reset();
    setPendingAckIds((prev) => {
      const next = new Set(prev);
      next.add(id);
      return next;
    });
    setFeedback('');
    try {
      await acknowledge.mutateAsync({ id, revision });
    } catch (err) {
      if (err instanceof ApiError && err.status === 409) {
        void queryClient.invalidateQueries({ queryKey: queryKeys.allAlarms });
      }
    } finally {
      setPendingAckIds((prev) => {
        if (!prev.has(id)) return prev;
        const next = new Set(prev);
        next.delete(id);
        return next;
      });
    }
  };

  const handleAcknowledgeAll = async () => {
    if (anyAckPending) return;
    acknowledge.reset();
    setFeedback('');
    try {
      const result = await acknowledgeAll.mutateAsync();
      setFeedback(result.acknowledgedCount > 0 ? `已一次性确认 ${result.acknowledgedCount} 条未恢复告警` : '当前没有待确认的未恢复告警');
    } catch {
      // surfaced via mutationError
    }
  };

  const hasActiveAlarmFilter = Boolean(query || sourceId || alarmState !== 'Open');
  const hasUnacknowledgedVisible = (alarms.data?.items ?? []).some(
    (alarm) => alarm.state.toLowerCase() === 'open' && !alarm.acknowledgedAt,
  );
  const totalUnacknowledged = overview.data?.unacknowledgedAlarms;
  const noUnacknowledgedAlarms = totalUnacknowledged !== undefined
    ? totalUnacknowledged === 0
    : (!hasUnacknowledgedVisible && !hasActiveAlarmFilter);
  const ackAllDisabled = anyAckPending || noUnacknowledgedAlarms;
  const ackAllTitle = anyAckPending
    ? '正在确认告警，请稍候'
    : noUnacknowledgedAlarms
      ? '当前没有待确认的未恢复告警'
      : hasActiveAlarmFilter
        ? '将确认全系统所有未恢复且未确认的告警（不受当前筛选条件限制）'
        : '一次性确认全系统所有未恢复且未确认的告警';

  const searchPlaceholder = tab === 'commands'
    ? '搜索命令编号、采集源、端口、上位机或载荷'
    : tab === 'alarms'
      ? '搜索采集源、告警类型或告警信息'
      : tab === 'events'
        ? '搜索采集源、事件类型或信息'
        : '搜索操作类型、操作来源或目标对象';

  return (
    <div className="page operations-page">
      <PageHeader
        title="告警与记录"
        description="集中处理未恢复告警，追溯控制命令下发、采集源连接变化与管理操作记录。"
        actions={
          <>
            {tab === 'alarms' ? (
              <button
                type="button"
                className="button button-primary"
                disabled={ackAllDisabled}
                title={ackAllTitle}
                onClick={() => void handleAcknowledgeAll()}
              >
                <CheckCheck size={15} aria-hidden="true" />
                {acknowledgeAll.isPending ? '确认中…' : (hasActiveAlarmFilter ? '一键全部确认（全系统）' : '一键全部确认')}
              </button>
            ) : null}
            {tab === 'commands' ? (
              <a className="button button-outline" href={`/api/v1/commands/export${queryString(commandParams)}`}>
                <Download size={15} aria-hidden="true" />
                导出 CSV
              </a>
            ) : null}
            <button className="button button-secondary" type="button" onClick={() => void activeQuery.refetch()}>
              <RefreshCw size={15} aria-hidden="true" />
              刷新
            </button>
          </>
        }
      />

      <div className="tab-list" role="tablist" aria-label="记录分类">
        {([
          ['alarms', '告警'],
          ['commands', '命令记录'],
          ['events', '连接历史'],
          ['audit', '操作记录'],
        ] as const).map(([value, label]) => (
          <button
            key={value}
            type="button"
            role="tab"
            aria-selected={tab === value}
            className={tab === value ? 'active' : ''}
            onClick={() => {
              setDraft('');
              setFeedback('');
              acknowledge.reset();
              acknowledgeAll.reset();
              update({
                tab: value,
                page: 1,
                q: '',
                group: '',
                source: '',
                kind: '',
                status: '',
                state: value === 'alarms' ? 'Open' : '',
              });
            }}
          >
            {label}
          </button>
        ))}
      </div>

      <form
        className="toolbar filter-toolbar"
        onSubmit={(event) => {
          event.preventDefault();
          update({ q: draft.trim(), page: 1 });
        }}
      >
        <div className="search-field">
          <Search size={16} aria-hidden="true" />
          <input
            value={draft}
            placeholder={searchPlaceholder}
            aria-label={searchPlaceholder}
            onChange={(event) => setDraft(event.target.value)}
          />
          <button type="submit">搜索</button>
        </div>

        {tab === 'commands' ? (
          <label className="field inline-field">
            <span>分组</span>
            <select value={groupId} onChange={(event) => update({ group: event.target.value, source: '', page: 1 })}>
              <option value="">全部分组</option>
              {groups.map((group) => (
                <option key={group.id} value={group.id}>{group.name || group.id}</option>
              ))}
            </select>
          </label>
        ) : null}

        {tab !== 'audit' ? (
          <label className="field inline-field">
            <span>采集源</span>
            <select value={sourceId} onChange={(event) => update({ source: event.target.value, page: 1 })}>
              <option value="">全部采集源</option>
              {(tab === 'commands' ? groupSources : sources).map((source) => (
                <option key={source.id} value={source.id}>{source.name || source.id}</option>
              ))}
            </select>
          </label>
        ) : null}

        {tab === 'alarms' ? (
          <label className="field inline-field">
            <span>状态</span>
            <select value={alarmState} onChange={(event) => update({ state: event.target.value, page: 1 })}>
              <option value="Open">未恢复</option>
              <option value="Resolved">已恢复</option>
              <option value="all">全部</option>
            </select>
          </label>
        ) : null}

        {tab === 'commands' ? (
          <label className="field inline-field">
            <span>执行状态</span>
            <select value={commandStatus} onChange={(event) => update({ status: event.target.value, page: 1 })}>
              <option value="">全部状态</option>
              <option value="Waiting">等待回执</option>
              <option value="Received">执行成功</option>
              <option value="Failed">执行失败</option>
              <option value="TimedOut">超时</option>
            </select>
          </label>
        ) : null}

        {tab === 'events' ? (
          <label className="field inline-field">
            <span>事件类型</span>
            <select value={kind} onChange={(event) => update({ kind: event.target.value, page: 1 })}>
              {EVENT_KIND_OPTIONS.map((option) => (
                <option key={option.value} value={option.value}>{option.label}</option>
              ))}
            </select>
          </label>
        ) : null}

        {tab === 'audit' ? (
          <label className="field inline-field">
            <span>操作类型</span>
            <select value={kind} onChange={(event) => update({ kind: event.target.value, page: 1 })}>
              {AUDIT_KIND_OPTIONS.map((option) => (
                <option key={option.value} value={option.value}>{option.label}</option>
              ))}
            </select>
          </label>
        ) : null}
      </form>

      {feedback ? (
        <div className="success-banner" role="status">
          <span>{feedback}</span>
          <button type="button" onClick={() => setFeedback('')}>关闭</button>
        </div>
      ) : null}

      {mutationError ? (
        <div className="top-error" role="alert">
          <span>{apiErrorMessage(mutationError)}</span>
          <button type="button" onClick={() => { acknowledge.reset(); acknowledgeAll.reset(); }}>关闭</button>
        </div>
      ) : null}

      <section className="table-panel content-panel">
        {activeQuery.isLoading && !activeQuery.data ? (
          <LoadingState />
        ) : activeQuery.isError ? (
          <ErrorState error={activeQuery.error} onRetry={() => void activeQuery.refetch()} />
        ) : tab === 'alarms' ? (
          <>
            {(alarms.data?.items.length ?? 0) === 0 ? (
              <EmptyState
                title="没有匹配的告警"
                description={alarmState === 'Open' ? '当前没有未恢复告警。' : '请调整筛选条件后重试。'}
              />
            ) : (
              <div className="table-scroll">
                <table className="data-table alarms-table">
                  <thead>
                    <tr>
                      <th>状态</th>
                      <th>告警类型</th>
                      <th>采集源</th>
                      <th>告警信息</th>
                      <th>次数</th>
                      <th>触发 / 恢复与持续</th>
                      <th>确认信息</th>
                      <th className="align-right">操作</th>
                    </tr>
                  </thead>
                  <tbody>
                    {alarms.data?.items.map((alarm) => {
                      const open = alarm.state.toLowerCase() === 'open';
                      const durationSecs = elapsedSecondsSince(alarm.openedAt, alarm.resolvedAt, calibratedNowMs);
                      const isRowPending = pendingAckIds.has(alarm.id);
                      const resolvedGroupId = alarm.groupId || (alarm.sourceId ? sourceById.get(alarm.sourceId)?.groupId : undefined);
                      const groupLabel = resolvedGroupId ? (groupNames.get(resolvedGroupId) ?? resolvedGroupId) : undefined;
                      return (
                        <tr key={alarm.id}>
                          <td>
                            <StatusBadge
                              state={open ? (alarm.severity.toLowerCase() === 'critical' ? 'bad' : 'warning') : 'good'}
                              label={stateLabel(alarm.state)}
                              compact
                            />
                          </td>
                          <td>
                            <strong>{kindLabel(alarm.kind)}</strong>
                            <span className="sub-cell">#{alarm.id} · {stateLabel(alarm.severity)}</span>
                          </td>
                          <td>
                            <strong>{alarm.sourceId ? (sourceNames.get(alarm.sourceId) ?? alarm.sourceId) : '管理服务'}</strong>
                            {groupLabel ? <span className="sub-cell">分组：{groupLabel}</span> : null}
                          </td>
                          <td className="message-cell">{alarm.message}</td>
                          <td>{alarm.occurrences}</td>
                          <td>
                            <div>首次 {formatDateTime(alarm.openedAt)}</div>
                            <span className="sub-cell">
                              {alarm.resolvedAt
                                ? `恢复 ${formatDateTime(alarm.resolvedAt)}${durationSecs !== undefined ? `（持续 ${formatDurationCompact(durationSecs)}）` : ''}`
                                : `更新 ${formatDateTime(alarm.updatedAt)}${durationSecs !== undefined ? `（已持续 ${formatDurationCompact(durationSecs)}）` : ''}`}
                            </span>
                          </td>
                          <td>
                            {alarm.acknowledgedAt ? (
                              <>
                                <span className="text-good">已确认</span>
                                <span className="sub-cell">
                                  {alarm.acknowledgedBy || '未知'} · {formatDateTime(alarm.acknowledgedAt)}
                                </span>
                              </>
                            ) : (
                              <span className="text-warning">未确认</span>
                            )}
                          </td>
                          <td className="align-right">
                            <button
                              type="button"
                              className="button button-small button-outline"
                              disabled={Boolean(alarm.acknowledgedAt) || anyAckPending}
                              onClick={() => void handleAcknowledgeOne(alarm.id, alarm.revision)}
                            >
                              <Check size={14} aria-hidden="true" />
                              {isRowPending ? '确认中…' : alarm.acknowledgedAt ? '已确认' : '确认'}
                            </button>
                          </td>
                        </tr>
                      );
                    })}
                  </tbody>
                </table>
              </div>
            )}
            {(alarms.data?.items.length ?? 0) > 0 || (alarms.data?.total ?? 0) > 0 ? (
              <Pagination
                page={alarms.data?.page ?? page}
                pageSize={alarms.data?.pageSize ?? pageSize}
                total={alarms.data?.total ?? 0}
                onPageChange={(nextPage) => update({ page: nextPage })}
                onPageSizeChange={(nextSize) => update({ limit: nextSize, page: 1 })}
              />
            ) : null}
          </>
        ) : tab === 'commands' ? (
          <>
            {(commands.data?.items.length ?? 0) === 0 ? (
              <EmptyState
                title={query || groupId || sourceId || commandStatus ? '没有匹配的命令记录' : '暂无控制命令记录'}
                description="管理台不提供主动发令入口；所有由上位机发起的写点下发与方法调用均自动审计记录在此。"
              />
            ) : (
              <div className={`table-scroll${commands.isFetching ? ' is-refreshing' : ''}`}>
                <table className="data-table commands-table">
                  <thead>
                    <tr>
                      <th>开始 / 完成时间</th>
                      <th>耗时</th>
                      <th>操作</th>
                      <th>分组 / 采集源 / 端口</th>
                      <th>上位机</th>
                      <th>载荷 / 返回</th>
                      <th>状态</th>
                    </tr>
                  </thead>
                  <tbody>
                    {commands.data?.items.map((command) => {
                      const normalized = command.result.toLowerCase();
                      const succeeded = !command.error && (normalized === 'received' || normalized.includes('succeed') || normalized.includes('success'));
                      const waiting = !command.error && normalized === 'waiting';
                      const badgeState = succeeded ? 'good' : waiting ? 'warning' : 'bad';
                      const waitingSeconds = waiting ? elapsedSecondsSince(command.createdAt, undefined, calibratedNowMs) : undefined;
                      return (
                        <tr key={command.id} className="virtual-row">
                          <td>
                            <div>{formatDateTime(command.createdAt)}</div>
                            {command.completedAt ? <span className="sub-cell">完成 {formatDateTime(command.completedAt)}</span> : null}
                          </td>
                          <td>
                            {waiting ? (
                              <span className="text-warning">已等待 {waitingSeconds ?? 0}s</span>
                            ) : command.durationMs !== undefined ? (
                              <span>{command.durationMs} ms</span>
                            ) : (
                              <span className="text-muted">—</span>
                            )}
                          </td>
                          <td>
                            <strong>{commandOperationLabel(command.operation)}</strong>
                            <span className="sub-cell mono-text command-id-cell" title={command.id}>{command.id}</span>
                          </td>
                          <td>
                            <div>{groupNames.get(command.groupId) ?? command.groupId}</div>
                            <span className="sub-cell">
                              {sourceNames.get(command.sourceId) ?? command.sourceId} · 端口 {command.port || '—'}
                            </span>
                          </td>
                          <td>
                            <div>{command.clientName || (command.sessionId ? shortSessionId(command.sessionId) : '—')}</div>
                            {command.remoteAddress ? <span className="sub-cell">{command.remoteAddress}</span> : null}
                          </td>
                          <td className="message-cell">
                            {command.payloadPreview ? <div className="payload-line"><code>请求：{command.payloadPreview}</code></div> : null}
                            {command.response ? <div className="payload-line"><code>返回：{command.response}</code></div> : null}
                            {!command.payloadPreview && !command.response ? <span className="text-muted">—</span> : null}
                          </td>
                          <td className="message-cell">
                            <StatusBadge state={badgeState} label={stateLabel(command.result)} compact />
                            {command.statusCode ? (
                              <span
                                className={`sub-cell ${statusTone(command.statusCode) === 'good' ? 'text-good' : 'text-bad'}`}
                                title={statusCodeTitle(command.statusCode, command.rawStatusCode)}
                              >
                                {statusCodeLabel(command.statusCode)}
                              </span>
                            ) : null}
                            {command.error ? <span className="sub-cell text-bad">{command.error}</span> : null}
                          </td>
                        </tr>
                      );
                    })}
                  </tbody>
                </table>
              </div>
            )}
            {(commands.data?.items.length ?? 0) > 0 || (commands.data?.total ?? 0) > 0 ? (
              <Pagination
                page={commands.data?.page ?? page}
                pageSize={commands.data?.pageSize ?? pageSize}
                total={commands.data?.total ?? 0}
                onPageChange={(nextPage) => update({ page: nextPage })}
                onPageSizeChange={(nextSize) => update({ limit: nextSize, page: 1 })}
              />
            ) : null}
          </>
        ) : tab === 'events' ? (
          <>
            {(events.data?.items.length ?? 0) === 0 ? (
              <EmptyState title="暂无连接历史" description="采集源发生连接、认证、订阅、点表或错误变化时会记录在此。" />
            ) : (
              <div className="table-scroll">
                <table className="data-table">
                  <thead>
                    <tr>
                      <th>时间</th>
                      <th>采集源</th>
                      <th>事件类型</th>
                      <th>原状态</th>
                      <th>新状态</th>
                      <th>详细信息</th>
                    </tr>
                  </thead>
                  <tbody>
                    {events.data?.items.map((event) => {
                      const isErrorKind = event.kind === 'error';
                      const previousLabel = isErrorKind
                        ? (event.previous ? '异常' : '正常')
                        : (event.previous ? stateLabel(event.previous) : '—');
                      const currentLabel = isErrorKind
                        ? (event.current ? '异常' : '已恢复')
                        : stateLabel(event.current);
                      const detailText = isErrorKind
                        ? (event.current || event.message || (event.previous ? `错误已清除（原：${event.previous}）` : '—'))
                        : (event.message ?? '—');

                      return (
                        <tr key={event.id}>
                          <td>{formatDateTime(event.occurredAt)}</td>
                          <td><strong>{sourceNames.get(event.sourceId) ?? event.sourceId}</strong></td>
                          <td>{kindLabel(event.kind)}</td>
                          <td>{previousLabel}</td>
                          <td className={isErrorKind ? (event.current ? 'text-bad' : 'text-good') : undefined}>{currentLabel}</td>
                          <td className="message-cell">{detailText}</td>
                        </tr>
                      );
                    })}
                  </tbody>
                </table>
              </div>
            )}
            {(events.data?.items.length ?? 0) > 0 || (events.data?.total ?? 0) > 0 ? (
              <Pagination
                page={events.data?.page ?? page}
                pageSize={events.data?.pageSize ?? pageSize}
                total={events.data?.total ?? 0}
                onPageChange={(nextPage) => update({ page: nextPage })}
                onPageSizeChange={(nextSize) => update({ limit: nextSize, page: 1 })}
              />
            ) : null}
          </>
        ) : (
          <>
            {(audit.data?.items.length ?? 0) === 0 ? (
              <EmptyState title="暂无操作记录" description="配置变更、切源与告警确认等管理操作均会记录在此。" />
            ) : (
              <div className="table-scroll">
                <table className="data-table">
                  <thead>
                    <tr>
                      <th>时间</th>
                      <th>操作类型</th>
                      <th>操作来源</th>
                      <th>目标对象</th>
                      <th>变更摘要</th>
                    </tr>
                  </thead>
                  <tbody>
                    {audit.data?.items.map((entry) => (
                      <tr key={entry.id}>
                        <td>{formatDateTime(entry.occurredAt)}</td>
                        <td><strong>{kindLabel(entry.kind)}</strong></td>
                        <td>{entry.actor || '—'}</td>
                        <td className="mono-text">{entry.target || '—'}</td>
                        <td className="message-cell">{formatAuditSummary(entry)}</td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            )}
            {(audit.data?.items.length ?? 0) > 0 || (audit.data?.total ?? 0) > 0 ? (
              <Pagination
                page={audit.data?.page ?? page}
                pageSize={audit.data?.pageSize ?? pageSize}
                total={audit.data?.total ?? 0}
                onPageChange={(nextPage) => update({ page: nextPage })}
                onPageSizeChange={(nextSize) => update({ limit: nextSize, page: 1 })}
              />
            ) : null}
          </>
        )}
      </section>
    </div>
  );
}

export function formatAuditSummary(entry: ManagementAudit): string {
  const details = entry.details ?? {};
  const str = (key: string) => (typeof details[key] === 'string' ? (details[key] as string).trim() : '');
  const boolVal = (key: string) => details[key] === true;
  const numVal = (key: string) => (typeof details[key] === 'number' ? details[key] as number : undefined);

  if (entry.kind === 'group.default_source') {
    const prev = str('previous_source_id') || '未设置';
    const next = str('source_id') || '未设置';
    const batch = boolVal('batch_switch') ? '（一键切源）' : '';
    return `默认源：${prev} → ${next}${batch}`;
  }

  if (entry.kind === 'session.selection') {
    const prev = str('previous_source_id') || '未设置';
    const next = str('source_id') || '未设置';
    const client = str('session_client_name');
    const batch = boolVal('batch_switch') ? '（批量切换）' : '';
    return `${client ? `上位机 ${client}：` : ''}${prev} → ${next}${batch}`;
  }

  if (entry.kind === 'alarm.acknowledge_all' || entry.kind === 'alarms.acknowledge_all') {
    const count = numVal('acknowledged_count');
    return count !== undefined ? `批量确认 ${count} 条未恢复告警` : '批量确认未恢复告警';
  }

  if (entry.kind === 'alarm.acknowledge') {
    const src = str('source_id');
    return src ? `确认采集源 ${src} 的告警` : '确认告警';
  }

  if (entry.kind === 'alarm.silence') {
    const src = str('source_id');
    const until = str('until');
    return `${src ? `静默采集源 ${src} 的告警` : '静默告警'}${until ? `（至 ${formatDateTime(until)}）` : ''}`;
  }

  if (entry.kind === 'source.probe' || entry.kind === 'source.probe_draft') {
    const ok = boolVal('ok');
    const err = str('error');
    const ep = str('endpoint');
    const prefix = entry.kind === 'source.probe_draft' ? '保存前测试' : '测试';
    return `${ep ? `${ep} · ` : ''}${prefix}${ok ? '通过' : '失败'}${err ? `（${err}）` : ''}`;
  }

  if (entry.kind === 'source.reconnect') {
    return '手动触发重连采集源';
  }

  if (entry.kind === 'source.rediscover') {
    return '手动触发重连并重新扫描点表';
  }

  if (entry.kind === 'source.create' || entry.kind === 'source.update') {
    const grp = str('group_id');
    return grp ? `所属分组：${grp}` : '已更新采集源配置';
  }

  if (entry.kind === 'configuration.import') {
    const g = numVal('groups');
    const s = numVal('sources');
    if (g !== undefined || s !== undefined) {
      return `导入 ${g ?? 0} 个分组、${s ?? 0} 个采集源`;
    }
    return '导入配置文件';
  }

  // Filter out noisy transport metadata such as user_agent, remote_address, actor
  const omitted = new Set(['user_agent', 'remote_address', 'actor']);
  const meaningful = Object.entries(details)
    .filter(([key, value]) => !omitted.has(key) && value !== undefined && value !== null && value !== '')
    .map(([key, value]) => `${key}: ${typeof value === 'object' ? JSON.stringify(value) : String(value)}`);
  return meaningful.length > 0 ? meaningful.join('；') : '—';
}
