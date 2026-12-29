import { useEffect, useMemo, useRef, useState } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import { AlertCircle, Check, RefreshCw, Volume2, VolumeX } from 'lucide-react';
import { Link, useLocation, useNavigationType, useSearchParams } from 'react-router-dom';
import { api, apiErrorMessage } from '../api/client';
import { useCalculationStatus } from '../api/calculations';
import {
  queryKeys,
  useAcknowledgeAlarm,
  useAlarms,
  useDeviceVersions,
  useManagementAudit,
  useOverview,
  useSilenceAlarm,
  useSourceEvents,
  useSources,
} from '../api/queries';
import type { ManagementAudit, SourceEvent } from '../api/types';
import { CopyTextButton } from '../components/CopyTextButton';
import { Drawer } from '../components/Drawer';
import { FilterBar } from '../components/FilterBar';
import { EmptyState, ErrorState, LoadingState } from '../components/PageState';
import { PageHeader } from '../components/PageHeader';
import { Pagination, readPageSize } from '../components/Pagination';
import { StatusBadge } from '../components/StatusBadge';
import { formatDateTime } from '../lib/format';
import { humanizeTechnicalMessage, kindLabel, operationLabel, stateLabel } from '../lib/labels';
import { useServerOffsetMs } from '../hooks/useServerClock';
import './OperationsPage.css';

type Tab = 'alarms' | 'events' | 'audit';

function isCommunicationRelated(kind: string, message?: string): boolean {
  const haystack = `${kind} ${message ?? ''}`.toLowerCase();
  return /serial|comm|tx|rx|baud|串口|通信|报文/.test(haystack);
}

function SourceDrilldownLinks({ sourceId, includeCommunication = false }: { sourceId: string; includeCommunication?: boolean }) {
  const encoded = encodeURIComponent(sourceId);
  return (
    <div className="sub-cell">
      <span className="row-actions">
        <Link className="table-action-link" to={`/points?source=${encoded}&quality=bad`}>异常点位</Link>
        <span className="row-action-divider" aria-hidden="true" />
        <Link className="table-action-link" to={`/lower-logs?source=${encoded}`}>下级日志</Link>
        <span className="row-action-divider" aria-hidden="true" />
        <Link className="table-action-link" to={`/sources?operations=${encoded}`}>下级运维</Link>
        {includeCommunication ? (
          <>
            <span className="row-action-divider" aria-hidden="true" />
            <Link className="table-action-link" to={`/communication?source=${encoded}`}>串口通信</Link>
          </>
        ) : null}
      </span>
    </div>
  );
}

