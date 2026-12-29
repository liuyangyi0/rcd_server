import { lazy, Suspense, useEffect, useMemo, useRef, useState } from 'react';
import { Network, Pencil, Plus, RefreshCw, ScanSearch, TestTube2, Trash2, Wrench } from 'lucide-react';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { Link, useNavigate, useSearchParams } from 'react-router-dom';
import { api, apiErrorMessage } from '../api/client';
import { queryKeys, useGroups, useSources } from '../api/queries';
import type { Source } from '../api/types';
import { DeleteConfirmModal } from '../features/config/DeleteConfirmModal';
import { GroupFormModal } from '../features/config/GroupFormModal';
import { SetupWizard } from '../features/config/SetupWizard';
import { SourceFormModal } from '../features/config/SourceFormModal';
import { SourceDiagnosticsModal } from '../features/config/SourceDiagnosticsModal';
import { isSourceFleetManaged, useFleetStatus } from '../features/operations/FleetStatus';
import type { OperationTab } from '../features/operations/SourceOperationsDrawer';
import { ConfirmModal } from '../components/ConfirmModal';
import { CopyTextButton } from '../components/CopyTextButton';
import { FilterBar } from '../components/FilterBar';
import { EmptyState, ErrorState, LoadingState } from '../components/PageState';
import { PageHeader } from '../components/PageHeader';
import { StatusBadge } from '../components/StatusBadge';
import { useRelativeTick } from '../hooks/useRelativeTick';
import { formatNumber, formatRelativeTime } from '../lib/format';
import { stateLabel } from '../lib/labels';
import { sourceHealth } from '../lib/status';
import { sourceGroupIds, sourceHasGroup } from '../lib/sourceGroups';
import '../features/config/SourcesLayout.css';

const SourceTopologyDrawer = lazy(() => import('../features/config/SourceTopologyDrawer'));
const SourceOperationsDrawer = lazy(() => import('../features/operations/SourceOperationsDrawer'));

const VALID_OPERATION_TABS: readonly OperationTab[] = ['acquisition', 'configuration', 'logs', 'process'];
const operationKeys = ['operations', 'tab', 'source_revision', 'config_revision'];

function parseOperationTab(value: string | null): OperationTab | undefined {
  if (!value) return undefined;
  return VALID_OPERATION_TABS.includes(value as OperationTab) ? (value as OperationTab) : undefined;
}

function isPinnedProcessParams(params: URLSearchParams): boolean {
  return params.has('config_revision') || params.has('source_revision');
}

function operationsAddress(params: URLSearchParams) {
  return JSON.stringify([
    params.getAll('operations'),
    params.getAll('source_revision'),
    params.getAll('config_revision'),
    isPinnedProcessParams(params) ? params.getAll('tab') : [],
  ]);
}

