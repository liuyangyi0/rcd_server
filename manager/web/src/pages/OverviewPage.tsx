import { useMemo, useState } from 'react';
import { useQueries, useQuery } from '@tanstack/react-query';
import {
  AlertTriangle,
  ArrowRight,
  BellRing,
  CheckCircle2,
  ChevronDown,
  ChevronUp,
  CircleAlert,
  Clock,
  Plus,
  RefreshCw,
  ServerOff,
  ShieldAlert,
  Split,
  TriangleAlert,
} from 'lucide-react';
import { NavLink, useNavigate } from 'react-router-dom';
import {
  useAlarms,
  useCommands,
  useDeviceVersions,
  useGroups,
  useOverview,
  useSessions,
  useSources,
  useSystemInfo,
} from '../api/queries';
import { useCalculationStatus } from '../api/calculations';
import { getRedundancy, redundancyKey, type RedundancyView } from '../api/redundancy';
import type { Group, HealthState, Source, UaSession } from '../api/types';
import { CopyTextButton } from '../components/CopyTextButton';
import { EmptyState, ErrorState, LoadingState } from '../components/PageState';
import { PageHeader } from '../components/PageHeader';
import { StatusBadge } from '../components/StatusBadge';
import { GroupDetailDrawer } from '../features/selection/GroupDetailDrawer';
import { SourceSwitchDialog } from '../features/selection/SourceSwitchDialog';
import { SourceDiagnosticsModal } from '../features/config/SourceDiagnosticsModal';
import { SourceFormModal } from '../features/config/SourceFormModal';
import { SetupWizard } from '../features/config/SetupWizard';
import {
  elapsedSecondsSince,
  formatDateTime,
  formatDuration,
  formatDurationCompact,
  formatNumber,
  formatRelativeTime,
  shortClientName,
  shortSessionId,
} from '../lib/format';
import { stateLabel, statusCodeLabel } from '../lib/labels';
import { isActiveState, sourceHealth } from '../lib/status';
import { sourceGroupIds, sourceHasGroup, sourceSelectableForGroup } from '../lib/sourceGroups';
import { useSessionSelection } from '../hooks/useSessionSelection';
import { useServerOffsetMs } from '../hooks/useServerClock';
import { useRelativeTick } from '../hooks/useRelativeTick';
import './OverviewPage.css';

interface HealthCheckResult {
  ok: boolean;
  checks: Record<string, string>;
}

interface AttentionItem {
  key: string;
  tone: 'bad' | 'warning';
  icon: 'health' | 'cert' | 'source' | 'conflict' | 'alarm' | 'deviation' | 'command' | 'calc' | 'version';
  title: string;
  detail: string;
  meta?: string;
  to: string;
}

const isConnectedState = (state: string) => state.toLowerCase() === 'connected';

function effectiveSourceHealth(source: Source): HealthState {
  const link = sourceHealth(source);
  return link === 'good' && source.badPoints > 0 ? 'warning' : link;
}

function catalogBadgeState(state: string, enabled: boolean): HealthState {
  if (!enabled) return 'unknown';
  const normalized = state.toLowerCase();
  if (['ready', 'valid', 'complete'].includes(normalized)) return 'good';
  if (normalized.includes('conflict')) return 'bad';
  return 'warning';
}

function catalogStateLabel(value: string): string {
  if (value.toLowerCase().includes('conflict')) return '目录冲突';
  return stateLabel(value);
}

function groupTone(group: Group, members: Source[], defaultSource?: Source): HealthState {
  const enabledMembers = members.filter((source) => source.enabled);
  if (members.length === 0 || enabledMembers.length === 0) return 'unknown';
  if (defaultSource && sourceHealth(defaultSource) === 'bad') return 'bad';
  if (enabledMembers.every((source) => sourceHealth(source) === 'bad')) return 'bad';
  if (group.pendingCommandCount > 0) return 'warning';
  if (
    defaultSource?.catalogState.toLowerCase().includes('conflict')
    || group.status === 'warning'
    || enabledMembers.some((source) => effectiveSourceHealth(source) !== 'good')
  ) {
    return 'warning';
  }
  return 'good';
}

function useHealth() {
  return useQuery<HealthCheckResult>({
    queryKey: ['overview', 'healthz'],
    queryFn: async ({ signal }) => {
      const response = await fetch('/healthz', { signal, cache: 'no-store', credentials: 'same-origin' });
      const body = (await response.json()) as { ok?: boolean; checks?: Record<string, string> };
      return { ok: response.ok && body?.ok === true, checks: body?.checks ?? {} };
    },
    refetchInterval: 30_000,
    retry: false,
  });
}

function Quality({
  good,
  bad,
  total,
  known,
  badTo,
}: {
  good: number;
  bad: number;
  total: number;
  known?: boolean;
  badTo?: string;
}) {
  if (!known) return <span className="text-muted">目录 {formatNumber(total)} 点</span>;
  return (
    <span className="quality-pair">
      <span className="text-good">Good {formatNumber(good)}</span>
      {bad > 0 && badTo ? (
        <NavLink className="text-bad" to={badTo}>
          Bad {formatNumber(bad)}
        </NavLink>
      ) : (
        <span className={bad ? 'text-bad' : 'text-muted'}>Bad {formatNumber(bad)}</span>
      )}
    </span>
  );
}

function AutoSwitchPill({ view, pending, error }: { view?: RedundancyView; pending: boolean; error: boolean }) {
  if (pending && !view) return <span className="pill-badge pill-neutral">读取中</span>;
  if (error && !view) return <span className="pill-badge pill-neutral" title="未能读取自动切源策略">未确认</span>;
  if (!view?.policy.enabled) {
    return (
      <span className="pill-badge pill-neutral" title="自动切源默认关闭，按手动配置路由">
        关闭
      </span>
    );
  }
  if (view.policy.default_automatic) {
    return (
      <div className="overview-autoswitch-cell">
        <span className="pill-badge pill-warning" title="组自动切源与默认源自动切换均已开启">
          已开启
        </span>
        <span className="sub-cell text-warning">含默认源</span>
      </div>
    );
  }
  return (
    <span className="pill-badge pill-blue" title="已开启本组自动切源（组默认源仍固定）">
      已开启
    </span>
  );
}