export default function OperationsPage() {
  const queryClient = useQueryClient();
  const [params, setParams] = useSearchParams();
  const location = useLocation();
  const navigationType = useNavigationType();
  const serializedParams = params.toString();
  const filterUpdates = useRef({ locationKey: location.key, serialized: serializedParams, pending: [] as string[] });
  // HashRouter can defer the render which acknowledges a navigation. A second
  // filter event must merge the last requested URL, not the prior render's URL.
  // Keep intermediate PUSH acknowledgements from discarding a later update;
  // browser back/forward (POP) and external links always restore their own URL.
  if (filterUpdates.current.locationKey !== location.key) {
    const state = filterUpdates.current;
    const acknowledged = state.pending.lastIndexOf(serializedParams);
    state.locationKey = location.key;
    if (navigationType === 'POP' || acknowledged < 0) {
      state.pending = [];
      state.serialized = serializedParams;
    } else {
      state.pending.splice(0, acknowledged + 1);
      state.serialized = state.pending.length > 0 ? state.pending[state.pending.length - 1] : serializedParams;
    }
  }
  const PAGE_SIZE = readPageSize(params, 50);
  const tab = (['alarms', 'events', 'audit'].includes(params.get('tab') ?? '') ? params.get('tab') : 'alarms') as Tab;
  const page = Math.max(1, Number(params.get('page') ?? 1) || 1);
  const query = params.get('q') ?? '';
  const sourceId = params.get('source') ?? '';
  const selectedState = params.get('state') ?? (tab === 'alarms' ? 'Open' : 'all');
  const state = selectedState === 'all' ? '' : selectedState;
  const range = params.get('range') ?? (tab === 'alarms' && selectedState === 'Open' ? 'all' : '24h');
  const customFrom = params.get('from') ?? '';
  const customTo = params.get('to') ?? '';
  const serverOffsetMs = useServerOffsetMs();
  const [draft, setDraft] = useState(query);
  const [relativeNow, setRelativeNow] = useState(() => Date.now());
  const [selectedAlarmIds, setSelectedAlarmIds] = useState<number[]>([]);
  const [confirmBatchAck, setConfirmBatchAck] = useState(false);
  const [batchBusy, setBatchBusy] = useState(false);
  const [batchError, setBatchError] = useState('');
  const [activeAudit, setActiveAudit] = useState<AuditLifecycle | null>(null);
  useEffect(() => setDraft(query), [query]);
  useEffect(() => {
    setSelectedAlarmIds([]);
    setConfirmBatchAck(false);
    setBatchError('');
    setActiveAudit(null);
  }, [tab, page, PAGE_SIZE, query, sourceId, selectedState, range, customFrom, customTo]);
  useEffect(() => {
    if (range === 'all' || range === 'custom') return;
    const timer = window.setInterval(() => setRelativeNow(Date.now()), 30_000);
    return () => window.clearInterval(timer);
  }, [range]);
  const sources = useSources();
  const overview = useOverview();
  const calculation = useCalculationStatus();
  const versions = useDeviceVersions({ page: 1, pageSize: 1 });
  const bounds = useMemo(() => timeBounds(range, customFrom, customTo, relativeNow), [range, customFrom, customTo, relativeNow]);
  // Before 08:00 the "today from 08:00" window starts in the future; an empty list would read as "nothing happened".
  const timeError = timeRangeError(range, bounds, relativeNow);
  const listParams = { page, pageSize: PAGE_SIZE, query, sourceId, status: state, ...bounds };
  const alarms = useAlarms(listParams, tab === 'alarms' && !timeError);
  const events = useSourceEvents(listParams, tab === 'events' && !timeError);
  const audit = useManagementAudit({ page, pageSize: PAGE_SIZE, query, ...bounds }, tab === 'audit' && !timeError);
  const acknowledge = useAcknowledgeAlarm();
  const silence = useSilenceAlarm();
  const mutationError = acknowledge.error ?? silence.error;

  const activeQuery = tab === 'alarms' ? alarms : tab === 'events' ? events : audit;
  const refresh = () => {
    if (timeError) return;
    // Relative windows remain live: never pin an upper bound that filters out
    // events arriving after this page opened. Moving the lower bound changes
    // the query key; do not also refetch the obsolete key.
    const now = Date.now();
    if (range !== 'all' && range !== 'custom' && now !== relativeNow) setRelativeNow(now);
    else void activeQuery.refetch();
  };
  const sourceNames = useMemo(() => new Map((sources.data ?? []).map((source) => [source.id, source.name || source.id])), [sources.data]);
  const groupedEvents = useMemo(() => groupSourceEvents(events.data?.items ?? []), [events.data?.items]);
  const groupedAudit = useMemo(() => groupAuditLifecycle(audit.data?.items ?? []), [audit.data?.items]);
  const pageAlarms = alarms.data?.items ?? [];
  const unackPageAlarms = useMemo(() => pageAlarms.filter((alarm) => !alarm.acknowledgedAt), [pageAlarms]);
  const selectedIdSet = useMemo(() => new Set(selectedAlarmIds), [selectedAlarmIds]);
  const selectedAlarms = useMemo(
    () => unackPageAlarms.filter((alarm) => selectedIdSet.has(alarm.id)),
    [unackPageAlarms, selectedIdSet],
  );
  const selectedCriticalOpenCount = useMemo(
    () =>
      selectedAlarms.filter(
        (alarm) => alarm.state.toLowerCase() === 'open' && alarm.severity.toLowerCase() === 'critical',
      ).length,
    [selectedAlarms],
  );
  const allPageUnackSelected = unackPageAlarms.length > 0 && selectedAlarms.length === unackPageAlarms.length;
  const globalUnacknowledgedCount = !overview.isError ? (overview.data?.unacknowledgedAlarms ?? 0) : 0;

  const qualityItems = [
    { to: '/points?quality=Bad', label: '采集点非 Good', ...qualityAttention(overview, overview.data?.badPoints, '当前变量质量') },
    { to: '/calculations?quality=bad', label: '计算结果非 Good', ...qualityAttention(calculation, calculation.data?.badCount, '中央计算质量') },
    { to: '/device-versions?status=failed', label: '设备版本异常', ...qualityAttention(versions, versions.data ? versions.data.summary.failed + versions.data.summary.mismatch : undefined, '失败或类型不一致') },
  ];

  const toggleAlarmSelection = (alarmId: number) => {
    setConfirmBatchAck(false);
    setSelectedAlarmIds((current) =>
      current.includes(alarmId) ? current.filter((id) => id !== alarmId) : [...current, alarmId],
    );
  };

  const toggleSelectAllPageUnack = () => {
    setConfirmBatchAck(false);
    if (allPageUnackSelected) setSelectedAlarmIds([]);
    else setSelectedAlarmIds(unackPageAlarms.map((alarm) => alarm.id));
  };

  const handleBatchAcknowledge = async () => {
    if (batchBusy || selectedAlarms.length === 0) return;
    setBatchBusy(true);
    setBatchError('');
    const succeededIds = new Set<number>();
    const failures: string[] = [];
    try {
      for (const alarm of selectedAlarms) {
        try {
          await api.acknowledgeAlarm(alarm.id, alarm.revision);
          succeededIds.add(alarm.id);
        } catch (error) {
          failures.push(`#${alarm.id}：${apiErrorMessage(error)}`);
        }
      }
    } finally {
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: queryKeys.allAlarms }),
        queryClient.invalidateQueries({ queryKey: queryKeys.overview }),
        queryClient.invalidateQueries({ queryKey: queryKeys.allManagementAudit }),
      ]);
      setSelectedAlarmIds((current) => current.filter((id) => !succeededIds.has(id)));
      setConfirmBatchAck(false);
      if (failures.length > 0) {
        setBatchError(
          `批量确认部分失败（成功 ${succeededIds.size} 条，失败 ${failures.length} 条）：${failures.join('；')}`,
        );
      }
      setBatchBusy(false);
    }
  };

  const activeAuditEntry = activeAudit ? (activeAudit.completed ?? activeAudit.requested ?? activeAudit.single) : undefined;
  const activeAuditOutcome = auditOutcome(activeAuditEntry);
  const activeAuditPayload = activeAudit
    ? JSON.stringify(
        {
          requested: activeAudit.requested?.details,
          completed: activeAudit.completed?.details,
          single: activeAudit.single?.details,
        },
        null,
        2,
      )
    : '';
  const activeAuditOperationId = activeAuditEntry?.details?.operation_id
    ? String(activeAuditEntry.details.operation_id)
    : '';

  const update = (next: Record<string, string | number | undefined>) => {
    const value = new URLSearchParams(filterUpdates.current.serialized);
    for (const [key, item] of Object.entries(next)) {
      if (item === undefined || item === '' || (key === 'page' && item === 1)) value.delete(key);
      else value.set(key, String(item));
    }
    const serialized = value.toString();
    if (serialized === filterUpdates.current.serialized) return;
    filterUpdates.current.serialized = serialized;
    filterUpdates.current.pending.push(serialized);
    setParams(value);
  };

  return (
    <div className="page ops-page">
      <PageHeader
        title="告警与审计"
        code="OPERATIONS"
        description="查看下级状态历史、确认告警并追溯所有管理操作。"
        actions={<button className="button button-secondary" type="button" onClick={refresh}><RefreshCw size={16} aria-hidden="true" />刷新</button>}
      />

      {tab === 'alarms' ? (
        <section className="quality-attention-strip ops-quality-ribbon" aria-label="当前数据质量关注项">
          {qualityItems.map((item) => (
            <Link key={item.to} to={item.to} data-tone={item.tone}>
              <div className="ops-quality-head">
                <span>{item.label}</span>
                <strong className={typeof item.count === 'number' ? 'mono' : undefined}>{item.count}</strong>
              </div>
              <small title={item.description}>{item.description}</small>
            </Link>
          ))}
          <div className="ops-scope-note">
            <div className="ops-quality-head">
              <span>本页告警范围</span>
              <strong>OPC 链路</strong>
            </div>
            <small>连接、会话、订阅和目录</small>
          </div>
        </section>
      ) : null}

      {!timeError && (batchError || mutationError) ? (
        <div className="inline-notice notice-error ops-inline-alert" role="alert">
          <AlertCircle size={15} aria-hidden="true" />
          <span>{batchError || apiErrorMessage(mutationError)}</span>
        </div>
      ) : null}

      <section className="table-panel content-panel ops-workspace">
        <div className="ops-panel-head">
          <div className="tabs-bar ops-tabs-bar" role="tablist" aria-label="运维记录">
            {([['alarms', '告警'], ['events', '状态历史'], ['audit', '管理审计']] as const).map(([value, label]) => (
              <button
                key={value}
                type="button"
                role="tab"
                aria-selected={tab === value}
                className={`tab-pill${tab === value ? ' active' : ''}`}
                onClick={() => {
                  setDraft('');
                  update({ tab: value, page: 1, q: '', source: value === 'audit' ? '' : sourceId, state: value === 'alarms' ? 'Open' : '' });
                }}
              >
                {label}
                {value === 'alarms' && globalUnacknowledgedCount > 0 ? (
                  <span className="count-badge count-badge-bad mono ops-tab-badge" aria-hidden="true">
                    {globalUnacknowledgedCount}
                  </span>
                ) : null}
              </button>
            ))}
          </div>

          <div className="ops-head-tools">
            {tab === 'alarms' && !timeError && alarms.data ? (
              selectedAlarms.length > 0 ? (
                <div className="ops-batch-bar">
                  <span>
                    已选 <b className="mono">{selectedAlarms.length}</b> 条
                  </span>
                  {!confirmBatchAck ? (
                    <>
                      <button
                        type="button"
                        className="button button-primary btn-compact"
                        disabled={batchBusy}
                        onClick={() => setConfirmBatchAck(true)}
                      >
                        <Check size={13} aria-hidden="true" />
                        批量确认 ({selectedAlarms.length})
                      </button>
                      <button
                        type="button"
                        className="button button-secondary btn-compact"
                        disabled={batchBusy}
                        onClick={() => {
                          setSelectedAlarmIds([]);
                          setConfirmBatchAck(false);
                        }}
                      >
                        取消
                      </button>
                    </>
                  ) : (
                    <>
                      <button
                        type="button"
                        className="button button-danger btn-compact"
                        disabled={batchBusy}
                        onClick={() => void handleBatchAcknowledge()}
                      >
                        {batchBusy
                          ? '提交中…'
                          : selectedCriticalOpenCount > 0
                            ? `确认提交（含 ${selectedCriticalOpenCount} 条严重未恢复）`
                            : `确认提交（${selectedAlarms.length} 条）`}
                      </button>
                      <button
                        type="button"
                        className="button button-secondary btn-compact"
                        disabled={batchBusy}
                        onClick={() => setConfirmBatchAck(false)}
                      >
                        取消
                      </button>
                    </>
                  )}
                </div>
              ) : (
                <>
                  <span className="ops-count-summary">
                    筛选共 <b className="mono">{alarms.data.total}</b> 条 · 本页未确认 <b className="mono">{unackPageAlarms.length}</b> 条
                  </span>
                  {unackPageAlarms.length > 0 ? (
                    <button
                      type="button"
                      className="button button-secondary btn-compact"
                      disabled={batchBusy}
                      onClick={toggleSelectAllPageUnack}
                    >
                      全选本页
                    </button>
                  ) : null}
                </>
              )
            ) : !timeError && activeQuery.data ? (
              <span className="ops-count-summary">
                筛选共 <b className="mono">{activeQuery.data.total}</b> 条
              </span>
            ) : null}
          </div>
        </div>

        <FilterBar
          className="ops-filter-bar"
          searchValue={draft}
          onSearchChange={setDraft}
          searchPlaceholder="搜索来源、类型、目标或信息"
          onSubmit={() => update({ q: draft.trim(), page: 1 })}
          enableSlashShortcut
        >
          {tab !== 'audit' ? (
            <label className="field inline-field">
              <span>来源</span>
              <select value={sourceId} onChange={(event) => update({ source: event.target.value, page: 1 })}>
                <option value="">全部来源</option>
                {sourceId && !sources.data?.some((source) => source.id === sourceId) ? <option value={sourceId}>{sourceId}</option> : null}
                {(sources.data ?? []).map((source) => <option key={source.id} value={source.id}>{source.name || source.id}</option>)}
              </select>
            </label>
          ) : null}
          {tab === 'alarms' ? (
            <label className="field inline-field">
              <span>状态</span>
              <select aria-label="告警状态" value={state || 'all'} onChange={(event) => update({ state: event.target.value, page: 1 })}>
                <option value="all">全部</option>
                <option value="Open">未恢复</option>
                <option value="Resolved">已恢复</option>
              </select>
            </label>
          ) : null}
          <label className="field inline-field">
            <span>时间范围</span>
            <select aria-label="时间范围" value={range} onChange={(event) => { setRelativeNow(Date.now()); update({ range: event.target.value, from: '', to: '', page: 1 }); }}>
              <option value="1h">最近 1 小时</option>
              <option value="24h">最近 24 小时</option>
              <option value="today8">今天 08:00 起</option>
              <option value="all">全部记录</option>
              <option value="custom">自定义</option>
            </select>
          </label>
          {range === 'custom' ? (
            <>
              <label className="field inline-field"><span>开始</span><input type="datetime-local" value={toLocalInput(customFrom)} onChange={(event) => update({ from: toISO(event.target.value), page: 1 })} /></label>
              <label className="field inline-field"><span>结束</span><input type="datetime-local" value={toLocalInput(customTo)} onChange={(event) => update({ to: toISO(event.target.value), page: 1 })} /></label>
            </>
          ) : null}
        </FilterBar>

        {timeError ? <p className="field-error" role="alert">{timeError}</p> : activeQuery.isLoading && !activeQuery.data ? <LoadingState /> : activeQuery.isError ? <ErrorState error={activeQuery.error} onRetry={() => void activeQuery.refetch()} /> : tab === 'alarms' ? (
          (alarms.data?.items.length ?? 0) === 0 ? (
            <EmptyState
              title="没有匹配的 OPC 链路告警"
              description={state === 'Open' ? '连接、会话、订阅和目录当前没有未恢复告警；采集、计算及版本异常请查看上方质量关注项。' : '调整筛选条件后重试。'}
            />
          ) : (
            <div className="table-scroll table-scroll-frame ops-table-frame">
              <table className="data-table responsive-table ops-table">
                <thead>
                  <tr>
                    <th className="ops-check-col">
                      <input
                        type="checkbox"
                        aria-label="全选本页未确认告警"
                        checked={allPageUnackSelected}
                        disabled={unackPageAlarms.length === 0 || batchBusy}
                        onChange={toggleSelectAllPageUnack}
                      />
                    </th>
                    <th>状态 / 级别</th>
                    <th>告警 / 来源</th>
                    <th>信息 / 关联排障</th>
                    <th className="align-right">次数</th>
                    <th>发生 / 更新时间</th>
                    <th className="align-right">确认 / 操作</th>
                  </tr>
                </thead>
                <tbody>
                  {alarms.data?.items.map((alarm) => {
                    const open = alarm.state.toLowerCase() === 'open';
                    const isCritical = alarm.severity.toLowerCase() === 'critical';
                    const serverNow = Date.now() + serverOffsetMs;
                    const silenced = Boolean(alarm.silencedUntil && new Date(alarm.silencedUntil).getTime() > serverNow);
                    const rowClass = open
                      ? isCritical
                        ? 'health-row health-row-bad'
                        : 'health-row health-row-warning'
                      : undefined;
                    const sourceDisplay = sourceNames.get(alarm.sourceId ?? '') ?? alarm.sourceId ?? '管理程序';
                    return (
                      <tr key={alarm.id} className={rowClass}>
                        <td data-label="选择" className="ops-check-col">
                          <input
                            type="checkbox"
                            aria-label={`选择告警 #${alarm.id}`}
                            checked={selectedIdSet.has(alarm.id)}
                            disabled={Boolean(alarm.acknowledgedAt) || batchBusy}
                            onChange={() => toggleAlarmSelection(alarm.id)}
                          />
                        </td>
                        <td data-label="状态 / 级别">
                          <StatusBadge
                            state={open ? (isCritical ? 'bad' : 'warning') : 'good'}
                            label={stateLabel(alarm.state)}
                            compact
                          />
                          <div className="ops-severity-row">
                            <span
                              className={`pill-badge ops-mini-pill ${
                                !open ? 'pill-neutral' : isCritical ? 'pill-bad' : 'pill-warning'
                              }`}
                            >
                              {stateLabel(alarm.severity)}
                            </span>
                            {silenced ? (
                              <span
                                className="pill-badge pill-neutral ops-mini-pill"
                                title={`静默至 ${formatDateTime(alarm.silencedUntil)}`}
                              >
                                静默中
                              </span>
                            ) : null}
                          </div>
                        </td>
                        <td data-label="告警 / 来源">
                          <div className="ops-alarm-title-line">
                            <strong>{kindLabel(alarm.kind)}</strong>
                            <span className="mono ops-alarm-id">#{alarm.id}</span>
                            <span className="ops-compact-copy">
                              <CopyTextButton value={String(alarm.id)} label="复制告警编号" />
                            </span>
                          </div>
                          <div className="sub-cell ops-source-line">
                            <span className="ops-source-name" title={alarm.sourceId ? `${sourceDisplay} (${alarm.sourceId})` : sourceDisplay}>
                              {sourceDisplay}
                            </span>
                            {alarm.sourceId ? (
                              <span className="ops-compact-copy">
                                <CopyTextButton value={alarm.sourceId} label="复制来源 ID" />
                              </span>
                            ) : null}
                          </div>
                        </td>
                        <td data-label="信息 / 关联排障" className="message-cell">
                          <div>{alarm.message}</div>
                          {alarm.sourceId ? (
                            <SourceDrilldownLinks sourceId={alarm.sourceId} includeCommunication={isCommunicationRelated(alarm.kind, alarm.message)} />
                          ) : null}
                        </td>
                        <td data-label="次数" className="align-right mono">{alarm.occurrences}</td>
                        <td data-label="发生 / 更新时间">
                          <div className="mono ops-time-cell">{formatDateTime(alarm.openedAt)}</div>
                          <span className="sub-cell ops-time-cell">
                            更新 <span className="mono">{formatDateTime(alarm.updatedAt)}</span>
                          </span>
                        </td>
                        <td data-label="确认 / 操作" className="align-right ops-action-cell">
                          <div className="ops-ack-status">
                            {alarm.acknowledgedAt ? (
                              <span className="text-good">
                                已确认{alarm.acknowledgedBy ? ` · ${alarm.acknowledgedBy}` : ''}
                              </span>
                            ) : (
                              <span className="text-warning">未确认</span>
                            )}
                          </div>
                          <div className="row-actions">
                            <button
                              type="button"
                              className={`button button-small ${alarm.acknowledgedAt ? 'button-secondary' : 'button-outline'} btn-compact`}
                              disabled={Boolean(alarm.acknowledgedAt) || acknowledge.isPending || batchBusy}
                              onClick={() => acknowledge.mutate({ id: alarm.id, revision: alarm.revision })}
                            >
                              <Check size={13} aria-hidden="true" />确认
                            </button>
                            <button
                              type="button"
                              className="button button-small button-secondary btn-compact"
                              disabled={!open || silence.isPending || batchBusy}
                              onClick={() =>
                                silence.mutate({
                                  id: alarm.id,
                                  revision: alarm.revision,
                                  until: silenced ? undefined : new Date(Date.now() + serverOffsetMs + 60 * 60 * 1000).toISOString(),
                                })
                              }
                            >
                              {silenced ? <Volume2 size={13} aria-hidden="true" /> : <VolumeX size={13} aria-hidden="true" />}
                              {silenced ? '取消静默' : '静默 1 小时'}
                            </button>
                          </div>
                        </td>
                      </tr>
                    );
                  })}
                </tbody>
              </table>
            </div>
          )
        ) : tab === 'events' ? (
          (events.data?.items.length ?? 0) === 0 ? <EmptyState title="暂无状态历史" /> : (
            <div className="table-scroll table-scroll-frame ops-table-frame-compact">
              <table className="data-table responsive-table ops-table">
                <thead>
                  <tr>
                    <th>时间</th>
                    <th>来源</th>
                    <th>状态变化</th>
                    <th>信息 / 关联排障</th>
                  </tr>
                </thead>
                <tbody>
                  {groupedEvents.map((group) => {
                    const combinedMessages = group.items.map((event) => event.message).filter(Boolean).map((message) => humanizeTechnicalMessage(message)).join('；');
                    const includeComm = group.items.some((event) => isCommunicationRelated(event.kind, event.message));
                    const hasBadEvent = group.items.some((event) => event.kind === 'error' || eventStateTone(event.current) === 'bad');
                    const hasWarnEvent = !hasBadEvent && group.items.some((event) => eventStateTone(event.current) === 'warning');
                    const rowClass = hasBadEvent
                      ? 'health-row health-row-bad'
                      : hasWarnEvent
                        ? 'health-row health-row-warning'
                        : undefined;
                    const sourceDisplay = sourceNames.get(group.sourceId) ?? group.sourceId;
                    return (
                      <tr key={group.key} className={rowClass}>
                        <td data-label="时间" className="mono ops-time-cell">{formatDateTime(group.occurredAt)}</td>
                        <td data-label="来源">
                          <strong className="ops-source-name" title={sourceDisplay}>{sourceDisplay}</strong>
                          {group.sourceId ? (
                            <div className="sub-cell ops-source-line">
                              <span className="mono">{group.sourceId}</span>
                              <span className="ops-compact-copy">
                                <CopyTextButton value={group.sourceId} label="复制来源 ID" />
                              </span>
                            </div>
                          ) : null}
                        </td>
                        <td data-label="状态变化">
                          <strong>{group.items.length > 1 ? '同一轮连接状态更新' : kindLabel(group.items[0].kind)}</strong>
                          <div className="ops-transition-list">
                            {group.items.map((event) => {
                              const prevText = event.previous ? stateLabel(event.previous) : '—';
                              const currText = stateLabel(event.current);
                              const renderAsErrorText =
                                event.kind === 'error' || prevText.length > 24 || currText.length > 24;
                              return (
                                <div key={event.id} className="ops-transition-row">
                                  <b>{kindLabel(event.kind)}</b>
                                  {renderAsErrorText ? (
                                    <span className="ops-transition-error text-bad">
                                      {event.previous ? `${prevText} → ` : ''}{currText}
                                    </span>
                                  ) : (
                                    <span className="ops-transition-pills">
                                      <span className={`pill-badge ops-state-pill pill-${eventStateTone(event.previous)}`}>
                                        {prevText}
                                      </span>
                                      <span className="ops-transition-arrow" aria-hidden="true">→</span>
                                      <span className={`pill-badge ops-state-pill pill-${eventStateTone(event.current)}`}>
                                        {currText}
                                      </span>
                                    </span>
                                  )}
                                </div>
                              );
                            })}
                          </div>
                        </td>
                        <td data-label="信息" className="message-cell">
                          <div>{combinedMessages || '—'}</div>
                          {group.sourceId ? <SourceDrilldownLinks sourceId={group.sourceId} includeCommunication={includeComm} /> : null}
                        </td>
                      </tr>
                    );
                  })}
                </tbody>
              </table>
            </div>
          )
        ) : (
          (audit.data?.items.length ?? 0) === 0 ? <EmptyState title="暂无管理审计" /> : (
            <div className="table-scroll table-scroll-frame ops-table-frame-compact">
              <table className="data-table responsive-table ops-table management-audit-table">
                <thead>
                  <tr>
                    <th>时间</th>
                    <th>操作</th>
                    <th>操作者 / 目标</th>
                    <th>结果</th>
                    <th>摘要</th>
                    <th className="align-right">技术明细</th>
                  </tr>
                </thead>
                <tbody>
                  {groupedAudit.map((row) => {
                    const entry = row.completed ?? row.requested ?? row.single;
                    const outcome = auditOutcome(entry);
                    const badgeState =
                      outcome === 'success'
                        ? 'good'
                        : outcome === 'pending' || outcome === 'warning'
                          ? 'warning'
                          : outcome === 'unknown'
                            ? 'unknown'
                            : 'bad';
                    const rowClass =
                      badgeState === 'bad'
                        ? 'health-row health-row-bad'
                        : badgeState === 'warning'
                          ? 'health-row health-row-warning'
                          : undefined;
                    return entry ? (
                      <tr key={row.key} className={rowClass}>
                        <td data-label="时间" className="mono ops-time-cell">{formatDateTime(entry.occurredAt)}</td>
                        <td data-label="操作">
                          <strong>{operationLabel(String(entry.details?.action ?? kindLabel(entry.kind)))}</strong>
                          <span className="sub-cell">{row.requested && row.completed ? '请求与完成已关联' : kindLabel(entry.kind)}</span>
                        </td>
                        <td data-label="操作者 / 目标">
                          {entry.actor || '系统'}
                          <div className="sub-cell ops-source-line">
                            <span className="ops-source-name mono" title={entry.target}>{entry.target}</span>
                            {entry.target ? (
                              <span className="ops-compact-copy">
                                <CopyTextButton value={entry.target} label="复制目标" />
                              </span>
                            ) : null}
                          </div>
                        </td>
                        <td data-label="结果">
                          <StatusBadge state={badgeState} label={stateLabel(outcome)} compact />
                        </td>
                        <td data-label="摘要" className="message-cell">{auditSummary(entry)}</td>
                        <td data-label="技术明细" className="align-right">
                          <button
                            type="button"
                            className="button button-outline btn-compact"
                            onClick={() => setActiveAudit(row)}
                          >
                            查看 JSON
                          </button>
                        </td>
                      </tr>
                    ) : null;
                  })}
                </tbody>
              </table>
            </div>
          )
        )}
        {!timeError && !activeQuery.isError && activeQuery.data ? (
          <Pagination onPageSizeChange={(size) => update({ size, page: 1 })} page={activeQuery.data.page ?? page} pageSize={PAGE_SIZE} total={activeQuery.data.total} onPageChange={(value) => update({ page: value })} />
        ) : null}
      </section>

      <Drawer
        open={Boolean(activeAudit)}
        title="审计技术明细"
        className="ops-audit-drawer"
        onClose={() => setActiveAudit(null)}
      >
        {activeAudit && activeAuditEntry ? (
          <>
            <dl className="drawer-summary">
              <div>
                <dt>操作</dt>
                <dd>{operationLabel(String(activeAuditEntry.details?.action ?? kindLabel(activeAuditEntry.kind)))}</dd>
              </div>
              <div>
                <dt>结果</dt>
                <dd>
                  <StatusBadge
                    state={
                      activeAuditOutcome === 'success'
                        ? 'good'
                        : activeAuditOutcome === 'pending' || activeAuditOutcome === 'warning'
                          ? 'warning'
                          : activeAuditOutcome === 'unknown'
                            ? 'unknown'
                            : 'bad'
                    }
                    label={stateLabel(activeAuditOutcome)}
                    compact
                  />
                </dd>
              </div>
              <div>
                <dt>操作者</dt>
                <dd>{activeAuditEntry.actor || '系统'}</dd>
              </div>
              <div>
                <dt>目标</dt>
                <dd className="mono">{activeAuditEntry.target || '—'}</dd>
              </div>
              {activeAuditOperationId ? (
                <div>
                  <dt>操作编号</dt>
                  <dd className="mono">{activeAuditOperationId}</dd>
                </div>
              ) : null}
              {activeAudit.requested ? (
                <div>
                  <dt>请求时间</dt>
                  <dd className="mono">{formatDateTime(activeAudit.requested.occurredAt)}</dd>
                </div>
              ) : null}
              {activeAudit.completed ? (
                <div>
                  <dt>完成时间</dt>
                  <dd className="mono">{formatDateTime(activeAudit.completed.occurredAt)}</dd>
                </div>
              ) : null}
              {activeAudit.single ? (
                <div>
                  <dt>发生时间</dt>
                  <dd className="mono">{formatDateTime(activeAudit.single.occurredAt)}</dd>
                </div>
              ) : null}
            </dl>
            <div className="ops-audit-json-head">
              <h3 className="drawer-section-title">JSON 明细</h3>
              <CopyTextButton value={activeAuditPayload} label="复制 JSON" />
            </div>
            <pre className="ops-audit-json mono">{activeAuditPayload}</pre>
          </>
        ) : null}
      </Drawer>
    </div>
  );
}

