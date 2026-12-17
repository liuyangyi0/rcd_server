import { useMemo, useState } from 'react';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import {
  AlertTriangle,
  ArrowLeftRight,
  BellRing,
  CheckCircle2,
  ChevronDown,
  ChevronUp,
  Clock,
  Pencil,
  PlugZap,
  Plus,
  RefreshCw,
  ServerOff,
  ShieldAlert,
  Split,
  Tags,
  Trash2,
} from 'lucide-react';
import { NavLink } from 'react-router-dom';
import { api, apiErrorMessage } from '../api/client';
import { parseStatusCode } from '../api/normalizers';
import { queryKeys, useAlarms, useGroups, useHealth, useOverview, useSessions, useSources, useSystemInfo } from '../api/queries';
import type { Group, HealthState, Source, UaSession } from '../api/types';
import { EmptyState, ErrorState, LoadingState } from '../components/PageState';
import { PageHeader } from '../components/PageHeader';
import { Modal } from '../components/Modal';
import { InlineNotice } from '../components/InlineNotice';
import { StatusBadge } from '../components/StatusBadge';
import { DeleteConfirmModal } from '../features/config/DeleteConfirmModal';
import { GroupFormModal } from '../features/config/GroupFormModal';
import { SourceDiagnosticsModal } from '../features/config/SourceDiagnosticsModal';
import { SourceFormModal } from '../features/config/SourceFormModal';
import { SourceSwitchDialog, type SwitchScope } from '../features/selection/SourceSwitchDialog';
import { useEventStreamInfo } from '../hooks/useEventStream';
import { useServerOffsetMs } from '../hooks/useServerClock';
import {
  elapsedSecondsSince,
  formatDateTime,
  formatDuration,
  formatDurationCompact,
  formatNumber,
  formatRelativeTime,
  shortSessionId,
} from '../lib/format';
import { catalogStateLabel, healthCheckLabel, securityLabel, stateLabel, statusCodeTitle } from '../lib/labels';
import {
  catalogBadgeState,
  connectionBadgeState,
  isActiveState,
  isConnectedState,
  sourceHealth,
  sourceSelectable,
} from '../lib/status';

interface AttentionItem {
  key: string;
  tone: 'bad' | 'warning';
  icon: 'health' | 'cert' | 'source' | 'conflict' | 'command' | 'alarm' | 'deviation';
  title: string;
  detail: string;
  meta?: string;
  to?: string;
  onClick?: () => void;
}

type DeleteTarget = { kind: 'group'; item: Group } | { kind: 'source'; item: Source };