export default function SourcesPage() {
  useRelativeTick();
  const navigate = useNavigate();
  const [urlParams, setUrlParams] = useSearchParams();
  const client = useQueryClient();
  const groupsQuery = useGroups();
  const sourcesQuery = useSources();
  const fleetQuery = useFleetStatus();
  const groups = groupsQuery.data ?? [];
  const sources = sourcesQuery.data ?? [];
  const [query, setQuery] = useState('');
  const [groupId, setGroupId] = useState('');
  const [editingTarget, setEditingTarget] = useState<{ mode: 'new' } | { mode: 'edit'; source: Source }>();
  const [creatingGroup, setCreatingGroup] = useState(false);
  const [setupOpen, setSetupOpen] = useState(false);
  const [deletingId, setDeletingId] = useState('');
  const [reconnectingId, setReconnectingId] = useState('');
  const [topologySourceId, setTopologySourceId] = useState('');
  const [operationsSelection, setOperationsSelection] = useState<{
    source: Source;
    deleted: boolean;
    address: string;
    loggingRevision?: string;
    initialTab?: OperationTab;
  }>();
  const dismissedOperationsId = useRef('');
  const [diagnostics, setDiagnostics] = useState<{ sourceId: string; mode: 'probe' | 'conflicts' }>();
  const [message, setMessage] = useState('');

  const address = operationsAddress(urlParams);
  // Navigation must lock the old target during render, before any action can
  // be confirmed. Keep the dirty editor until its owner closes it explicitly.
  const addressChanged = Boolean(operationsSelection && operationsSelection.address !== address);
  const requested = urlParams.get('operations');
  const requestedSource = sources.find((source) => source.id === requested);
  const rawTab = urlParams.get('tab');
  const requestedTab = parseOperationTab(rawTab);
  const pinnedProcessLink = isPinnedProcessParams(urlParams);
  const loggingRevision = urlParams.get('config_revision') ?? '';
  const invalidTab = urlParams.has('tab') && (urlParams.getAll('tab').length !== 1 || !requestedTab);
  // A log-level shortcut pins both the physical source and config.toml.
  // Regular ?operations=...&tab=... links honor the requested tab while
  // old ?operations=... links retain their default tab and draft restoration.
  const invalidLink = !requested || !requestedSource || urlParams.getAll('operations').length !== 1 || invalidTab ||
    (pinnedProcessLink && (rawTab !== 'process' || urlParams.getAll('tab').length !== 1 ||
      urlParams.getAll('source_revision').length !== 1 || urlParams.get('source_revision') !== String(requestedSource.revision) ||
      urlParams.getAll('config_revision').length !== 1 || !/^[a-zA-Z0-9._:-]{1,256}$/.test(loggingRevision)));
  const checkingSource = sourcesQuery.isFetching || sourcesQuery.isError;
  useEffect(() => {
    if (!requested) {
      dismissedOperationsId.current = '';
      return;
    }
    if (requested === dismissedOperationsId.current || operationsSelection || invalidLink || !requestedSource) return;
    if (pinnedProcessLink && checkingSource) return;
    setOperationsSelection({
      source: requestedSource,
      deleted: false,
      address,
      loggingRevision: pinnedProcessLink ? loggingRevision : undefined,
      initialTab: pinnedProcessLink ? 'process' : requestedTab,
    });
  }, [address, requested, requestedSource, operationsSelection, invalidLink, pinnedProcessLink, loggingRevision, requestedTab, checkingSource]);

  const requestedEdit = urlParams.get('edit');
  useEffect(() => {
    if (!requestedEdit) return;
    const target = sources.find((item) => item.id === requestedEdit);
    if (!target) return;
    setEditingTarget({ mode: 'edit', source: target });
    const next = new URLSearchParams(urlParams);
    next.delete('edit');
    setUrlParams(next, { replace: true });
  }, [requestedEdit, sources, urlParams, setUrlParams]);

  const clearOperationsLink = () => {
    const next = new URLSearchParams(urlParams);
    for (const key of operationKeys) next.delete(key);
    return next;
  };

  const openOperations = (source: Source, tab?: OperationTab) => {
    if (operationsSelection) return;
    dismissedOperationsId.current = '';
    setTopologySourceId('');
    const next = clearOperationsLink();
    next.set('operations', source.id);
    if (tab) next.set('tab', tab);
    setOperationsSelection({ source, deleted: false, address: operationsAddress(next), initialTab: tab });
    setUrlParams(next, { replace: true });
  };
  const closeOperations = () => {
    dismissedOperationsId.current = addressChanged ? '' : requested ?? '';
    setOperationsSelection(undefined);
    if (!addressChanged) setUrlParams(clearOperationsLink(), { replace: true });
  };

  const filteredSources = useMemo(() => {
    const needle = query.trim().toLowerCase();
    return sources.filter((source) => (!groupId || sourceHasGroup(source, groupId)) && (!needle || `${source.id} ${source.name} ${source.endpoint} ${sourceGroupIds(source).join(' ')}`.toLowerCase().includes(needle)));
  }, [groupId, query, sources]);

  const summary = useMemo(() => {
    let totalMonitored = 0;
    let onlineGood = 0;
    let connecting = 0;
    let disabled = 0;
    let abnormalOrConflict = 0;
    let conflictSources = 0;
    let qualityKnownCount = 0;
    let knownGoodPoints = 0;
    let knownBadPoints = 0;
    let unknownQualityEnabled = 0;
    let fleetManagedCount = 0;
    for (const source of sources) {
      totalMonitored += source.monitoredCount || 0;
      if (isSourceFleetManaged(fleetQuery.data, source.id)) fleetManagedCount += 1;
      if (source.qualityKnown) {
        qualityKnownCount += 1;
        knownGoodPoints += source.goodPoints || 0;
        knownBadPoints += source.badPoints || 0;
      } else if (source.enabled) {
        unknownQualityEnabled += 1;
      }
      if (!source.enabled) {
        disabled += 1;
        continue;
      }
      const h = sourceHealth(source);
      const hasConflict = source.catalogState.toLowerCase().includes('conflict')
        || source.catalogState.toLowerCase().includes('error')
        || (source.catalogConflicts?.length ?? 0) > 0;
      if (hasConflict) conflictSources += 1;
      if (h === 'bad' || hasConflict) {
        abnormalOrConflict += 1;
      } else if (h === 'warning') {
        connecting += 1;
      } else {
        onlineGood += 1;
      }
    }
    return {
      totalMonitored,
      onlineGood,
      connecting,
      disabled,
      abnormalOrConflict,
      conflictSources,
      qualityKnownCount,
      knownGoodPoints,
      knownBadPoints,
      unknownQualityEnabled,
      fleetManagedCount,
    };
  }, [fleetQuery.data, sources]);
  const showFleetSummary = Boolean(fleetQuery.data?.enabled || fleetQuery.error);

  const removeMutation = useMutation({
    mutationFn: (source: Source) => api.deleteSource(source.id, source.revision),
    onSuccess: async (_, source) => {
      await Promise.all([
        client.invalidateQueries({ queryKey: queryKeys.allSources }),
        client.invalidateQueries({ queryKey: queryKeys.groups }),
        client.invalidateQueries({ queryKey: queryKeys.overview }),
        client.invalidateQueries({ queryKey: queryKeys.allTopologies }),
      ]);
      setMessage(`下级来源 ${source.id} 已删除；已有节点将在当前进程内标记 BadOutOfService`);
      setDeletingId('');
    },
  });

  const restartMutation = useMutation({
    mutationFn: (source: Source) => api.restartSource(source.id, source.revision, true),
    onSuccess: async (_, variables) => {
      await Promise.all([
        client.invalidateQueries({ queryKey: queryKeys.allSources }),
        client.invalidateQueries({ queryKey: queryKeys.groups }),
        client.invalidateQueries({ queryKey: queryKeys.overview }),
        client.invalidateQueries({ queryKey: queryKeys.allSourceEvents }),
        client.invalidateQueries({ queryKey: queryKeys.allManagementAudit }),
        client.invalidateQueries({ queryKey: queryKeys.sourceTopology(variables.id) }),
      ]);
      setMessage(`${variables.id} 已开始重新连接并发现点位目录`);
      setReconnectingId('');
    },
    onError: () => {
      setReconnectingId('');
    },
  });

  const requestReconnect = (source: Source) => {
    if (!source.enabled) return;
    restartMutation.reset();
    setReconnectingId(source.id);
  };

  const loading = groupsQuery.isLoading || sourcesQuery.isLoading;
  const error = groupsQuery.error ?? sourcesQuery.error;
  const editingSource = editingTarget?.mode === 'edit'
    ? (sources.find((source) => source.id === editingTarget.source.id) ?? editingTarget.source)
    : undefined;
  const deleting = deletingId ? sources.find((source) => source.id === deletingId) : undefined;
  const reconnecting = reconnectingId ? sources.find((source) => source.id === reconnectingId) : undefined;
  const diagnosticsSource = diagnostics ? sources.find((source) => source.id === diagnostics.sourceId) : undefined;
  const topologySource = sources.find((source) => source.id === topologySourceId);
  const currentOperationsSource = operationsSelection ? sources.find((source) => source.id === operationsSelection.source.id) : undefined;
  const operationsSourceMissing = Boolean(operationsSelection && sourcesQuery.data && !currentOperationsSource);
  // Keep the opened snapshot and dirty editor mounted after deletion. Once
  // observed, deletion is terminal for this panel, even if the ID is reused.
  // Adjust only this component's state, before rendering its children, so no
  // transient render can unlock writes against a newly created source.
  if (operationsSelection && operationsSourceMissing && !operationsSelection.deleted) setOperationsSelection({ ...operationsSelection, deleted: true });
  const operationsSourceDeleted = operationsSourceMissing || Boolean(operationsSelection?.deleted);
  const operationsSource = operationsSourceDeleted ? operationsSelection?.source : currentOperationsSource ?? operationsSelection?.source;
  const activeOperationsTab = operationsSelection
    ? (!addressChanged && !invalidLink && requested === operationsSelection.source.id
      ? (pinnedProcessLink ? 'process' : (requestedTab ?? operationsSelection.initialTab))
      : operationsSelection.initialTab)
    : undefined;

  return (
    <div className="page">
      <PageHeader
        title="下级来源"
        code="SOURCES"
        description="一条下级来源连接可提供多个逻辑设备组。先发现串口 / 设备，再配置设备映射。"
        actions={groups.length === 0 ? (
          <>
            <button className="button button-secondary" type="button" onClick={() => setCreatingGroup(true)}>新建分组</button>
            {sources.length === 0 ? (
              <button className="button button-primary" type="button" onClick={() => setSetupOpen(true)}><Plus aria-hidden="true" size={16} />首次配置向导</button>
            ) : (
              <button className="button button-primary" type="button" disabled title="请先创建逻辑设备组"><Plus aria-hidden="true" size={16} />添加下级来源</button>
            )}
          </>
        ) : (
          <button className="button button-primary" type="button" onClick={() => setEditingTarget({ mode: 'new' })}><Plus aria-hidden="true" size={16} />添加下级来源</button>
        )}
      />

      {!loading && !error && (sources.length > 0 || showFleetSummary) ? (
        <section className={`sources-summary-strip${showFleetSummary ? ' has-fleet' : ''}`} aria-label="下级来源态势">
          <div className="sources-summary-cell">
            <span>来源总数</span>
            <strong className="mono">{formatNumber(sources.length)}</strong>
            <small>监控变量 <span className="mono">{formatNumber(summary.totalMonitored)}</span></small>
          </div>
          <div className="sources-summary-cell" data-tone={summary.knownBadPoints > 0 ? 'warning' : undefined}>
            <span>在线正常</span>
            <strong className={`mono${summary.onlineGood > 0 ? ' text-good' : ''}`}>{formatNumber(summary.onlineGood)}</strong>
            <small>
              {summary.qualityKnownCount > 0 ? (
                <>
                  已知质量 <span className="text-good mono">Good {formatNumber(summary.knownGoodPoints)}</span>
                  {' / '}
                  <span className={`mono${summary.knownBadPoints > 0 ? ' text-bad' : ''}`}>Bad {formatNumber(summary.knownBadPoints)}</span>
                </>
              ) : summary.unknownQualityEnabled > 0 ? (
                `质量未提供 ${formatNumber(summary.unknownQualityEnabled)} 台`
              ) : (
                '暂无质量采样'
              )}
            </small>
          </div>
          <div className="sources-summary-cell" data-tone={summary.connecting > 0 ? 'warning' : undefined}>
            <span>连接中 / 已停用</span>
            <strong className="sources-summary-split mono">连接中 {formatNumber(summary.connecting)} · 已停用 {formatNumber(summary.disabled)}</strong>
            <small>
              {summary.qualityKnownCount > 0 && summary.unknownQualityEnabled > 0
                ? `质量未提供 ${formatNumber(summary.unknownQualityEnabled)} 台`
                : summary.connecting > 0
                  ? '正在建立链路或目录'
                  : summary.disabled > 0
                    ? '已停用来源不计入故障'
                    : '无待连或停用来源'}
            </small>
          </div>
          <div className="sources-summary-cell" data-tone={summary.abnormalOrConflict > 0 ? 'bad' : undefined}>
            <span>异常 / 目录冲突</span>
            <strong className={`mono${summary.abnormalOrConflict > 0 ? ' text-bad' : ''}`}>{formatNumber(summary.abnormalOrConflict)}</strong>
            <small>
              {summary.conflictSources > 0
                ? `含目录冲突 ${formatNumber(summary.conflictSources)} 台`
                : summary.abnormalOrConflict > 0
                  ? '链路异常，需检查运维或日志'
                  : '链路与目录均无冲突'}
            </small>
          </div>
          {showFleetSummary ? (
            <div className="sources-summary-cell" data-tone={fleetQuery.error || fleetQuery.data?.error ? 'warning' : undefined}>
              <span>统一台账</span>
              {fleetQuery.error ? (
                <>
                  <strong className="text-warning">同步失败</strong>
                  <small>仅台账同步失败（不影响 OPC）</small>
                </>
              ) : (
                <>
                  <strong className={fleetQuery.data?.error ? 'text-warning' : ''}>{fleetQuery.data?.error ? '缓存模式' : '已接入'}</strong>
                  <small>{fleetQuery.data?.error ? '仅台账同步失败（不影响 OPC）' : `纳管 ${formatNumber(summary.fleetManagedCount)} 台来源`}</small>
                </>
              )}
            </div>
          ) : null}
        </section>
      ) : null}

      <FilterBar
        searchValue={query}
        onSearchChange={setQuery}
        searchPlaceholder="搜索名称、Source ID、Endpoint 或分组"
        searchAriaLabel="搜索下级来源"
        enableSlashShortcut
        actions={<button className="button button-secondary" type="button" onClick={() => void Promise.all([groupsQuery.refetch(), sourcesQuery.refetch()])}><RefreshCw aria-hidden="true" size={16} />刷新</button>}
      >
        <label className="field inline-field"><span>分组</span><select value={groupId} onChange={(event) => setGroupId(event.target.value)}><option value="">全部分组</option>{groups.map((group) => <option key={group.id} value={group.id}>{group.name || group.id}</option>)}</select></label>
      </FilterBar>
      {(requested || pinnedProcessLink) && !operationsSelection && !checkingSource && invalidLink ? (
        <div className="top-error" role="alert">
          运维链接已失效。来源不存在、版本已变化或参数不完整，请回到原页面重新核对。
        </div>
      ) : null}
      {message ? <div className="success-banner" role="status">{message}<button type="button" onClick={() => setMessage('')}>关闭</button></div> : null}
      {restartMutation.error ? <div className="top-error" role="alert">{apiErrorMessage(restartMutation.error)}</div> : null}

      <section className="table-panel content-panel">
        <div className="panel-heading">
          <div className="sources-panel-title">
            <h2>下级来源列表</h2>
            <span className="count-badge">{formatNumber(filteredSources.length)}</span>
          </div>
          <span className="sources-panel-meta">
            {filteredSources.length !== sources.length
              ? `已筛选 ${formatNumber(filteredSources.length)} / ${formatNumber(sources.length)} 台`
              : '物理连接与目录状态（非 Session 选源）'}
          </span>
        </div>
        {loading ? <LoadingState /> : error ? <ErrorState error={error} onRetry={() => void Promise.all([groupsQuery.refetch(), sourcesQuery.refetch()])} /> : sources.length === 0 ? (
          <EmptyState
            title="尚未配置下级来源"
            description={groups.length === 0 ? '尚未创建逻辑设备组。可使用首次配置向导一次创建分组与下级来源，或先新建分组。' : '添加来源后，管理程序将自动执行连接与点位目录发现。'}
            action={groups.length > 0 ? (
              <button className="button button-primary" type="button" onClick={() => setEditingTarget({ mode: 'new' })}><Plus aria-hidden="true" size={16} />添加下级来源</button>
            ) : (
              <div className="empty-state-actions">
                <button className="button button-primary" type="button" onClick={() => setSetupOpen(true)}><Plus aria-hidden="true" size={16} />首次配置向导</button>
                <button className="button button-secondary" type="button" onClick={() => setCreatingGroup(true)}>新建分组</button>
              </div>
            )}
          />
        ) : filteredSources.length === 0 ? <EmptyState title="没有匹配的来源" description="请调整筛选条件。" /> : (
          <div className="table-scroll table-scroll-frame sources-table-frame">
            <table className="data-table responsive-table source-table source-table-compact">
              <thead><tr><th>来源名称 / Endpoint</th><th>归属 / 组</th><th>连接链路</th><th>目录 / 质量</th><th>最近活动</th><th className="align-right">操作</th></tr></thead>
              <tbody>{filteredSources.map((source) => {
                const health = sourceHealth(source);
                const catalogBad = source.catalogState.toLowerCase().includes('conflict') || source.catalogState.toLowerCase().includes('error');
                const conflictCount = source.catalogConflicts?.length ?? 0;
                const conflictTitle = source.catalogConflicts?.map((conflict) => `${conflict.kind} · ${conflict.identifier} · ${conflict.sourceIds.join(', ')} · ${conflict.message}`).join('\n');
                const rowFleetManaged = isSourceFleetManaged(fleetQuery.data, source.id);
                const rowTone = catalogBad || conflictCount > 0 ? 'bad' : health;
                return (
                  <tr key={source.id} className={`health-row health-row-${rowTone}`}>
                    <td data-label="来源名称 / Endpoint">
                      <div className="source-name-row">
                        <strong>{source.name || source.id}</strong>
                        {source.name && source.name !== source.id ? <span className="source-id-chip mono">{source.id}</span> : null}
                        {rowFleetManaged ? <span className="pill-badge pill-blue">台账</span> : null}
                      </div>
                      <span className="source-endpoint-line">
                        <code className="mono source-endpoint-text" title={source.endpoint}>{source.endpoint}</code>
                        <CopyTextButton value={source.endpoint} label="复制地址" />
                      </span>
                      {source.lastError ? <span className="sub-cell text-bad" title={conflictTitle}>{source.lastError}</span> : null}
                    </td>
                    <td data-label="归属 / 组">
                      <span className="mono source-group-primary" title={`默认归属组：${source.groupId}`}>{source.groupId}</span>
                      {source.groupBindings?.length ? <span className="sub-cell" title={sourceGroupIds(source).join('、')}>{source.groupBindings.length} 台 · {sourceGroupIds(source).length} 组</span> : <span className="sub-cell">默认归属组</span>}
                    </td>
                    <td data-label="连接链路">
                      <div className="source-link-head">
                        <StatusBadge state={health} label={!source.enabled ? '已停用' : health === 'good' ? '正常' : health === 'warning' ? '连接中' : '异常'} compact />
                        <span className="source-monitored-count mono">{formatNumber(source.monitoredCount)} 监控</span>
                      </div>
                      <div
                        className="source-link-pipeline"
                        title={`连接 ${stateLabel(source.connectionState)} · 会话 ${stateLabel(source.sessionState)} · 订阅 ${stateLabel(source.subscriptionState)}`}
                      >
                        <span>连:<b>{stateLabel(source.connectionState)}</b></span>
                        <span className="pipeline-sep" aria-hidden="true">·</span>
                        <span>会:<b>{stateLabel(source.sessionState)}</b></span>
                        <span className="pipeline-sep" aria-hidden="true">·</span>
                        <span>订:<b>{stateLabel(source.subscriptionState)}</b></span>
                      </div>
                    </td>
                    <td data-label="目录 / 质量" className="source-col-nowrap">
                      {catalogBad || conflictCount > 0 ? (
                        <button className="table-link text-bad" type="button" onClick={() => setDiagnostics({ sourceId: source.id, mode: 'conflicts' })}>
                          <StatusBadge state="bad" label={conflictCount > 0 ? `${stateLabel(source.catalogState)} · ${conflictCount} 项` : `${stateLabel(source.catalogState)} · 查看详情`} compact />
                        </button>
                      ) : (
                        <StatusBadge state={source.catalogState.toLowerCase().includes('ready') ? 'good' : 'warning'} label={stateLabel(source.catalogState)} compact />
                      )}
                      {source.qualityKnown ? (
                        <span className={`sub-cell mono ${source.badPoints ? 'text-bad' : 'text-good'}`}>{formatNumber(source.goodPoints)} / {formatNumber(source.totalPoints)}</span>
                      ) : (
                        <span className="sub-cell"><span className="mono">{formatNumber(source.totalPoints)}</span> 点 · 质量未提供</span>
                      )}
                    </td>
                    <td data-label="最近活动" className="source-col-nowrap">
                      <span className="source-activity-primary">数据 <span className="mono">{formatRelativeTime(source.lastDataAt)}</span> · 探针 <span className="mono">{formatRelativeTime(source.lastProbeAt)}</span></span>
                      <span className="sub-cell source-reconnect-line">本次重连 {formatNumber(source.reconnectCount)} 次</span>
                    </td>
                    <td data-label="操作" className="align-right">
                      <div className="source-actions-cell">
                        <div className="row-actions">
                          <button className="button button-small button-outline btn-compact" type="button" aria-label={`运维 ${source.id}`} title="管理此下级的物理采集、配置文件和日志，不是 Session 选源" onClick={() => openOperations(source)}><Wrench aria-hidden="true" size={14} />运维</button>
                          <button className="button button-small button-outline btn-compact" type="button" aria-label={`串口 / 设备映射 ${source.id}`} title="配置此下级的串口与设备逻辑组映射" onClick={() => setTopologySourceId(source.id)}><Network aria-hidden="true" size={14} />映射</button>
                          <button className="button button-small button-outline btn-compact" type="button" aria-label={`测试连接 ${source.id}`} title="独立连接测试，不影响在线连接" onClick={() => setDiagnostics({ sourceId: source.id, mode: 'probe' })}><TestTube2 aria-hidden="true" size={14} />测试</button>
                          <button
                            className="button button-small button-secondary btn-compact"
                            type="button"
                            disabled={restartMutation.isPending || !source.enabled}
                            aria-label={`重新连接并发现目录 ${source.id}`}
                            title={!source.enabled ? '已停用的来源无法重连，请先编辑并启用该来源' : '断开并重建在线 OPC 连接，重新读取 NamespaceArray、浏览点位目录并重建订阅'}
                            onClick={() => requestReconnect(source)}
                          >
                            <ScanSearch aria-hidden="true" size={14} />重连
                          </button>
                        </div>
                        <div className="source-actions-footer">
                          <div className="source-quick-links">
                            <Link className="table-link" to={`/lower-logs?source=${encodeURIComponent(source.id)}`}>下级日志</Link>
                            {source.enabled ? <Link className="table-link" to={`/communication?source=${encodeURIComponent(source.id)}`}>串口通信</Link> : null}
                          </div>
                          <button className="icon-button icon-action-btn" type="button" aria-label={`编辑 ${source.id}`} title="编辑" onClick={() => setEditingTarget({ mode: 'edit', source })}><Pencil aria-hidden="true" size={15} /></button>
                          <button className="icon-button icon-action-btn danger-icon" type="button" aria-label={`删除 ${source.id}`} title="删除" onClick={() => { removeMutation.reset(); setDeletingId(source.id); }}><Trash2 aria-hidden="true" size={15} /></button>
                        </div>
                      </div>
                    </td>
                  </tr>
                );
              })}</tbody>
            </table>
          </div>
        )}
      </section>

      <SourceFormModal
        open={Boolean(editingTarget)}
        source={editingSource}
        groups={groups}
        fleetManaged={editingSource ? isSourceFleetManaged(fleetQuery.data, editingSource.id) : false}
        onClose={() => setEditingTarget(undefined)}
        onSaved={setMessage}
      />
      <GroupFormModal open={creatingGroup} onClose={() => setCreatingGroup(false)} onSaved={setMessage} />
      <SetupWizard open={setupOpen} onClose={() => setSetupOpen(false)} onComplete={setMessage} />
      <SourceDiagnosticsModal
        source={diagnosticsSource}
        mode={diagnosticsSource ? diagnostics?.mode : undefined}
        onClose={() => setDiagnostics(undefined)}
        onOpenOperations={(targetSource) => { setDiagnostics(undefined); openOperations(targetSource); }}
        onViewLogs={(targetSource) => { setDiagnostics(undefined); navigate(`/lower-logs?source=${encodeURIComponent(targetSource.id)}`); }}
        onEditSource={(targetSource) => { setDiagnostics(undefined); setEditingTarget({ mode: 'edit', source: targetSource }); }}
      />
      {topologySource ? <Suspense fallback={<LoadingState label="正在加载设备映射…" />}><SourceTopologyDrawer key={topologySource.id} source={topologySource} groups={groups} onClose={() => setTopologySourceId('')} onSaved={setMessage} /></Suspense> : null}
      {operationsSource ? (
        <Suspense fallback={<LoadingState label="正在加载下级运维…" />}>
          <SourceOperationsDrawer
            key={operationsSource.id}
            source={operationsSource}
            openedSource={operationsSelection?.source}
            addressChanged={addressChanged}
            sourceDeleted={operationsSourceDeleted}
            loggingRevision={operationsSelection?.loggingRevision}
            initialTab={activeOperationsTab}
            onClose={closeOperations}
          />
        </Suspense>
      ) : null}
      <ConfirmModal
        open={Boolean(reconnecting && reconnecting.enabled)}
        title={`确认重连并发现点位目录 · ${reconnecting?.name || reconnecting?.id || ''}`}
        description={
          <>
            将断开并重新建立下级来源 <strong>{reconnecting?.id}</strong> 的在线 OPC 连接，重新读取 NamespaceArray、浏览点位目录并重建订阅。重连期间该来源的实时订阅与发现过程将短暂中断，但不会修改已有 Session 的选源配置。
          </>
        }
        confirmLabel="确认重连"
        cancelLabel="取消"
        tone="warning"
        busy={restartMutation.isPending}
        onCancel={() => { if (!restartMutation.isPending) setReconnectingId(''); }}
        onConfirm={() => { if (reconnecting && reconnecting.enabled) restartMutation.mutate(reconnecting); }}
      />
      <DeleteConfirmModal open={Boolean(deleting)} title="删除下级来源" subject={deleting?.id ?? ''} pending={removeMutation.isPending} error={removeMutation.error ? apiErrorMessage(removeMutation.error) : undefined} onClose={() => setDeletingId('')} onConfirm={() => deleting && removeMutation.mutate(deleting)} />
    </div>
  );
}