function qualityAttention(
  query: { isError: boolean; isPending: boolean },
  count: number | undefined,
  description: string,
): { count: number | string; description: string; tone?: 'bad' | 'warning' } {
  if (query.isError) {
    return {
      count: count ?? '未知',
      description: `${description} · ${count === undefined ? '读取失败' : '刷新失败，仅为上次快照'}`,
      tone: typeof count === 'number' && count > 0 ? 'bad' : 'warning',
    };
  }
  if (count === undefined) {
    return {
      count: query.isPending ? '读取中' : '未知',
      description: `${description} · 尚无有效快照`,
      tone: query.isPending ? undefined : 'warning',
    };
  }
  return { count, description, tone: count > 0 ? 'bad' : undefined };
}

function eventStateTone(value?: string): 'good' | 'warning' | 'bad' | 'neutral' {
  const normalized = (value ?? '').trim().toLowerCase();
  if (!normalized || normalized === '—' || normalized === 'unknown' || normalized === 'disabled') return 'neutral';
  if (['connected', 'active', 'running', 'ready', 'valid', 'complete', 'healthy', 'enabled', 'succeeded', 'success'].includes(normalized)) {
    return 'good';
  }
  if (['connecting', 'reconnecting', 'creating', 'starting', 'discovering', 'degraded', 'warning', 'pending', 'cached', 'stale'].includes(normalized)) {
    return 'warning';
  }
  if (
    normalized.startsWith('bad')
    || ['disconnected', 'inactive', 'stopped', 'closed', 'catalogconflict', 'failed', 'error', 'timedout', 'timeout', 'offline', 'critical'].includes(normalized)
  ) {
    return 'bad';
  }
  return 'neutral';
}