export default function GatewayWorkbenchPage() {
  const queryClient = useQueryClient();
  const overview = useOverview();
  const health = useHealth();
  const groupsQuery = useGroups();
  const sourcesQuery = useSources();
  const sessionsQuery = useSessions();
  const alarmsQuery = useAlarms({ page: 1, pageSize: 50, status: 'Open' });
  const systemQuery = useSystemInfo();
  const stream = useEventStreamInfo();
  const serverOffsetMs = useServerOffsetMs();
  const nowMs = Date.now() + serverOffsetMs;

  const [notice, setNotice] = useState('');
  const [actionError, setActionError] = useState('');
  const [expandAttention, setExpandAttention] = useState(false);

  // Modal states store IDs so modals always see live objects across background refetches
  const [groupFormState, setGroupFormState] = useState<{ open: boolean; groupId?: string }>({ open: false });
  const [sourceFormState, setSourceFormState] = useState<{ open: boolean; sourceId?: string; defaultGroupId?: string }>({ open: false });
  const [switchState, setSwitchState] = useState<{ open: boolean; groupId?: string; scope: SwitchScope; sessionId?: string }>({ open: false, scope: 'all_and_default' });
  const [diagnostics, setDiagnostics] = useState<{ sourceId: string; mode: 'probe' | 'conflicts' }>();
  const [deleteTarget, setDeleteTarget] = useState<DeleteTarget>();
  const [restartConfirmSourceId, setRestartConfirmSourceId] = useState<string>();
  const [restartingIds, setRestartingIds] = useState<Set<string>>(() => new Set());

  const groups = groupsQuery.data ?? [];
  const sources = sourcesQuery.data ?? [];
  const sessions = sessionsQuery.data ?? [];
  const openAlarms = alarmsQuery.data?.items ?? [];
  const data = overview.data;

  const sourceById = useMemo(() => new Map(sources.map((source) => [source.id, source])), [sources]);
  const sourcesByGroup = useMemo(() => {
    const map = new Map<string, Source[]>();
    for (const source of sources) {
      const list = map.get(source.groupId) ?? [];
      list.push(source);
      map.set(source.groupId, list);
    }
    return map;
  }, [sources]);

  const sourceCounts = useMemo(() => {
    let onlineGood = 0;
    let degraded = 0;
    let bad = 0;
    let disabled = 0;
    for (const source of sources) {
      const h = sourceHealth(source);
      if (h === 'disabled') disabled += 1;
      else if (h === 'good') onlineGood += 1;
      else if (h === 'warning') degraded += 1;
      else bad += 1;
    }
    return { onlineGood, degraded, bad, disabled, enabledTotal: sources.length - disabled };
  }, [sources]);

  const deviatingSessionCount = useMemo(() => {
    if (data?.deviatingSessions !== undefined) return data.deviatingSessions;
    return sessions.filter((session) =>
      groups.some((group) => {
        const selected = session.selectedSources[group.id] ?? group.defaultSourceId;
        return Boolean(group.defaultSourceId && selected !== group.defaultSourceId);
      }),
    ).length;
  }, [data?.deviatingSessions, groups, sessions]);

  const effectiveLastDataAt = useMemo(() => {
    const candidates = [stream.lastLowerDataAt, data?.lastLowerDataAt].filter(Boolean) as string[];
    if (candidates.length === 0) return undefined;
    candidates.sort((a, b) => new Date(b).getTime() - new Date(a).getTime());
    return candidates[0];
  }, [data?.lastLowerDataAt, stream.lastLowerDataAt]);

  const unacknowledgedOpenAlarms = useMemo(
    () => openAlarms.filter((alarm) => !alarm.acknowledgedAt),
    [openAlarms],
  );

  // Build deduplicated attention items (strictly at most 1 health item per source, skipping disabled sources)
  const attentionItems = useMemo<AttentionItem[]>(() => {
    const items: AttentionItem[] = [];

    if (health.data && !health.data.ok) {
      const failed = Object.entries(health.data.checks)
        .filter(([, status]) => status.trim().toLowerCase() !== 'ok')
        .map(([key, reason]) => `${healthCheckLabel(key)}：${reason}`);
      items.push({
        key: 'healthz',
        tone: 'bad',
        icon: 'health',
        title: '管理服务子系统检查异常',
        detail: failed.join('；') || '部分子系统不可用',
        to: '/settings',
      });
    }

    const cert = systemQuery.data?.certificate;
    if (cert?.error) {
      items.push({
        key: 'cert-error',
        tone: 'bad',
        icon: 'cert',
        title: 'OPC UA 服务证书读取失败',
        detail: cert.error,
        to: '/settings',
      });
    } else if (cert && (!cert.validNow || cert.daysRemaining <= 0)) {
      items.push({
        key: 'cert-expired',
        tone: 'bad',
        icon: 'cert',
        title: 'OPC UA 服务证书已过期或尚未生效',
        detail: `剩余 ${cert.daysRemaining} 天，请尽快更换证书`,
        to: '/settings',
      });
    } else if (cert?.expiryWarning) {
      items.push({
        key: 'cert-expiry',
        tone: 'warning',
        icon: 'cert',
        title: 'OPC UA 服务证书即将到期',
        detail: `剩余 ${cert.daysRemaining} 天（到期 ${formatDateTime(cert.notAfter)}）`,
        to: '/settings',
      });
    }

    // Deduplicated per source: conflict > bad/disconnected > degraded bad points
    for (const source of sources) {
      if (!source.enabled) continue;
      const healthState = sourceHealth(source);
      const hasConflict = source.catalogState.toLowerCase().includes('conflict') || source.catalogConflicts.length > 0;
      if (hasConflict) {
        items.push({
          key: `source:${source.id}`,
          tone: 'bad',
          icon: 'conflict',
          title: `点表冲突 · ${source.name || source.id}`,
          detail: source.catalogConflicts[0]?.message || source.lastError || '点表定义与同组其他采集源存在冲突',
          meta: '查看冲突',
          onClick: () => setDiagnostics({ sourceId: source.id, mode: 'conflicts' }),
        });
      } else if (healthState === 'bad') {
        items.push({
          key: `source:${source.id}`,
          tone: 'bad',
          icon: 'source',
          title: `采集源异常 · ${source.name || source.id}`,
          detail: source.lastError || `链路状态：${stateLabel(source.connectionState)} / 认证${stateLabel(source.sessionState)} / 订阅${stateLabel(source.subscriptionState)}`,
          meta: formatRelativeTime(source.lastDataAt, nowMs),
          onClick: () => setDiagnostics({ sourceId: source.id, mode: 'probe' }),
        });
      } else if (healthState === 'warning' && source.badPoints > 0) {
        items.push({
          key: `source:${source.id}`,
          tone: 'warning',
          icon: 'source',
          title: `点位质量降级 · ${source.name || source.id}`,
          detail: `${formatNumber(source.badPoints)} / ${formatNumber(source.totalPoints)} 个点位异常（可能下级串口或仪表断线）`,
          meta: '查看异常点',
          to: `/points?group=${encodeURIComponent(source.groupId)}&route_source=${encodeURIComponent(source.id)}&quality=bad`,
        });
      }
    }

    for (const group of groups) {
      if (group.pendingCommandCount > 0) {
        items.push({
          key: `cmd:${group.id}`,
          tone: 'warning',
          icon: 'command',
          title: `分组存在等待回执命令 · ${group.name || group.id}`,
          detail: `${group.pendingCommandCount} 条命令正在等待下级回执，期间切源已临时锁定`,
          meta: '查看命令',
          to: `/operations?tab=commands&group=${encodeURIComponent(group.id)}&status=Waiting`,
        });
      }
    }

    for (const alarm of unacknowledgedOpenAlarms) {
      const sourceName = alarm.sourceId ? (sourceById.get(alarm.sourceId)?.name || alarm.sourceId) : '管理服务';
      items.push({
        key: `alarm:${alarm.id}`,
        tone: alarm.severity.toLowerCase() === 'critical' ? 'bad' : 'warning',
        icon: 'alarm',
        title: `未确认告警 · ${sourceName}`,
        detail: alarm.message,
        meta: formatRelativeTime(alarm.updatedAt, nowMs),
        to: '/operations?tab=alarms&state=Open',
      });
    }

    if (deviatingSessionCount > 0) {
      items.push({
        key: 'session-deviations',
        tone: 'warning',
        icon: 'deviation',
        title: `${deviatingSessionCount} 台在线上位机选源偏离分组默认源`,
        detail: '可在下方“在线上位机连接”或分组“一键切源”中统一同步选源',
        meta: '见下方',
        onClick: () => document.getElementById('upstream-sessions')?.scrollIntoView?.({ behavior: 'smooth', block: 'start' }),
      });
    }

    return items;
  }, [deviatingSessionCount, groups, health.data, nowMs, sourceById, sources, systemQuery.data?.certificate, unacknowledgedOpenAlarms]);

  const deleteMutation = useMutation({
    mutationFn: async (target: DeleteTarget) => {
      if (target.kind === 'group') {
        await api.deleteGroup(target.item.id, target.item.selectionRevision);
      } else {
        await api.deleteSource(target.item.id, target.item.revision);
      }
    },
    onSuccess: async (_, target) => {
      setDeleteTarget((prev) => (prev && prev.kind === target.kind && prev.item.id === target.item.id ? undefined : prev));
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: queryKeys.groups }),
        queryClient.invalidateQueries({ queryKey: queryKeys.allSources }),
        queryClient.invalidateQueries({ queryKey: queryKeys.overview }),
        queryClient.invalidateQueries({ queryKey: queryKeys.sessions }),
      ]);
      setNotice(`${target.kind === 'group' ? '分组' : '采集源'}“${target.item.name || target.item.id}”已删除`);
    },
  });

  const restartMutation = useMutation({
    mutationFn: async (source: Source) => {
      setRestartingIds((prev) => {
        const next = new Set(prev);
        next.add(source.id);
        return next;
      });
      return api.restartSource(source.id, source.revision, true);
    },
    onSuccess: async (updated, source) => {
      setActionError('');
      setRestartConfirmSourceId((prev) => (prev === source.id ? undefined : prev));
      setNotice(`已触发采集源“${updated.name || updated.id}”重连并重新扫描点表`);
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: queryKeys.allSources }),
        queryClient.invalidateQueries({ queryKey: queryKeys.groups }),
        queryClient.invalidateQueries({ queryKey: queryKeys.overview }),
      ]);
    },
    onError: (err, source) => {
      setActionError(apiErrorMessage(err));
      setRestartConfirmSourceId((prev) => (prev === source.id ? undefined : prev));
    },
    onSettled: (_, __, source) => {
      setRestartingIds((prev) => {
        if (!prev.has(source.id)) return prev;
        const next = new Set(prev);
        next.delete(source.id);
        return next;
      });
    },
  });

  const handleRestartClick = (source: Source) => {
    setActionError('');
    if (isConnectedState(source.connectionState) && sourceHealth(source) === 'good') {
      setRestartConfirmSourceId(source.id);
    } else {
      restartMutation.mutate(source);
    }
  };

  const loading = groupsQuery.isLoading || sourcesQuery.isLoading;
  const firstError = groupsQuery.error ?? sourcesQuery.error;
  const unacknowledgedCount = data?.unacknowledgedAlarms ?? unacknowledgedOpenAlarms.length;
  const openAlarmCount = data?.openAlarms ?? openAlarms.length;
  const pendingCommandCount = data?.pendingCommands ?? groups.reduce((sum, g) => sum + g.pendingCommandCount, 0);

  const visibleAttention = expandAttention ? attentionItems : attentionItems.slice(0, 5);
  const coreHealthyLoaded = overview.isSuccess
    && groupsQuery.isSuccess
    && sourcesQuery.isSuccess
    && alarmsQuery.isSuccess
    && health.isSuccess
    && groups.length > 0;
  const serviceStatusDisplay = useMemo(() => {
    if (overview.isLoading && !data) return { cls: 'text-muted', label: '检查中' };
    if (overview.isError) return { cls: 'text-bad', label: '失联' };
    if (data?.managerState === 'stopped') return { cls: 'text-bad', label: '已停止' };
    if (data?.managerState === 'starting') return { cls: 'text-muted', label: '启动中' };
    if (data?.managerState === 'running' && (health.data?.ok ?? true)) return { cls: 'text-good', label: '运行中' };
    return { cls: 'text-warning', label: '降级' };
  }, [data, health.data?.ok, overview.isError, overview.isLoading]);

  const activeEditGroup = groupFormState.groupId ? groups.find((item) => item.id === groupFormState.groupId) : undefined;
  const activeEditSource = sourceFormState.sourceId ? sourceById.get(sourceFormState.sourceId) : undefined;
  const activeSwitchGroup = switchState.groupId ? groups.find((item) => item.id === switchState.groupId) : undefined;
  const activeDiagnosticSource = diagnostics ? sourceById.get(diagnostics.sourceId) : undefined;
  const restartConfirmSource = restartConfirmSourceId ? sourceById.get(restartConfirmSourceId) : undefined;

  return (
    <div className="page workbench-page">
      <PageHeader
        title="网关与选源"
        description="集中监控分组与采集源健康、点位质量及在线上位机连接，一键完成主备切换。"
        actions={
          <>
            <button
              type="button"
              className="button button-secondary"
              onClick={() => void Promise.all([overview.refetch(), health.refetch(), groupsQuery.refetch(), sourcesQuery.refetch(), sessionsQuery.refetch(), alarmsQuery.refetch()])}
            >
              <RefreshCw size={15} aria-hidden="true" />
              刷新
            </button>
            <button
              type="button"
              className="button button-outline"
              onClick={() => setGroupFormState({ open: true })}
            >
              <Plus size={15} aria-hidden="true" />
              新建分组
            </button>
            <button
              type="button"
              className="button button-primary"
              disabled={groups.length === 0}
              title={groups.length === 0 ? '请先创建一个分组' : undefined}
              onClick={() => setSourceFormState({ open: true, defaultGroupId: groups[0]?.id })}
            >
              <Plus size={15} aria-hidden="true" />
              添加采集源
            </button>
          </>
        }
      />

      {notice ? (
        <div className="success-banner" role="status">
          <span>{notice}</span>
          <button type="button" onClick={() => setNotice('')}>关闭</button>
        </div>
      ) : null}

      {actionError ? (
        <div className="top-error" role="alert">
          <span>{actionError}</span>
          <button type="button" onClick={() => setActionError('')}>关闭</button>
        </div>
      ) : null}

      {overview.isError ? (
        <div className="top-error" role="alert">
          <span>无法获取管理服务运行概览，请检查网络连接或服务状态。</span>
        </div>
      ) : null}

      {/* Compact Health Strip */}
      <section className="health-strip" aria-label="运行态势">
        <div className="health-metric">
          <span>服务健康</span>
          <strong className={serviceStatusDisplay.cls}>
            {serviceStatusDisplay.label}
          </strong>
          <small>已运行 {data ? formatDuration(data.uptimeSeconds) : '—'}</small>
        </div>

        <div className="health-metric">
          <span>采集源状态</span>
          <strong>
            <i className={sourceCounts.bad > 0 ? 'text-bad' : sourceCounts.degraded > 0 ? 'text-warning' : 'text-good'}>
              {sourceCounts.onlineGood}
            </i>
            <em>/</em>
            <span>{sourceCounts.enabledTotal}</span>
          </strong>
          <small>
            {sourceCounts.degraded > 0 ? `降级 ${sourceCounts.degraded}` : '无降级'}
            {sourceCounts.bad > 0 ? ` · 异常 ${sourceCounts.bad}` : ''}
            {sourceCounts.disabled > 0 ? ` · 停用 ${sourceCounts.disabled}` : ''}
          </small>
        </div>

        <div className="health-metric health-metric-wide">
          <span>点位质量</span>
          <strong>
            {data?.qualityKnown ? (
              <>
                <i className="text-good">正常 {formatNumber(data.goodPoints)}</i>
                <em>/</em>
                <i className={data.badPoints > 0 ? 'text-bad' : 'text-muted'}>异常 {formatNumber(data.badPoints)}</i>
              </>
            ) : (
              <span>共 {formatNumber(data?.totalPoints ?? 0)} 点</span>
            )}
          </strong>
          <small>总点位 {formatNumber(data?.totalPoints ?? 0)} 个</small>
        </div>

        <div className="health-metric">
          <span>在线上位机</span>
          <strong>{formatNumber(sessions.length)}</strong>
          <small className={deviatingSessionCount > 0 ? 'text-warning' : ''}>
            {deviatingSessionCount > 0 ? `${deviatingSessionCount} 台偏离默认源` : `${formatNumber(data?.subscriptionCount ?? 0)} 个订阅`}
          </small>
        </div>

        <NavLink className="health-metric health-metric-link" to="/operations?tab=commands&status=Waiting">
          <span>执行中命令</span>
          <strong className={pendingCommandCount > 0 ? 'text-warning' : 'text-good'}>{formatNumber(pendingCommandCount)}</strong>
          <small>{pendingCommandCount > 0 ? '等待下级回执' : '当前无阻塞'}</small>
        </NavLink>

        <NavLink className="health-metric health-metric-link" to="/operations?tab=alarms&state=Open">
          <span>未恢复告警</span>
          <strong className={unacknowledgedCount > 0 ? 'text-bad' : openAlarmCount > 0 ? 'text-warning' : 'text-good'}>
            {formatNumber(openAlarmCount)}
          </strong>
          <small>{unacknowledgedCount > 0 ? `${unacknowledgedCount} 条待确认` : '无待确认告警'}</small>
        </NavLink>

        <div className="health-metric" title={effectiveLastDataAt ? `最近采数时间：${formatDateTime(effectiveLastDataAt)}` : undefined}>
          <span>最近采数</span>
          <strong className="metric-time-value">{formatRelativeTime(effectiveLastDataAt, nowMs)}</strong>
          <small>{effectiveLastDataAt ? formatDateTime(effectiveLastDataAt) : '暂无采数记录'}</small>
        </div>
      </section>

      {/* Deduplicated Attention Panel */}
      {attentionItems.length > 0 ? (
        <section className="work-panel attention-box" aria-label="需要关注">
          <div className="panel-heading">
            <div className="panel-heading-inline">
              <h2>需要关注</h2>
              <span className="count-badge count-badge-bad">{attentionItems.length} 项</span>
            </div>
            {attentionItems.length > 5 ? (
              <button
                type="button"
                className="table-action-link"
                onClick={() => setExpandAttention((value) => !value)}
              >
                {expandAttention ? (
                  <>收起 <ChevronUp size={14} /></>
                ) : (
                  <>展开全部（共 {attentionItems.length} 项） <ChevronDown size={14} /></>
                )}
              </button>
            ) : null}
          </div>
          <div className="attention-list">
            {visibleAttention.map((item) => {
              const Icon = item.icon === 'health' || item.icon === 'cert'
                ? ShieldAlert
                : item.icon === 'conflict'
                  ? AlertTriangle
                  : item.icon === 'alarm'
                    ? BellRing
                    : item.icon === 'command'
                      ? Clock
                      : item.icon === 'deviation'
                        ? Split
                        : ServerOff;
              const content = (
                <>
                  <Icon size={16} aria-hidden="true" />
                  <div>
                    <strong>{item.title}</strong>
                    <span>{item.detail}</span>
                  </div>
                  {item.meta ? <span className="attention-meta">{item.meta}</span> : null}
                </>
              );
              const className = `attention-item${item.tone === 'warning' ? ' attention-warning' : ''}`;
              if (item.onClick) {
                return (
                  <button key={item.key} type="button" className={`${className} attention-button`} onClick={item.onClick}>
                    {content}
                  </button>
                );
              }
              if (item.to) {
                return (
                  <NavLink key={item.key} to={item.to} className={className}>
                    {content}
                  </NavLink>
                );
              }
              return <div key={item.key} className={className}>{content}</div>;
            })}
          </div>
        </section>
      ) : coreHealthyLoaded ? (
        <section className="attention-healthy-bar" aria-label="巡检结论">
          <CheckCircle2 size={17} aria-hidden="true" />
          <strong>运行正常</strong>
          <span>所有已启用采集源链路、点位质量、服务证书及子系统检查均无待处理事项。</span>
        </section>
      ) : null}

      {/* Online Upstream Clients Strip */}
      <section id="upstream-sessions" className="work-panel sessions-strip-panel" aria-label="在线上位机连接">
        <div className="panel-heading">
          <div className="panel-heading-inline">
            <h2>在线上位机连接</h2>
            <span className="count-badge">{sessions.length} 台</span>
            <span className="panel-subtitle">展示当前接入聚合管理台的 SCADA / OPC UA 客户端与各分组选源</span>
          </div>
        </div>
        {sessionsQuery.isLoading ? (
          <LoadingState label="正在加载上位机连接…" />
        ) : sessionsQuery.isError ? (
          <ErrorState error={sessionsQuery.error} onRetry={() => void sessionsQuery.refetch()} />
        ) : sessions.length === 0 ? (
          <div className="sessions-empty-bar">
            当前暂无在线上位机连接。您仍可随时预设或调整下方各分组的默认采集源。
          </div>
        ) : (
          <div className="table-scroll">
            <table className="data-table compact-table sessions-table">
              <thead>
                <tr>
                  <th>上位机客户端</th>
                  <th>连接状态</th>
                  <th>订阅 / 监控项</th>
                  <th>在线时长 / 最近活动</th>
                  <th>各分组当前选源</th>
                </tr>
              </thead>
              <tbody>
                {sessions.map((session) => (
                  <SessionRow
                    key={session.id}
                    session={session}
                    groups={groups}
                    sourceById={sourceById}
                    nowMs={nowMs}
                    onSwitchSession={(group) => setSwitchState({ open: true, groupId: group.id, scope: 'single_session', sessionId: session.id })}
                  />
                ))}
              </tbody>
            </table>
          </div>
        )}
      </section>

      {/* Primary Groups & Sources Workbench */}
      <section className="groups-workbench" aria-label="分组与采集源">
        {loading ? (
          <LoadingState label="正在加载分组与采集源…" />
        ) : firstError ? (
          <ErrorState
            error={firstError}
            onRetry={() => void Promise.all([groupsQuery.refetch(), sourcesQuery.refetch()])}
          />
        ) : groups.length === 0 ? (
          <section className="work-panel">
            <EmptyState
              title="尚未配置采集分组"
              description="先创建一个分组（例如“一号机消防系统”），再向组内添加主备下级采集源。"
              action={
                <button type="button" className="button button-primary" onClick={() => setGroupFormState({ open: true })}>
                  <Plus size={15} aria-hidden="true" />
                  新建分组
                </button>
              }
            />
          </section>
        ) : (
          groups.map((group) => {
            const members = sourcesByGroup.get(group.id) ?? [];
            const enabledMembers = members.filter((source) => source.enabled);
            const hasSelectable = members.some((source) => sourceSelectable(source));
            const defaultSource = group.defaultSourceId ? sourceById.get(group.defaultSourceId) : undefined;
            const defaultSourceBad = Boolean(defaultSource && sourceHealth(defaultSource) === 'bad');
            const allEnabledBad = enabledMembers.length > 0 && enabledMembers.every((source) => sourceHealth(source) === 'bad');
            let groupBadgeState: HealthState;
            let groupBadgeLabel: string;
            if (members.length === 0) {
              groupBadgeState = 'unknown';
              groupBadgeLabel = '未配置';
            } else if (enabledMembers.length === 0) {
              groupBadgeState = 'disabled';
              groupBadgeLabel = '已停用';
            } else if (defaultSourceBad || allEnabledBad) {
              groupBadgeState = 'bad';
              groupBadgeLabel = '异常';
            } else if (group.rawStatus === 'CommandPending' || group.pendingCommandCount > 0) {
              groupBadgeState = 'warning';
              groupBadgeLabel = stateLabel('CommandPending');
            } else if (
              group.rawStatus === 'Degraded'
              || enabledMembers.some((source) => {
                const h = sourceHealth(source);
                return h === 'warning' || h === 'bad';
              })
            ) {
              groupBadgeState = 'warning';
              groupBadgeLabel = stateLabel('Degraded');
            } else {
              groupBadgeState = 'good';
              groupBadgeLabel = stateLabel(group.rawStatus || 'Healthy');
            }
            const canSwitch = (hasSelectable || Boolean(group.defaultSourceId)) && group.pendingCommandCount === 0;

            return (
              <article key={group.id} className={`work-panel group-workbench-card group-card-${groupBadgeState}`}>
                <header className="group-card-header">
                  <div className="group-card-title">
                    <div className="group-card-title-row">
                      <h3>{group.name || group.id}</h3>
                      <code className="group-id-chip">{group.id}</code>
                      <StatusBadge state={groupBadgeState} label={groupBadgeLabel} compact />
                      {group.pendingCommandCount > 0 ? (
                        <NavLink
                          className="pill-badge pill-warning"
                          to={`/operations?tab=commands&group=${encodeURIComponent(group.id)}&status=Waiting`}
                        >
                          执行中命令 {group.pendingCommandCount}
                        </NavLink>
                      ) : null}
                    </div>
                    <div className="group-card-meta">
                      <span>
                        分组默认源：
                        {group.defaultSourceId ? (
                          <strong>{defaultSource?.name || group.defaultSourceId}</strong>
                        ) : (
                          <span className="text-warning">未设置</span>
                        )}
                      </span>
                      <span className="meta-sep">·</span>
                      <span>
                        点位质量：
                        <span className="text-good">正常 {formatNumber(group.goodPoints)}</span>
                        {' / '}
                        {group.badPoints > 0 ? (
                          <NavLink
                            className="inline-bad-link"
                            to={`/points?group=${encodeURIComponent(group.id)}&quality=bad`}
                          >
                            异常 {formatNumber(group.badPoints)}
                          </NavLink>
                        ) : (
                          <span className="text-muted">异常 0</span>
                        )}
                      </span>
                      <span className="meta-sep">·</span>
                      <span>采集源 {members.length} 台</span>
                    </div>
                  </div>

                  <div className="group-card-actions">
                    <button
                      type="button"
                      className="button button-primary button-small"
                      disabled={!canSwitch}
                      title={
                        group.pendingCommandCount > 0
                          ? '该分组有命令正在等待回执，暂不可切源'
                          : !hasSelectable && group.defaultSourceId
                            ? '组内暂无可选采集源，点击可打开弹窗清除分组默认源'
                            : !hasSelectable
                              ? '组内暂无点表就绪且已启用的可选采集源'
                              : undefined
                      }
                      onClick={() => setSwitchState({ open: true, groupId: group.id, scope: 'all_and_default' })}
                    >
                      <ArrowLeftRight size={14} aria-hidden="true" />
                      一键切源
                    </button>
                    <button
                      type="button"
                      className="button button-outline button-small"
                      onClick={() => setSourceFormState({ open: true, defaultGroupId: group.id })}
                    >
                      <Plus size={14} aria-hidden="true" />
                      添加采集源
                    </button>
                    <button
                      type="button"
                      className="icon-button"
                      aria-label={`编辑分组 ${group.name || group.id}`}
                      title="编辑分组"
                      onClick={() => setGroupFormState({ open: true, groupId: group.id })}
                    >
                      <Pencil size={15} />
                    </button>
                    <button
                      type="button"
                      className="icon-button danger-icon"
                      aria-label={`删除分组 ${group.name || group.id}`}
                      title="删除分组"
                      onClick={() => {
                        deleteMutation.reset();
                        setDeleteTarget({ kind: 'group', item: group });
                      }}
                    >
                      <Trash2 size={15} />
                    </button>
                  </div>
                </header>

                {members.length === 0 ? (
                  <div className="group-sources-empty">
                    <span>该分组尚未添加采集源。</span>
                    <button
                      type="button"
                      className="table-action-link"
                      onClick={() => setSourceFormState({ open: true, defaultGroupId: group.id })}
                    >
                      立即添加采集源
                    </button>
                  </div>
                ) : (
                  <div className="table-scroll">
                    <table className="data-table compact-table workbench-sources-table">
                      <thead>
                        <tr>
                          <th>采集源</th>
                          <th>服务地址与安全</th>
                          <th>链路与点表状态</th>
                          <th>点位质量</th>
                          <th>心跳与重连</th>
                          <th className="align-right">操作</th>
                        </tr>
                      </thead>
                      <tbody>
                        {members.map((source) => {
                          const health = sourceHealth(source);
                          const isDefault = group.defaultSourceId === source.id;
                          const boundSessionCount = sessions.filter(
                            (session) => (session.selectedSources[group.id] ?? group.defaultSourceId) === source.id,
                          ).length;
                          const hasConflict = source.catalogState.toLowerCase().includes('conflict') || source.catalogConflicts.length > 0;
                          const connState = connectionBadgeState(source.connectionState, source.enabled);
                          const catState = catalogBadgeState(source.catalogState, source.enabled);
                          const statusCodesTooltip = Object.entries(source.statusCodeCounts)
                            .map(([code, count]) => {
                              const parsed = parseStatusCode(code);
                              return `${statusCodeTitle(parsed.name, parsed.hex ?? code)}：${count} 点`;
                            })
                            .join('\n');
                          const connDuration = isConnectedState(source.connectionState)
                            ? elapsedSecondsSince(source.connectedAt, undefined, nowMs)
                            : elapsedSecondsSince(source.disconnectedAt, undefined, nowMs);

                          return (
                            <tr key={source.id} className={`health-row health-row-${health}`}>
                              <td>
                                <div className="source-name-cell">
                                  <strong>{source.name || source.id}</strong>
                                  {isDefault ? <span className="pill-badge pill-blue">默认源</span> : null}
                                  {boundSessionCount > 0 ? (
                                    <span className="pill-badge pill-neutral">{boundSessionCount} 台上位机</span>
                                  ) : null}
                                </div>
                                <span className="sub-cell mono-text">{source.id}</span>
                              </td>

                              <td>
                                <div className="endpoint-cell" title={source.endpoint}>{source.endpoint}</div>
                                <span className="sub-cell">
                                  {securityLabel(source.securityPolicy, source.securityMode)}
                                  {source.username ? ` · 用户 ${source.username}` : ' · 匿名'}
                                </span>
                              </td>

                              <td>
                                {!source.enabled ? (
                                  <StatusBadge state="disabled" label="已停用" compact />
                                ) : (
                                  <>
                                    <div className="status-sequence">
                                      <StatusBadge state={connState} label={stateLabel(source.connectionState)} compact />
                                      <StatusBadge
                                        state={isActiveState(source.sessionState) ? 'good' : (source.sessionState.toLowerCase() === 'creating' ? 'warning' : 'bad')}
                                        label={`认证${stateLabel(source.sessionState)}`}
                                        compact
                                      />
                                      <StatusBadge
                                        state={isActiveState(source.subscriptionState) ? 'good' : (source.subscriptionState.toLowerCase() === 'creating' ? 'warning' : 'bad')}
                                        label={`订阅${stateLabel(source.subscriptionState)}`}
                                        compact
                                      />
                                      <StatusBadge state={catState} label={catalogStateLabel(source.catalogState)} compact />
                                    </div>
                                    {source.lastError ? (
                                      <span className="sub-cell text-bad source-error-line" title={source.lastError}>
                                        {source.lastError}
                                      </span>
                                    ) : null}
                                  </>
                                )}
                              </td>

                              <td title={statusCodesTooltip || undefined}>
                                {!source.enabled ? (
                                  <span className="text-muted">—</span>
                                ) : (
                                  <>
                                    <span className="quality-pair">
                                      <span className="text-good">正常 {formatNumber(source.goodPoints)}</span>
                                      {source.badPoints > 0 ? (
                                        <NavLink
                                          className="inline-bad-link"
                                          to={`/points?group=${encodeURIComponent(group.id)}&route_source=${encodeURIComponent(source.id)}&quality=bad`}
                                        >
                                          异常 {formatNumber(source.badPoints)}
                                        </NavLink>
                                      ) : (
                                        <span className="text-muted">异常 0</span>
                                      )}
                                    </span>
                                    <span className="sub-cell">
                                      {source.variableCount > 0 || source.methodCount > 0
                                        ? `${formatNumber(source.variableCount)} 点位 · ${formatNumber(source.methodCount)} 方法`
                                        : `共 ${formatNumber(source.totalPoints)} 点`}
                                    </span>
                                  </>
                                )}
                              </td>

                              <td>
                                <div>{source.lastDataAt ? `采数 ${formatRelativeTime(source.lastDataAt, nowMs)}` : '暂无采数'}</div>
                                <span className="sub-cell">
                                  {source.lastProbeLatencyMs !== undefined && source.lastProbeLatencyMs > 0
                                    ? `探活 ${source.lastProbeLatencyMs} ms · `
                                    : ''}
                                  重连 {formatNumber(source.reconnectCount)} 次
                                  {connDuration !== undefined
                                    ? ` · ${isConnectedState(source.connectionState) ? '在线' : '已断开'} ${formatDurationCompact(connDuration)}`
                                    : ''}
                                </span>
                              </td>

                              <td className="align-right">
                                <div className="table-actions">
                                  {hasConflict ? (
                                    <button
                                      type="button"
                                      className="button button-small button-warning-outline"
                                      onClick={() => setDiagnostics({ sourceId: source.id, mode: 'conflicts' })}
                                    >
                                      查看冲突原因
                                    </button>
                                  ) : null}
                                  <button
                                    type="button"
                                    className="button button-small button-secondary"
                                    onClick={() => setDiagnostics({ sourceId: source.id, mode: 'probe' })}
                                  >
                                    <PlugZap size={13} aria-hidden="true" />
                                    测试连接
                                  </button>
                                  <button
                                    type="button"
                                    className="button button-small button-secondary"
                                    disabled={!source.enabled || restartingIds.has(source.id)}
                                    title={!source.enabled ? '已停用的采集源无法重连' : '断开重连并重新扫描点表'}
                                    onClick={() => handleRestartClick(source)}
                                  >
                                    <RefreshCw size={13} aria-hidden="true" />
                                    {restartingIds.has(source.id) ? '执行中…' : '重连扫描'}
                                  </button>
                                  <NavLink
                                    className="button button-small button-secondary"
                                    to={`/points?group=${encodeURIComponent(group.id)}&route_source=${encodeURIComponent(source.id)}`}
                                  >
                                    <Tags size={13} aria-hidden="true" />
                                    点位
                                  </NavLink>
                                  <button
                                    type="button"
                                    className="icon-button"
                                    aria-label={`编辑采集源 ${source.name || source.id}`}
                                    title="编辑采集源"
                                    onClick={() => setSourceFormState({ open: true, sourceId: source.id })}
                                  >
                                    <Pencil size={15} />
                                  </button>
                                  <button
                                    type="button"
                                    className="icon-button danger-icon"
                                    aria-label={`删除采集源 ${source.name || source.id}`}
                                    title="删除采集源"
                                    onClick={() => {
                                      deleteMutation.reset();
                                      setDeleteTarget({ kind: 'source', item: source });
                                    }}
                                  >
                                    <Trash2 size={15} />
                                  </button>
                                </div>
                              </td>
                            </tr>
                          );
                        })}
                      </tbody>
                    </table>
                  </div>
                )}
              </article>
            );
          })
        )}
      </section>

      {/* Modals */}
      <GroupFormModal
        open={groupFormState.open && (!groupFormState.groupId || Boolean(activeEditGroup))}
        group={activeEditGroup}
        existingGroupIds={groups.map((item) => item.id)}
        onClose={() => setGroupFormState({ open: false })}
        onSaved={setNotice}
      />

      <SourceFormModal
        open={sourceFormState.open && (!sourceFormState.sourceId || Boolean(activeEditSource))}
        source={activeEditSource}
        groups={groups}
        existingSourceIds={sources.map((item) => item.id)}
        defaultGroupId={sourceFormState.defaultGroupId}
        onClose={() => setSourceFormState({ open: false })}
        onSaved={setNotice}
      />

      {activeSwitchGroup ? (
        <SourceSwitchDialog
          open={switchState.open}
          group={activeSwitchGroup}
          sources={sourcesByGroup.get(activeSwitchGroup.id) ?? []}
          sessions={sessions}
          initialScope={switchState.scope}
          initialSessionId={switchState.sessionId}
          onClose={() => setSwitchState((prev) => ({ ...prev, open: false }))}
          onSuccess={setNotice}
        />
      ) : null}

      <SourceDiagnosticsModal
        source={activeDiagnosticSource}
        mode={activeDiagnosticSource ? diagnostics?.mode : undefined}
        onClose={() => setDiagnostics(undefined)}
      />

      <DeleteConfirmModal
        open={Boolean(deleteTarget)}
        title={deleteTarget?.kind === 'group' ? '删除分组' : '删除采集源'}
        subject={deleteTarget ? `${deleteTarget.item.name || deleteTarget.item.id} (${deleteTarget.item.id})` : ''}
        notice={
          deleteTarget?.kind === 'group'
            ? '删除分组将同时删除其下所有采集源配置。若分组正在被在线上位机使用或存在等待回执的命令，服务会拒绝删除。'
            : undefined
        }
        pending={deleteMutation.isPending}
        error={deleteMutation.error ? apiErrorMessage(deleteMutation.error) : undefined}
        onClose={() => {
          if (!deleteMutation.isPending) setDeleteTarget(undefined);
        }}
        onConfirm={() => {
          if (deleteTarget && !deleteMutation.isPending) deleteMutation.mutate(deleteTarget);
        }}
      />

      <Modal
        open={Boolean(restartConfirmSource)}
        title="确认重连并扫描点表"
        description={restartConfirmSource ? `${restartConfirmSource.name || restartConfirmSource.id}（${restartConfirmSource.endpoint}）` : undefined}
        width="small"
        onClose={() => {
          if (!restartConfirmSource || !restartingIds.has(restartConfirmSource.id)) {
            setRestartConfirmSourceId(undefined);
          }
        }}
        footer={
          <>
            <button
              type="button"
              className="button button-secondary"
              disabled={Boolean(restartConfirmSource && restartingIds.has(restartConfirmSource.id))}
              onClick={() => setRestartConfirmSourceId(undefined)}
            >
              取消
            </button>
            <button
              type="button"
              className="button button-primary"
              disabled={Boolean(restartConfirmSource && restartingIds.has(restartConfirmSource.id))}
              onClick={() => {
                if (restartConfirmSource) restartMutation.mutate(restartConfirmSource);
              }}
            >
              {restartConfirmSource && restartingIds.has(restartConfirmSource.id) ? '执行中…' : '确认重连扫描'}
            </button>
          </>
        }
      >
        <InlineNotice tone="warning">
          <p>该采集源当前处于正常在线状态，重连扫描会短暂中断下级连接并重新发现点表，确认继续吗？</p>
        </InlineNotice>
      </Modal>
    </div>
  );
}