export default function OverviewPage() {
  const navigate = useNavigate();
  const relativeTick = useRelativeTick(10000);
  const serverOffsetMs = useServerOffsetMs();

  const overview = useOverview();
  const health = useHealth();
  const systemQuery = useSystemInfo();
  const groupsQuery = useGroups();
  const sourcesQuery = useSources();
  const sessionsQuery = useSessions();
  const commandsQuery = useCommands({ page: 1, pageSize: 10 });
  const alarmsQuery = useAlarms({ page: 1, pageSize: 50, status: 'Open' });
  const versionsQuery = useDeviceVersions({ page: 1, pageSize: 1 });
  const calculationQuery = useCalculationStatus();

  const nowMs = useMemo(
    () => Date.now() + serverOffsetMs,
    [
      relativeTick,
      serverOffsetMs,
      overview.dataUpdatedAt,
      sourcesQuery.dataUpdatedAt,
      sessionsQuery.dataUpdatedAt,
      commandsQuery.dataUpdatedAt,
      alarmsQuery.dataUpdatedAt,
    ],
  );

  const [selectedGroupId, setSelectedGroupId] = useState<string>();
  const [switchState, setSwitchState] = useState<{ groupId: string; mode: 'default' | 'session'; sessionId?: string }>();
  const [diagnostics, setDiagnostics] = useState<{ sourceId: string; mode: 'probe' | 'conflicts' }>();
  const [editingSourceId, setEditingSourceId] = useState<string>();
  const [expandAttention, setExpandAttention] = useState(false);
  const [setupOpen, setSetupOpen] = useState(false);
  const [message, setMessage] = useState('');

  const groups = groupsQuery.data ?? [];
  const sources = sourcesQuery.data ?? [];
  const sessions = sessionsQuery.data ?? [];
  const { sessionId, setSessionId } = useSessionSelection(sessions);
  const data = overview.data;

  const redundancyQueries = useQueries({
    queries: groups.map((group) => ({
      queryKey: redundancyKey(group.id),
      queryFn: () => getRedundancy(group.id),
      staleTime: 30_000,
      refetchInterval: 30_000,
      retry: false,
    })),
  });

  const redundancyByGroup = useMemo(() => {
    const map = new Map<string, { view?: RedundancyView; pending: boolean; error: boolean }>();
    groups.forEach((group, index) => {
      const query = redundancyQueries[index];
      map.set(group.id, {
        view: query?.data,
        pending: Boolean(query?.isPending),
        error: Boolean(query?.isError),
      });
    });
    return map;
  }, [groups, redundancyQueries]);

  const sourceMap = useMemo(() => new Map(sources.map((source) => [source.id, source])), [sources]);
  const sourcesByGroup = useMemo(() => {
    const map = new Map<string, Source[]>();
    for (const source of sources) {
      for (const id of sourceGroupIds(source)) {
        const list = map.get(id) ?? [];
        list.push(source);
        map.set(id, list);
      }
    }
    return map;
  }, [sources]);

  const selectedGroup = groups.find((group) => group.id === selectedGroupId);
  const activeSwitchGroup = switchState ? groups.find((group) => group.id === switchState.groupId) : undefined;
  const activeDiagnosticSource = diagnostics ? sourceMap.get(diagnostics.sourceId) : undefined;
  const activeEditingSource = editingSourceId ? sourceMap.get(editingSourceId) : undefined;

  const sourceCounts = useMemo(() => {
    let onlineGood = 0;
    let degraded = 0;
    let bad = 0;
    let disabled = 0;
    for (const source of sources) {
      if (!source.enabled) {
        disabled += 1;
        continue;
      }
      const h = effectiveSourceHealth(source);
      if (h === 'good') onlineGood += 1;
      else if (h === 'warning') degraded += 1;
      else bad += 1;
    }
    return { onlineGood, degraded, bad, disabled, enabledTotal: sources.length - disabled };
  }, [sources]);

  const sortedSources = useMemo(
    () =>
      [...sources].sort((a, b) => {
        const order: Record<HealthState, number> = { bad: 0, warning: 1, unknown: 2, good: 3 };
        return (
          order[effectiveSourceHealth(a)] - order[effectiveSourceHealth(b)]
          || b.badPoints - a.badPoints
          || a.id.localeCompare(b.id)
        );
      }),
    [sources],
  );

  const unacknowledgedOpenAlarms = useMemo(
    () => (alarmsQuery.data?.items ?? []).filter((alarm) => !alarm.acknowledgedAt),
    [alarmsQuery.data?.items],
  );

  const deviations = useMemo(
    () =>
      groups.reduce(
        (count, group) =>
          count
          + sessions.filter(
            (session) =>
              Boolean(group.defaultSourceId)
              && (session.selectedSources[group.id] ?? group.defaultSourceId) !== group.defaultSourceId,
          ).length,
        0,
      ),
    [groups, sessions],
  );

  const deviatingSessionCount = useMemo(
    () =>
      sessions.filter((session) =>
        groups.some((group) => {
          const selected = session.selectedSources[group.id] ?? group.defaultSourceId;
          return Boolean(group.defaultSourceId && selected !== group.defaultSourceId);
        }),
      ).length,
    [groups, sessions],
  );

  const selectedRouteCount = useMemo(
    () =>
      groups.reduce(
        (count, group) =>
          count
          + sessions.filter(
            (session) =>
              !group.defaultSourceId
              || (session.selectedSources[group.id] ?? group.defaultSourceId) === group.defaultSourceId,
          ).length,
        0,
      ),
    [groups, sessions],
  );

  const recentCommands = commandsQuery.data?.items ?? [];
  const failedCommands = useMemo(
    () =>
      recentCommands.filter((command) => {
        const result = command.result.toLowerCase();
        return Boolean(command.error) || result === 'failed' || result === 'timedout' || result === 'timeout';
      }),
    [recentCommands],
  );

  const pendingCommandCount = useMemo(
    () => groups.reduce((sum, group) => sum + group.pendingCommandCount, 0),
    [groups],
  );

  const calculationBad = calculationQuery.data?.badCount ?? 0;
  const versionSummary = versionsQuery.data?.summary;
  const versionIssues =
    (versionSummary?.failed ?? 0) + (versionSummary?.mismatch ?? 0) + (versionSummary?.offlineCached ?? 0);
  const versionTargetStatus =
    (versionSummary?.failed ?? 0) > 0
      ? 'failed'
      : (versionSummary?.mismatch ?? 0) > 0
        ? 'mismatch'
        : 'offline_cached';

  const unacknowledgedCount = data?.unacknowledgedAlarms ?? unacknowledgedOpenAlarms.length;
  const openAlarmCount = data?.openAlarms ?? alarmsQuery.data?.total ?? unacknowledgedOpenAlarms.length;

  const cert = systemQuery.data?.certificate;
  const certError = Boolean(cert?.error);
  const certExpired = Boolean(cert && !cert.error && (!cert.validNow || cert.daysRemaining <= 0));
  const certExpiring = Boolean(cert && !cert.error && cert.validNow && cert.daysRemaining > 0 && cert.expiryWarning);
  const certOk = Boolean(cert && !cert.error && cert.validNow && cert.daysRemaining > 0 && !cert.expiryWarning);

  const attentionItems = useMemo<AttentionItem[]>(() => {
    const items: AttentionItem[] = [];

    if (health.isSuccess && !health.data.ok) {
      const failedChecks = Object.entries(health.data.checks)
        .filter(([, status]) => status.trim().toLowerCase() !== 'ok')
        .map(([key, reason]) => `${key}：${reason}`);
      items.push({
        key: 'healthz',
        tone: 'bad',
        icon: 'health',
        title: '管理服务子系统检查异常',
        detail: failedChecks.join('；') || '部分子系统不可用',
        meta: '系统维护',
        to: '/settings?tab=runtime',
      });
    }

    if (certError && cert) {
      items.push({
        key: 'cert',
        tone: 'bad',
        icon: 'cert',
        title: 'OPC UA 服务证书读取失败',
        detail: cert.error || '无法解析服务端证书',
        meta: '检查证书',
        to: '/settings?tab=runtime',
      });
    } else if (certExpired && cert) {
      items.push({
        key: 'cert',
        tone: 'bad',
        icon: 'cert',
        title: 'OPC UA 服务证书已过期或尚未生效',
        detail: `剩余 ${cert.daysRemaining} 天，请尽快更换证书`,
        meta: '更换证书',
        to: '/settings?tab=runtime',
      });
    } else if (certExpiring && cert) {
      items.push({
        key: 'cert',
        tone: 'warning',
        icon: 'cert',
        title: 'OPC UA 服务证书即将到期',
        detail: `剩余 ${cert.daysRemaining} 天（到期 ${formatDateTime(cert.notAfter)}）`,
        meta: '查看证书',
        to: '/settings?tab=runtime',
      });
    }

    // Deduplicated per enabled source: catalog conflict > link unhealthy > point quality degraded.
    let coveredBadPoints = 0;
    for (const source of sortedSources) {
      if (!source.enabled) continue;
      const link = sourceHealth(source);
      const hasConflict =
        source.catalogState.toLowerCase().includes('conflict') || (source.catalogConflicts?.length ?? 0) > 0;
      if (hasConflict) {
        coveredBadPoints += source.badPoints;
        items.push({
          key: `source:${source.id}`,
          tone: 'bad',
          icon: 'conflict',
          title: `目录冲突 · ${source.name || source.id}`,
          detail: source.catalogConflicts?.[0]?.message || source.lastError || catalogStateLabel(source.catalogState),
          meta: '去运维',
          to: `/sources?operations=${encodeURIComponent(source.id)}`,
        });
      } else if (link !== 'good') {
        coveredBadPoints += source.badPoints;
        items.push({
          key: `source:${source.id}`,
          tone: 'bad',
          icon: 'source',
          title: `来源异常 · ${source.name || source.id}`,
          detail:
            source.lastError
            || `链路：${stateLabel(source.connectionState)} · 会话${stateLabel(source.sessionState)} · 订阅${stateLabel(source.subscriptionState)}`,
          meta: formatRelativeTime(source.lastDataAt, nowMs),
          to: `/operations?tab=events&source=${encodeURIComponent(source.id)}`,
        });
      } else if (source.badPoints > 0) {
        coveredBadPoints += source.badPoints;
        items.push({
          key: `source:${source.id}`,
          tone: 'warning',
          icon: 'source',
          title: `点位质量降级 · ${source.name || source.id}`,
          detail: `${formatNumber(source.badPoints)} / ${formatNumber(source.totalPoints)} 个点位非 Good`,
          meta: '异常点',
          to: `/points?source=${encodeURIComponent(source.id)}&quality=bad`,
        });
      }
    }

    if (coveredBadPoints === 0 && (data?.badPoints ?? 0) > 0) {
      items.push({
        key: 'points-bad',
        tone: 'bad',
        icon: 'source',
        title: '采集点质量异常',
        detail: `${formatNumber(data?.badPoints ?? 0)} 个来源点为非 Good`,
        meta: '查看点位',
        to: '/points?quality=bad',
      });
    }

    for (const group of groups) {
      if (group.pendingCommandCount > 0) {
        items.push({
          key: `pending-cmd:${group.id}`,
          tone: 'warning',
          icon: 'command',
          title: `执行中命令 · ${group.name || group.id}`,
          detail: `${group.pendingCommandCount} 条命令等待下级回执，期间本组选源已锁定`,
          meta: '查看命令',
          to: `/commands?group=${encodeURIComponent(group.id)}`,
        });
      }
    }

    if (failedCommands.length > 0) {
      const latestFailed = failedCommands[0];
      const isTimeout = latestFailed.result.toLowerCase().includes('time');
      const statusParam = isTimeout ? 'TimedOut' : 'Failed';
      const failedQuery = new URLSearchParams({ status: statusParam });
      if (failedCommands.length === 1 && latestFailed.sourceId) failedQuery.set('source', latestFailed.sourceId);
      items.push({
        key: 'commands-failed',
        tone: 'bad',
        icon: 'command',
        title: `近期命令执行异常（${failedCommands.length} 条）`,
        detail: `${latestFailed.sourceId} · ${latestFailed.port}${latestFailed.error ? `：${latestFailed.error}` : `（${stateLabel(latestFailed.result)}）`}`,
        meta: formatRelativeTime(latestFailed.createdAt, nowMs),
        to: `/commands?${failedQuery.toString()}`,
      });
    }

    if (unacknowledgedOpenAlarms.length > 0) {
      for (const alarm of unacknowledgedOpenAlarms) {
        const sourceName = alarm.sourceId ? sourceMap.get(alarm.sourceId)?.name || alarm.sourceId : '管理服务';
        const alarmUrl = alarm.sourceId
          ? `/operations?tab=alarms&state=Open&range=all&source=${encodeURIComponent(alarm.sourceId)}`
          : '/operations?tab=alarms&state=Open&range=all';
        items.push({
          key: `alarm:${alarm.id}`,
          tone: alarm.severity.toLowerCase() === 'critical' ? 'bad' : 'warning',
          icon: 'alarm',
          title: `未确认告警 · ${sourceName}`,
          detail: alarm.message,
          meta: formatRelativeTime(alarm.updatedAt, nowMs),
          to: alarmUrl,
        });
      }
    } else if (unacknowledgedCount > 0) {
      items.push({
        key: 'alarms-summary',
        tone: 'bad',
        icon: 'alarm',
        title: `未确认告警 · 共 ${formatNumber(unacknowledgedCount)} 条`,
        detail: `${formatNumber(openAlarmCount)} 条告警未恢复，请前往确认`,
        meta: '查看告警',
        to: '/operations?tab=alarms&state=Open&range=all',
      });
    }

    if (deviations > 0) {
      items.push({
        key: 'session-deviations',
        tone: 'warning',
        icon: 'deviation',
        title: 'Session 路由偏离默认',
        detail: `${deviatingSessionCount} 台上位机共 ${deviations} 条偏离，${selectedRouteCount} 条与默认一致`,
        meta: '查看选源',
        to: '/groups',
      });
    }

    if (calculationBad > 0 || calculationQuery.data?.lastError || calculationQuery.data?.pendingRestart) {
      items.push({
        key: 'calculation',
        tone: calculationQuery.data?.lastError || calculationBad > 0 ? 'bad' : 'warning',
        icon: 'calc',
        title:
          calculationBad > 0
            ? '计算结果质量异常'
            : calculationQuery.data?.lastError
              ? '中央计算执行异常'
              : '计算规则变更待重启',
        detail:
          calculationQuery.data?.lastError
          || (calculationBad > 0
            ? `${formatNumber(calculationBad)} 个计算点为非 Good`
            : `revision ${calculationQuery.data?.pendingRevision ?? ''} 待重启生效`),
        meta: '计算中心',
        to: calculationBad > 0 || calculationQuery.data?.lastError ? '/calculations?quality=bad' : '/calculations?tab=versions',
      });
    }

    if (versionIssues > 0) {
      items.push({
        key: 'device-versions',
        tone: 'warning',
        icon: 'version',
        title: '设备版本需要检查',
        detail: `${formatNumber(versionIssues)} 个失败、不一致或离线缓存项`,
        meta: '查看版本',
        to: `/device-versions?status=${versionTargetStatus}`,
      });
    }

    return items;
  }, [
    calculationBad,
    calculationQuery.data?.lastError,
    calculationQuery.data?.pendingRestart,
    calculationQuery.data?.pendingRevision,
    cert,
    certError,
    certExpired,
    certExpiring,
    data?.badPoints,
    deviatingSessionCount,
    deviations,
    failedCommands,
    groups,
    health.data,
    health.isSuccess,
    nowMs,
    openAlarmCount,
    selectedRouteCount,
    sortedSources,
    sourceMap,
    unacknowledgedCount,
    unacknowledgedOpenAlarms,
    versionIssues,
    versionTargetStatus,
  ]);

  const loading = groupsQuery.isLoading || sourcesQuery.isLoading || sessionsQuery.isLoading;
  const firstError = groupsQuery.error ?? sourcesQuery.error ?? sessionsQuery.error;
  const attentionQueries = [
    overview,
    health,
    systemQuery,
    groupsQuery,
    sourcesQuery,
    sessionsQuery,
    alarmsQuery,
    versionsQuery,
    calculationQuery,
  ];
  const attentionUnconfirmed = attentionQueries.some((query) => query.isPending || query.isError);
  const attentionError = attentionQueries.find((query) => query.isError)?.error;
  const overviewConfirmed = overview.isSuccess && Boolean(data);
  const overviewTimestamp = overview.dataUpdatedAt
    ? formatDateTime(new Date(overview.dataUpdatedAt).toISOString())
    : '尚未确认';

  const serviceStatus = useMemo(() => {
    if (!overviewConfirmed) {
      return { cls: 'text-warning', label: overview.isPending ? '正在读取' : '状态未知' };
    }
    if (data?.managerState === 'stopped') return { cls: 'text-bad', label: '已停止' };
    if (data?.managerState === 'starting') return { cls: 'text-warning', label: '启动中' };
    if (data?.managerState !== 'running') return { cls: 'text-bad', label: '异常' };
    if (health.isSuccess && !health.data.ok) return { cls: 'text-warning', label: '降级' };
    return { cls: 'text-good', label: '运行中' };
  }, [data?.managerState, health.data?.ok, health.isSuccess, overview.isPending, overviewConfirmed]);

  type MetricTone = 'bad' | 'warning' | undefined;
  const serviceTone: MetricTone =
    (overviewConfirmed && data?.managerState !== 'running' && data?.managerState !== 'starting')
    || (health.isSuccess && !health.data.ok)
    || certError
    || certExpired
      ? 'bad'
      : !overviewConfirmed
        || overview.isError
        || health.isError
        || systemQuery.isError
        || data?.managerState === 'starting'
        || certExpiring
        ? 'warning'
        : undefined;

  const sourcesTone: MetricTone =
    overviewConfirmed && ((data?.abnormalSources ?? 0) > 0 || sourceCounts.bad > 0)
      ? 'bad'
      : !overviewConfirmed || overview.isError || sourcesQuery.isError || sourceCounts.degraded > 0
        ? 'warning'
        : undefined;

  const pointsCalcTone: MetricTone =
    (overviewConfirmed && (data?.badPoints ?? 0) > 0) || calculationBad > 0 || Boolean(calculationQuery.data?.lastError)
      ? 'bad'
      : !overviewConfirmed
        || overview.isError
        || calculationQuery.isError
        || Boolean(calculationQuery.data?.pendingRestart)
        || (overviewConfirmed && !data?.qualityKnown && (data?.totalPoints ?? 0) > 0)
        ? 'warning'
        : undefined;

  const sessionsTone: MetricTone =
    !overviewConfirmed || overview.isError || sessionsQuery.isError || groupsQuery.isError || deviatingSessionCount > 0
      ? 'warning'
      : undefined;

  const commandsVersionTone: MetricTone =
    failedCommands.length > 0 || (versionSummary?.failed ?? 0) > 0
      ? 'bad'
      : !overviewConfirmed
        || !groupsQuery.isSuccess
        || groupsQuery.isError
        || commandsQuery.isError
        || versionsQuery.isError
        || pendingCommandCount > 0
        || versionIssues > 0
        ? 'warning'
        : undefined;

  const alarmsTone: MetricTone =
    overviewConfirmed && unacknowledgedCount > 0
      ? 'bad'
      : !overviewConfirmed || overview.isError || alarmsQuery.isError || (overviewConfirmed && openAlarmCount > 0)
        ? 'warning'
        : undefined;

  const visibleAttention = expandAttention ? attentionItems : attentionItems.slice(0, 6);

  const handleRefreshAll = () => {
    void Promise.all([
      overview.refetch(),
      health.refetch(),
      systemQuery.refetch(),
      groupsQuery.refetch(),
      sourcesQuery.refetch(),
      sessionsQuery.refetch(),
      commandsQuery.refetch(),
      alarmsQuery.refetch(),
      versionsQuery.refetch(),
      calculationQuery.refetch(),
      ...redundancyQueries.map((query) => query.refetch()),
    ]);
  };

  return (
    <div className="page overview-page operations-dashboard">
      <PageHeader
        title="运行总览"
        code="OVERVIEW"
        description={`${overviewConfirmed ? '概览确认' : '上次概览确认'} · ${overviewTimestamp}`}
        actions={
          <>
            <button type="button" className="button button-secondary" onClick={handleRefreshAll}>
              <RefreshCw size={15} aria-hidden="true" />
              刷新
            </button>
            {groups.length === 0 && groupsQuery.isSuccess ? (
              <button type="button" className="button button-primary" onClick={() => setSetupOpen(true)}>
                <Plus size={16} aria-hidden="true" />
                首次配置
              </button>
            ) : null}
          </>
        }
      />

      {message ? (
        <div className="success-banner" role="status">
          <span>{message}</span>
          <button type="button" onClick={() => setMessage('')}>
            关闭
          </button>
        </div>
      ) : null}
      {overview.isError ? (
        <div className="top-error" role="alert">
          管理 API 当前不可用，以下运行数据可能不完整。
        </div>
      ) : null}

      {/* Top 3-Second Shift Health Strip */}
      <section className="health-strip" aria-label="运行态势">
        <NavLink className="health-metric health-metric-link" data-tone={serviceTone} to="/settings?tab=runtime">
          <span>管理 OPC / 证书</span>
          <strong className={serviceStatus.cls}>{serviceStatus.label}</strong>
          <small>
            {!overviewConfirmed ? (
              '已运行 —'
            ) : health.isSuccess && !health.data.ok ? (
              <span className="text-bad">子系统检查异常</span>
            ) : certError || certExpired ? (
              <span className="text-bad">{certError ? '证书读取失败' : '证书已过期'}</span>
            ) : certExpiring && cert ? (
              <span className="text-warning">证书剩 {cert.daysRemaining} 天</span>
            ) : (
              `已运行 ${formatDuration(data?.uptimeSeconds ?? 0)}${certOk ? ' · 证书正常' : ''}`
            )}
          </small>
        </NavLink>

        <NavLink className="health-metric health-metric-link" data-tone={sourcesTone} to="/sources">
          <span>下级来源</span>
          <strong>
            <i
              className={`mono ${
                !overviewConfirmed
                  ? 'text-muted'
                  : (data?.abnormalSources ?? 0) > 0 || sourceCounts.bad > 0
                    ? 'text-bad'
                    : sourceCounts.degraded > 0
                      ? 'text-warning'
                      : 'text-good'
              }`}
            >
              {overviewConfirmed ? formatNumber(data?.connectedSources ?? 0) : '—'}
            </i>
            <em>/</em>
            <span className="mono">{overviewConfirmed ? formatNumber(data?.totalSources ?? 0) : '—'}</span>
          </strong>
          <small>
            {overviewConfirmed
              ? `${data?.abnormalSources ?? 0} 个异常${sourceCounts.disabled > 0 ? ` · ${sourceCounts.disabled} 停用` : ''}`
              : '等待确认'}
          </small>
        </NavLink>

        <div className="health-metric health-metric-wide" data-tone={pointsCalcTone}>
          <span>点位与计算</span>
          <strong>
            <NavLink
              className="quality-pair"
              to={overviewConfirmed && (data?.badPoints ?? 0) > 0 ? '/points?quality=bad' : '/points'}
            >
              {overviewConfirmed && data?.qualityKnown ? (
                <>
                  <i className="mono text-good">{formatNumber(data.goodPoints)} Good</i>
                  <em>/</em>
                  <i className={`mono ${data.badPoints ? 'text-bad' : 'text-muted'}`}>{formatNumber(data.badPoints)} Bad</i>
                </>
              ) : overviewConfirmed ? (
                <>
                  <i className="mono">{formatNumber(data?.totalPoints ?? 0)}</i> 点
                </>
              ) : (
                '—'
              )}
            </NavLink>
          </strong>
          <small>
            <NavLink to={calculationBad > 0 ? '/calculations?quality=bad' : '/calculations'}>
              {calculationQuery.isError ? (
                <span className="text-warning">计算状态未确认</span>
              ) : calculationQuery.isPending ? (
                '计算读取中…'
              ) : calculationBad > 0 ? (
                <span className="text-bad">计算 {formatNumber(calculationBad)} 非 Good</span>
              ) : calculationQuery.data?.pendingRestart ? (
                <span className="text-warning">计算规则待重启</span>
              ) : (calculationQuery.data?.ruleCount ?? 0) > 0 ? (
                `计算 ${formatNumber(calculationQuery.data?.ruleCount ?? 0)} 规则正常`
              ) : (
                '计算 0 规则'
              )}
            </NavLink>
          </small>
        </div>

        <NavLink className="health-metric health-metric-link" data-tone={sessionsTone} to="/groups">
          <span>上位机会话</span>
          <strong>
            <i className="mono">{overviewConfirmed ? formatNumber(data?.sessionCount ?? 0) : '—'}</i>
          </strong>
          <small className={deviatingSessionCount > 0 ? 'text-warning' : undefined}>
            {!overviewConfirmed
              ? '等待确认'
              : deviatingSessionCount > 0
                ? `${deviatingSessionCount} 台偏离默认源`
                : `${formatNumber(data?.subscriptionCount ?? 0)} 个订阅 · 无偏离`}
          </small>
        </NavLink>

        <div className="health-metric" data-tone={commandsVersionTone}>
          <span>命令与版本</span>
          <strong>
            <NavLink to="/commands">
              <i className={`mono ${pendingCommandCount > 0 ? 'text-warning' : 'text-good'}`}>
                {groupsQuery.isSuccess ? formatNumber(pendingCommandCount) : '—'}
              </i>
              <em>执行中</em>
            </NavLink>
          </strong>
          <small>
            <NavLink to={versionIssues > 0 ? `/device-versions?status=${versionTargetStatus}` : '/device-versions'}>
              {versionsQuery.isError ? (
                <span className="text-warning">版本未确认</span>
              ) : versionsQuery.isPending ? (
                '版本读取中…'
              ) : versionIssues > 0 ? (
                <span className="text-warning">版本异常 {formatNumber(versionIssues)} 项</span>
              ) : (
                `版本正常 (${formatNumber(versionSummary?.total ?? 0)})`
              )}
            </NavLink>
          </small>
        </div>

        <NavLink
          className="health-metric health-metric-link"
          data-tone={alarmsTone}
          to="/operations?tab=alarms&state=Open&range=all"
        >
          <span>未确认告警</span>
          <strong
            className={
              !overviewConfirmed
                ? 'text-muted'
                : unacknowledgedCount > 0
                  ? 'text-bad'
                  : openAlarmCount > 0
                    ? 'text-warning'
                    : 'text-good'
            }
          >
            <i className="mono">{overviewConfirmed ? formatNumber(unacknowledgedCount) : '—'}</i>
          </strong>
          <small>{overviewConfirmed ? `${formatNumber(openAlarmCount)} 个未恢复` : '等待确认'}</small>
        </NavLink>

        <NavLink
          className={`button ${unacknowledgedCount > 0 ? 'button-danger' : 'button-secondary'} health-strip-action`}
          to="/operations?tab=alarms&state=Open&range=all"
        >
          查看告警
        </NavLink>
      </section>

      {/* Primary Grid: Group Routing Summary + Deduplicated Attention Queue */}
      <div className="overview-primary-grid">
        <section className="work-panel route-panel">
          <div className="panel-heading">
            <div className="panel-heading-inline">
              <h2>分组路由</h2>
              {groupsQuery.isSuccess ? (
                <span className="overview-panel-meta">
                  {groups.length} 组
                  {deviatingSessionCount > 0 ? ` · ${deviatingSessionCount} 会话偏离（${deviations} 条）` : ''}
                </span>
              ) : null}
            </div>
            <NavLink to="/groups">
              管理选源 <ArrowRight size={15} aria-hidden="true" />
            </NavLink>
          </div>
          {loading ? (
            <LoadingState label="正在加载分组路由…" />
          ) : firstError ? (
            <ErrorState
              error={firstError}
              onRetry={() => void Promise.all([groupsQuery.refetch(), sourcesQuery.refetch(), sessionsQuery.refetch()])}
            />
          ) : groups.length === 0 ? (
            <EmptyState title="尚未配置分组" description="创建分组并添加来源后，路由状态会显示在这里。" />
          ) : (
            <div className="table-scroll-frame">
              <table className="data-table compact-table overview-route-table">
                <thead>
                  <tr>
                    <th>分组</th>
                    <th>默认来源</th>
                    <th>自动切源</th>
                    <th>点位质量</th>
                    <th>在线 Session</th>
                    <th className="align-right">待处理</th>
                    <th className="align-right">操作</th>
                  </tr>
                </thead>
                <tbody>
                  {groups.map((group) => {
                    const members = sourcesByGroup.get(group.id) ?? [];
                    const defaultSource = group.defaultSourceId ? sourceMap.get(group.defaultSourceId) : undefined;
                    const tone = groupTone(group, members, defaultSource);
                    const deviated = group.defaultSourceId
                      ? sessions.filter(
                          (session) =>
                            (session.selectedSources[group.id] ?? group.defaultSourceId) !== group.defaultSourceId,
                        ).length
                      : 0;
                    const consistent = sessions.length - deviated;
                    const hasSelectable = members.some((source) => sourceSelectableForGroup(source, group.id));
                    const canSwitchDefault =
                      (hasSelectable || Boolean(group.defaultSourceId)) && group.pendingCommandCount === 0;
                    const redundancy = redundancyByGroup.get(group.id);
                    const groupDisplayName = group.name || group.id;
                    const defaultSourceName = defaultSource?.name || group.defaultSourceId;
                    return (
                      <tr
                        key={group.id}
                        className={`health-row health-row-${tone}${selectedGroupId === group.id ? ' selected-row' : ''}`}
                      >
                        <td>
                          <strong className="overview-cell-ellipsis" title={groupDisplayName}>
                            {groupDisplayName}
                          </strong>
                          <span className="sub-cell overview-cell-ellipsis" title={`${group.id} · ${group.sourceCount} 个来源`}>
                            {group.id} · {group.sourceCount} 个来源
                          </span>
                        </td>
                        <td>
                          <div className="overview-cell-ellipsis" title={defaultSourceName || undefined}>
                            {defaultSourceName || <span className="text-bad">未设置</span>}
                          </div>
                          <span className="sub-cell">
                            <StatusBadge
                              state={sourceHealth(defaultSource)}
                              label={
                                defaultSource
                                  ? !defaultSource.enabled
                                    ? '已停用'
                                    : stateLabel(defaultSource.connectionState)
                                  : '未知'
                              }
                              compact
                            />
                          </span>
                        </td>
                        <td>
                          <AutoSwitchPill
                            view={redundancy?.view}
                            pending={redundancy?.pending ?? false}
                            error={redundancy?.error ?? false}
                          />
                        </td>
                        <td>
                          <Quality
                            good={group.goodPoints}
                            bad={group.badPoints}
                            total={group.totalPoints}
                            known={group.qualityKnown}
                            badTo={`/points?group=${encodeURIComponent(group.id)}&quality=bad`}
                          />
                        </td>
                        <td>
                          <span>{consistent} 一致</span>
                          {deviated > 0 ? (
                            <span className="sub-cell">
                              <span className="route-deviation route-deviation-block">{deviated} 偏离</span>
                            </span>
                          ) : (
                            <span className="sub-cell">无偏离</span>
                          )}
                        </td>
                        <td className={`mono align-right${group.pendingCommandCount ? ' text-warning' : ''}`}>
                          {group.pendingCommandCount > 0 ? (
                            <NavLink
                              className="text-warning"
                              to={`/commands?group=${encodeURIComponent(group.id)}`}
                            >
                              {group.pendingCommandCount}
                            </NavLink>
                          ) : (
                            '0'
                          )}
                        </td>
                        <td className="align-right">
                          <div className="row-actions">
                            <button
                              type="button"
                              className="btn-compact button button-outline"
                              disabled={!canSwitchDefault}
                              title={
                                group.pendingCommandCount > 0
                                  ? '该分组有命令正在等待回执，暂不可切源'
                                  : !hasSelectable && group.defaultSourceId
                                    ? '组内暂无可选采集源，点击可清除默认源'
                                    : !hasSelectable
                                      ? '组内暂无点表就绪且已启用的可选采集源'
                                      : `设置 ${group.name || group.id} 默认源`
                              }
                              onClick={() => setSwitchState({ groupId: group.id, mode: 'default' })}
                            >
                              设置默认源
                            </button>
                            <button
                              type="button"
                              className="btn-compact button button-secondary"
                              onClick={() => setSelectedGroupId(group.id)}
                            >
                              详情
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
        </section>

        <aside className="work-panel attention-panel" aria-label="当前关注">
          <div className="panel-heading">
            <div className="panel-heading-inline">
              <h2>当前关注</h2>
            </div>
            <span className={attentionItems.length ? 'count-badge count-badge-bad' : 'count-badge'}>
              {attentionItems.length} 项
            </span>
          </div>
          <div className="attention-list">
            {attentionError ? (
              <ErrorState
                title="部分运行数据尚未确认"
                error={attentionError}
                onRetry={handleRefreshAll}
              />
            ) : attentionUnconfirmed ? (
              <p role="status">正在确认连接、目录、证书、计算和版本状态…</p>
            ) : null}
            {visibleAttention.map((item) => {
              const Icon =
                item.icon === 'health' || item.icon === 'cert'
                  ? ShieldAlert
                  : item.icon === 'conflict'
                    ? AlertTriangle
                    : item.icon === 'alarm'
                      ? BellRing
                      : item.icon === 'deviation'
                        ? Split
                        : item.icon === 'command'
                          ? Clock
                          : item.icon === 'version'
                            ? TriangleAlert
                            : item.icon === 'calc'
                              ? CircleAlert
                              : ServerOff;
              return (
                <NavLink
                  key={item.key}
                  to={item.to}
                  className={`attention-item${item.tone === 'warning' ? ' attention-warning' : ''}`}
                >
                  <Icon size={16} aria-hidden="true" />
                  <div>
                    <strong>{item.title}</strong>
                    <span>{item.detail}</span>
                  </div>
                  {item.meta ? <span>{item.meta}</span> : null}
                </NavLink>
              );
            })}
            {attentionItems.length > 6 ? (
              <button
                type="button"
                className="panel-footer-link table-action-link"
                onClick={() => setExpandAttention((value) => !value)}
              >
                {expandAttention ? (
                  <>
                    收起 <ChevronUp size={14} aria-hidden="true" />
                  </>
                ) : (
                  <>
                    展开全部（共 {attentionItems.length} 项） <ChevronDown size={14} aria-hidden="true" />
                  </>
                )}
              </button>
            ) : null}
            {attentionItems.length === 0 && !attentionUnconfirmed ? (
              <div className="attention-empty">
                <CheckCircle2 size={21} aria-hidden="true" />
                <strong>当前无需人工处理</strong>
                <span>连接、目录、采集质量、计算质量、设备版本与证书均正常</span>
              </div>
            ) : null}
          </div>
          <NavLink className="panel-footer-link" to="/operations">
            查看全部告警与审计 <ArrowRight size={15} aria-hidden="true" />
          </NavLink>
        </aside>
      </div>

      {/* Full Lower-Source Health Table (No 5-row truncation) */}
      <section className="work-panel source-health-panel" aria-label="全部下级来源健康">
        <div className="panel-heading">
          <div className="panel-heading-inline">
            <h2>全部下级来源健康</h2>
            {sourcesQuery.isSuccess ? (
              <span className="overview-panel-meta">
                正常 {sourceCounts.onlineGood} · 异常 {sourceCounts.bad} · 降级 {sourceCounts.degraded} · 停用 {sourceCounts.disabled}
              </span>
            ) : null}
          </div>
          <NavLink to="/sources">
            管理全部 {sources.length} 个来源 <ArrowRight size={15} aria-hidden="true" />
          </NavLink>
        </div>
        {sourcesQuery.isLoading ? (
          <LoadingState label="正在加载来源…" />
        ) : sourcesQuery.isError ? (
          <ErrorState error={sourcesQuery.error} onRetry={() => void sourcesQuery.refetch()} />
        ) : sources.length === 0 ? (
          <EmptyState title="暂无下级 OPC" />
        ) : (
          <div className="table-scroll-frame">
            <table className="data-table compact-table">
              <thead>
                <tr>
                  <th>来源 / Endpoint</th>
                  <th>连接 / 会话 / 订阅 / 目录</th>
                  <th>点位与监控</th>
                  <th>最近活动</th>
                  <th className="align-right">快捷诊断</th>
                </tr>
              </thead>
              <tbody>
                {sortedSources.map((source) => {
                  const rowHealth = effectiveSourceHealth(source);
                  const hasConflict =
                    source.catalogState.toLowerCase().includes('conflict') || (source.catalogConflicts?.length ?? 0) > 0;
                  const connDuration = isConnectedState(source.connectionState)
                    ? elapsedSecondsSince(source.connectedAt, undefined, nowMs)
                    : elapsedSecondsSince(source.disconnectedAt, undefined, nowMs);
                  const statusCodesTooltip = Object.entries(source.statusCodeCounts ?? {})
                    .map(([code, count]) => `${statusCodeLabel(code)}：${count} 点`)
                    .join('\n');
                  const sourcePointsBadUrl = `/points?source=${encodeURIComponent(source.id)}&quality=bad`;
                  return (
                    <tr key={source.id} className={`health-row health-row-${rowHealth}`}>
                      <td>
                        <div>
                          <strong>{source.name || source.id}</strong>
                          <span className="sub-cell mono-text" title={sourceGroupIds(source).join('、')}>
                            {source.id} · {sourceGroupIds(source).length} 个逻辑组
                          </span>
                        </div>
                        {source.endpoint ? (
                          <div className="point-name-row">
                            <span className="sub-cell mono-text endpoint-cell" title={source.endpoint}>
                              {source.endpoint}
                            </span>
                            <CopyTextButton value={source.endpoint} label="复制地址" />
                          </div>
                        ) : null}
                      </td>
                      <td>
                        {!source.enabled ? (
                          <StatusBadge state="unknown" label="已停用" compact />
                        ) : (
                          <>
                            <div className="status-sequence labelled-status">
                              <span>
                                连接{' '}
                                <StatusBadge
                                  state={
                                    source.connectionState.toLowerCase().includes('connected')
                                    && !source.connectionState.toLowerCase().includes('disconnected')
                                      ? 'good'
                                      : 'bad'
                                  }
                                  label={stateLabel(source.connectionState)}
                                  compact
                                />
                              </span>
                              <span>
                                会话{' '}
                                <StatusBadge
                                  state={
                                    isActiveState(source.sessionState)
                                      ? 'good'
                                      : source.sessionState.toLowerCase() === 'creating'
                                        ? 'warning'
                                        : 'bad'
                                  }
                                  label={stateLabel(source.sessionState)}
                                  compact
                                />
                              </span>
                              <span>
                                订阅{' '}
                                <StatusBadge
                                  state={
                                    isActiveState(source.subscriptionState)
                                      ? 'good'
                                      : source.subscriptionState.toLowerCase() === 'creating'
                                        ? 'warning'
                                        : 'bad'
                                  }
                                  label={stateLabel(source.subscriptionState)}
                                  compact
                                />
                              </span>
                              <span>
                                目录{' '}
                                <StatusBadge
                                  state={catalogBadgeState(source.catalogState, source.enabled)}
                                  label={catalogStateLabel(source.catalogState)}
                                  compact
                                />
                              </span>
                            </div>
                            {source.lastError ? (
                              <span className="sub-cell text-bad message-cell" title={source.lastError}>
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
                            <Quality
                              good={source.goodPoints}
                              bad={source.badPoints}
                              total={source.totalPoints}
                              known={source.qualityKnown}
                              badTo={sourcePointsBadUrl}
                            />
                            <span className="sub-cell">
                              监控 {formatNumber(source.monitoredCount)} · 重连 {formatNumber(source.reconnectCount)} 次
                            </span>
                          </>
                        )}
                      </td>
                      <td>
                        <div>{formatRelativeTime(source.lastDataAt, nowMs)}</div>
                        <span className="sub-cell">
                          {source.lastProbeLatencyMs !== undefined && source.lastProbeLatencyMs > 0
                            ? `探活 ${source.lastProbeLatencyMs} ms · `
                            : ''}
                          {connDuration !== undefined
                            ? `${isConnectedState(source.connectionState) ? '在线' : '断开'} ${formatDurationCompact(connDuration)}`
                            : '—'}
                        </span>
                      </td>
                      <td className="align-right">
                        <div className="row-actions">
                          {hasConflict ? (
                            <button
                              type="button"
                              className="btn-compact button button-warning-outline"
                              onClick={() => setDiagnostics({ sourceId: source.id, mode: 'conflicts' })}
                            >
                              冲突
                            </button>
                          ) : null}
                          <NavLink
                            className="btn-compact button button-secondary"
                            to={`/sources?operations=${encodeURIComponent(source.id)}`}
                          >
                            运维
                          </NavLink>
                          <NavLink
                            className={`btn-compact button ${source.badPoints > 0 ? 'button-danger-outline' : 'button-secondary'}`}
                            to={sourcePointsBadUrl}
                          >
                            异常点
                          </NavLink>
                          <NavLink
                            className="btn-compact button button-secondary"
                            to={`/lower-logs?source=${encodeURIComponent(source.id)}`}
                          >
                            日志
                          </NavLink>
                          <NavLink
                            className="btn-compact button button-secondary"
                            to={`/communication?source=${encodeURIComponent(source.id)}`}
                          >
                            通信
                          </NavLink>
                        </div>
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </div>
        )}
      </section>

      {/* Secondary Grid: Online Upstream Sessions + Recent Commands */}
      <div className="overview-secondary-grid">
        <section className="work-panel" aria-label="在线上级 Session">
          <div className="panel-heading">
            <div className="panel-heading-inline">
              <h2>在线上级 Session</h2>
            </div>
            <span className="count-badge">{sessions.length}</span>
          </div>
          {sessionsQuery.isPending ? (
            <LoadingState label="正在读取上级会话…" />
          ) : sessionsQuery.isError ? (
            <ErrorState error={sessionsQuery.error} onRetry={() => void sessionsQuery.refetch()} />
          ) : sessions.length === 0 ? (
            <EmptyState title="暂无在线 Session" />
          ) : (
            <div className="table-scroll-frame">
              <table className="data-table compact-table">
                <thead>
                  <tr>
                    <th>客户端</th>
                    <th>连接 / 订阅</th>
                    <th>路由状态</th>
                    <th>最后活动</th>
                  </tr>
                </thead>
                <tbody>
                  {sessions.map((session) => (
                    <OverviewSessionRow
                      key={session.id}
                      session={session}
                      groups={groups}
                      sourceMap={sourceMap}
                      nowMs={nowMs}
                      onSwitchSession={(group) =>
                        setSwitchState({ groupId: group.id, mode: 'session', sessionId: session.id })
                      }
                    />
                  ))}
                </tbody>
              </table>
            </div>
          )}
        </section>

        <section className="work-panel" aria-label="最近命令">
          <div className="panel-heading">
            <div className="panel-heading-inline">
              <h2>最近命令</h2>
              {recentCommands.length > 0 ? (
                <span className="overview-panel-meta">最近 {Math.min(recentCommands.length, 6)} 条</span>
              ) : null}
            </div>
            <NavLink to="/commands">
              查看记录 <ArrowRight size={15} aria-hidden="true" />
            </NavLink>
          </div>
          {commandsQuery.isLoading ? (
            <LoadingState label="正在加载命令…" />
          ) : commandsQuery.isError ? (
            <ErrorState error={commandsQuery.error} onRetry={() => void commandsQuery.refetch()} />
          ) : recentCommands.length === 0 ? (
            <EmptyState title="暂无命令记录" />
          ) : (
            <div className="command-timeline">
              <div className="command-timeline-head" aria-hidden="true">
                <span />
                <span>时间</span>
                <span>串口</span>
                <span>来源</span>
                <span>结果</span>
                <span className="align-right">耗时</span>
              </div>
              {recentCommands.slice(0, 6).map((command) => {
                // Same reading as the command records page: queued or waiting is not success.
                const result = command.result.toLowerCase();
                const tone = command.error
                  ? 'bad'
                  : result === 'received' || result.includes('succeed') || result.includes('success')
                    ? 'good'
                    : result === 'queued' || result === 'waiting'
                      ? 'warning'
                      : 'bad';
                const cmdParams = new URLSearchParams();
                if (command.groupId) cmdParams.set('group', command.groupId);
                if (command.sourceId) cmdParams.set('source', command.sourceId);
                return (
                  <NavLink key={command.id} className="command-line" to={`/commands?${cmdParams.toString()}`}>
                    <span className={`timeline-dot${tone === 'good' ? '' : ` timeline-dot-${tone}`}`} aria-hidden="true" />
                    <time>{formatRelativeTime(command.createdAt, nowMs)}</time>
                    <strong className="mono">{command.port}</strong>
                    <span className="mono">{command.sourceId}</span>
                    <b className={`text-${tone}`}>
                      {command.error ? '失败' : command.result ? stateLabel(command.result) : '完成'}
                    </b>
                    <em className="mono align-right">{command.durationMs === undefined ? '—' : `${command.durationMs} ms`}</em>
                  </NavLink>
                );
              })}
            </div>
          )}
        </section>
      </div>

      {selectedGroup ? (
        <GroupDetailDrawer
          key={selectedGroup.id}
          group={selectedGroup}
          sources={sources}
          sessions={sessions}
          sessionId={sessionId}
          onSessionChange={setSessionId}
          onClose={() => setSelectedGroupId(undefined)}
        />
      ) : null}

      {activeSwitchGroup && switchState ? (
        <SourceSwitchDialog
          open
          mode={switchState.mode}
          group={activeSwitchGroup}
          sources={sources.filter((source) => sourceHasGroup(source, activeSwitchGroup.id))}
          sessions={sessions}
          initialSessionId={switchState.sessionId}
          onClose={() => setSwitchState(undefined)}
          onSuccess={setMessage}
        />
      ) : null}

      <SourceDiagnosticsModal
        source={activeDiagnosticSource}
        mode={activeDiagnosticSource ? diagnostics?.mode : undefined}
        onClose={() => setDiagnostics(undefined)}
        onOpenOperations={(source) => {
          setDiagnostics(undefined);
          navigate(`/sources?operations=${encodeURIComponent(source.id)}`);
        }}
        onViewLogs={(source) => {
          setDiagnostics(undefined);
          navigate(`/lower-logs?source=${encodeURIComponent(source.id)}`);
        }}
        onEditSource={(source) => {
          setDiagnostics(undefined);
          setEditingSourceId(source.id);
        }}
      />

      <SourceFormModal
        open={Boolean(activeEditingSource)}
        source={activeEditingSource}
        groups={groups}
        onClose={() => setEditingSourceId(undefined)}
        onSaved={setMessage}
      />

      <SetupWizard open={setupOpen} onClose={() => setSetupOpen(false)} onComplete={setMessage} />
    </div>
  );
}

function OverviewSessionRow({
  session,
  groups,
  sourceMap,
  nowMs,
  onSwitchSession,
}: {
  session: UaSession;
  groups: Group[];
  sourceMap: Map<string, Source>;
  nowMs: number;
  onSwitchSession: (group: Group) => void;
}) {
  const deviatedGroups = groups.filter((group) => {
    const selectedId = session.selectedSources[group.id] ?? group.defaultSourceId;
    return Boolean(group.defaultSourceId && selectedId !== group.defaultSourceId);
  });
  const targetGroup = deviatedGroups[0] ?? groups[0];

  return (
    <tr>
      <td title={session.clientName}>
        <strong>{shortClientName(session.clientName)}</strong>
        <span className="sub-cell mono-text">
          {session.remoteAddress} · {shortSessionId(session.id)}
        </span>
      </td>
      <td>
        {session.attached !== undefined ? (
          <StatusBadge
            state={session.attached ? 'good' : 'warning'}
            label={session.attached ? '连接正常' : '已断开（会话保留）'}
            compact
          />
        ) : (
          <span className="text-muted">在线</span>
        )}
        {session.subscriptionCount !== undefined || session.monitoredItemCount !== undefined ? (
          <span className="sub-cell">
            {formatNumber(session.subscriptionCount ?? 0)} 订阅 · {formatNumber(session.monitoredItemCount ?? 0)} 监控项
          </span>
        ) : null}
      </td>
      <td>
        {deviatedGroups.length > 0 ? (
          <div className="row-actions">
            <span className="route-deviation">
              偏离默认源（{deviatedGroups.length}）
            </span>
            {targetGroup ? (
              <button
                type="button"
                className="btn-compact button button-outline"
                disabled={targetGroup.pendingCommandCount > 0}
                title={
                  targetGroup.pendingCommandCount > 0
                    ? '存在执行中命令，暂不可切源'
                    : `为该会话切换“${targetGroup.name || targetGroup.id}”来源`
                }
                onClick={() => onSwitchSession(targetGroup)}
              >
                切源
              </button>
            ) : null}
          </div>
        ) : groups.length > 0 ? (
          <div>
            <span className="text-good">与默认一致</span>
            {targetGroup ? (
              <span className="sub-cell">
                {sourceMap.get(session.selectedSources[targetGroup.id] ?? targetGroup.defaultSourceId)?.name
                  || session.selectedSources[targetGroup.id]
                  || targetGroup.defaultSourceId
                  || '未选源'}
              </span>
            ) : null}
          </div>
        ) : (
          <span className="text-muted">—</span>
        )}
      </td>
      <td>{formatRelativeTime(session.lastSeenAt, nowMs)}</td>
    </tr>
  );
}