function timeRangeError(range: string, bounds: { from?: string; to?: string }, nowMs: number): string {
  if (range === 'custom') {
    const from = bounds.from ? Date.parse(bounds.from) : undefined;
    const to = bounds.to ? Date.parse(bounds.to) : undefined;
    if ((from !== undefined && !Number.isFinite(from)) || (to !== undefined && !Number.isFinite(to))) return '自定义时间无效，请重新选择开始和结束时间。';
    if (from !== undefined && to !== undefined && from > to) return '开始时间不能晚于结束时间，请调整自定义时间范围。';
  }
  if (range === 'today8' && bounds.from && Date.parse(bounds.from) > nowMs) return '今天 08:00 尚未到达，该时间范围暂无记录；请改选最近 1 小时或最近 24 小时。';
  return '';
}

function timeBounds(range: string, customFrom: string, customTo: string, nowMs: number): { from?: string; to?: string } {
  const now = new Date(nowMs);
  if (range === 'all') return {};
  if (range === 'custom') return { from: customFrom || undefined, to: customTo || undefined };
  if (range === 'today8') {
    const from = new Date(now);
    from.setHours(8, 0, 0, 0);
    return { from: from.toISOString() };
  }
  const hours = range === '1h' ? 1 : 24;
  return { from: new Date(now.getTime() - hours * 60 * 60 * 1000).toISOString() };
}