function SessionRow({
  session,
  groups,
  sourceById,
  nowMs,
  onSwitchSession,
}: {
  session: UaSession;
  groups: Group[];
  sourceById: Map<string, Source>;
  nowMs: number;
  onSwitchSession: (group: Group) => void;
}) {
  const connectedSecs = elapsedSecondsSince(session.connectedAt, undefined, nowMs);
  return (
    <tr>
      <td>
        <strong>{session.clientName}</strong>
        <span className="sub-cell">
          {session.remoteAddress} · {shortSessionId(session.id)}
          {session.clientApplicationUri && session.clientApplicationUri !== session.clientName ? ` · ${session.clientApplicationUri}` : ''}
        </span>
      </td>
      <td>
        <StatusBadge
          state={session.attached ? 'good' : 'warning'}
          label={session.attached ? '连接正常' : '已断开（会话保留）'}
          compact
        />
      </td>
      <td>
        <span>{formatNumber(session.subscriptionCount)} 订阅</span>
        <span className="sub-cell">{formatNumber(session.monitoredItemCount)} 监控项</span>
      </td>
      <td>
        <span>{connectedSecs !== undefined ? `在线 ${formatDurationCompact(connectedSecs)}` : '—'}</span>
        <span className="sub-cell">活动 {formatRelativeTime(session.lastSeenAt, nowMs)}</span>
      </td>
      <td>
        <div className="session-routes-list">
          {groups.length === 0 ? (
            <span className="text-muted">—</span>
          ) : (
            groups.map((group) => {
              const selectedId = session.selectedSources[group.id] ?? group.defaultSourceId;
              const selectedSource = selectedId ? sourceById.get(selectedId) : undefined;
              const deviated = Boolean(group.defaultSourceId && selectedId !== group.defaultSourceId);
              return (
                <span key={group.id} className={`session-route-chip${deviated ? ' is-deviated' : ''}`}>
                  <span className="session-route-group">{group.name || group.id}：</span>
                  <strong>{selectedSource?.name || selectedId || '未选源'}</strong>
                  {deviated ? <em className="route-deviation-tag">偏离默认源</em> : null}
                  <button
                    type="button"
                    className="chip-action-button"
                    disabled={group.pendingCommandCount > 0}
                    title={group.pendingCommandCount > 0 ? '存在执行中命令，暂不可切源' : `为该上位机切换“${group.name || group.id}”采集源`}
                    onClick={() => onSwitchSession(group)}
                  >
                    切源
                  </button>
                </span>
              );
            })
          )}
        </div>
      </td>
    </tr>
  );
}