function toLocalInput(value: string): string {
  if (!value) return '';
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return '';
  const local = new Date(date.getTime() - date.getTimezoneOffset() * 60_000);
  return local.toISOString().slice(0, 16);
}

function toISO(value: string): string {
  if (!value) return '';
  const date = new Date(value);
  return Number.isNaN(date.getTime()) ? '' : date.toISOString();
}

interface SourceEventGroup {
  key: string;
  sourceId: string;
  occurredAt: string;
  items: SourceEvent[];
}

function groupSourceEvents(items: SourceEvent[]): SourceEventGroup[] {
  const result: SourceEventGroup[] = [];
  for (const item of items) {
    const bucket = Math.floor(new Date(item.occurredAt).getTime() / 1000);
    const key = `${item.sourceId}:${bucket}`;
    const previous = result[result.length - 1];
    if (previous?.key === key) previous.items.push(item);
    else result.push({ key, sourceId: item.sourceId, occurredAt: item.occurredAt, items: [item] });
  }
  return result;
}

interface AuditLifecycle {
  key: string;
  requested?: ManagementAudit;
  completed?: ManagementAudit;
  single?: ManagementAudit;
}

function groupAuditLifecycle(items: ManagementAudit[]): AuditLifecycle[] {
  const rows: AuditLifecycle[] = [];
  const operations = new Map<string, AuditLifecycle>();
  for (const item of items) {
    const operationId = String(item.details?.operation_id ?? '');
    if (!operationId || !item.kind.startsWith('source.operation.')) {
      rows.push({ key: `single:${item.id}`, single: item });
      continue;
    }
    let row = operations.get(operationId);
    if (!row) {
      row = { key: `operation:${operationId}` };
      operations.set(operationId, row);
      rows.push(row);
    }
    if (item.kind.endsWith('.requested')) row.requested = item;
    else row.completed = item;
  }
  return rows;
}

function auditOutcome(entry?: ManagementAudit): string {
  if (!entry) return 'unknown';
  const details = entry.details ?? {};
  const state = String(details.version_state ?? '').toLowerCase();
  if (details.last_version_error || state.includes('fail') || state.includes('error') || state.includes('timeout')) return 'failed';
  if (details.type_mismatch === true) return 'warning';
  return String(details.outcome ?? (entry.kind.endsWith('.requested') ? 'pending' : 'success')).toLowerCase();
}

function auditSummary(entry: ManagementAudit): string {
  const details = entry.details ?? {};
  const pieces: string[] = [];
  if (details.port_id) pieces.push(`串口 ${details.port_id}`);
  if (details.device_id) pieces.push(`站点 ${details.device_id}`);
  if (details.module_type) pieces.push(`模块类型 ${stateLabel(String(details.module_type))}`);
  if (details.log_level) pieces.push(`日志等级 ${details.log_level}`);
  if (details.version_state) pieces.push(`版本状态 ${stateLabel(String(details.version_state))}`);
  if (details.communication_module_version) pieces.push(`通信模块 ${details.communication_module_version}`);
  if (details.plc_version) pieces.push(`PLC ${details.plc_version}`);
  if (details.duration_ms !== undefined) pieces.push(`耗时 ${details.duration_ms} ms`);
  if (details.last_version_error) pieces.push(humanizeTechnicalMessage(String(details.last_version_error)));
  return pieces.join(' · ') || `revision ${entry.revision}`;
}
