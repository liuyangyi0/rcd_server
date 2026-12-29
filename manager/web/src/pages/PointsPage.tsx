import { useEffect, useMemo, useRef, useState } from 'react';
import { AlertCircle, ChevronDown, ChevronUp, Download, RefreshCw, SlidersHorizontal } from 'lucide-react';
import { useSearchParams } from 'react-router-dom';
import { apiErrorMessage, downloadFromApi, queryString } from '../api/client';
import { useGroups, usePointComparison, usePoints, useSessions, useSources, useSourceTopology } from '../api/queries';
import type { HealthState, ListParams, Point } from '../api/types';
import { CopyTextButton } from '../components/CopyTextButton';
import { FilterBar } from '../components/FilterBar';
import { EmptyState, ErrorState, LoadingState } from '../components/PageState';
import { PageHeader } from '../components/PageHeader';
import { Pagination, readPageSize } from '../components/Pagination';
import { StatusBadge } from '../components/StatusBadge';
import { useRelativeTick } from '../hooks/useRelativeTick';
import { displayValue, formatDateTime, formatNumber, formatRelativeTime, shortClientName, shortSessionId } from '../lib/format';
import { statusCodeHex, statusCodeLabel } from '../lib/labels';
import { isBadStatus, isGoodStatus } from '../lib/status';
import { sourceHasGroup } from '../lib/sourceGroups';
import './PointsPage.css';

function normalizeQualityParam(value: string | null): string {
  const normalized = (value ?? '').trim().toLowerCase();
  if (normalized === 'good') return 'Good';
  if (normalized === 'bad') return 'Bad';
  return value ?? '';
}

function pointStatusTone(code: string): HealthState {
  if (isGoodStatus(code)) return 'good';
  const normalized = code.trim().toLowerCase();
  if (
    normalized.startsWith('uncertain')
    || (/^0x[0-9a-f]{8}$/.test(normalized) && ((Number.parseInt(normalized.slice(2), 16) & 0xc0000000) >>> 0) === 0x40000000)
  ) {
    return 'warning';
  }
  if (isBadStatus(code)) return 'bad';
  return 'unknown';
}

function pointStatusClass(code: string): string {
  const tone = pointStatusTone(code);
  if (tone === 'good') return 'text-good';
  if (tone === 'warning') return 'text-warning';
  if (tone === 'bad') return 'text-bad';
  return 'text-muted';
}

function splitStatusDisplay(code: string): { badgeText: string; asciiCode: string } {
  const trimmed = code.trim();
  const fullLabel = statusCodeLabel(trimmed);
  const tone = pointStatusTone(trimmed);

  if (/^0x[0-9a-f]{8}$/i.test(trimmed)) {
    const parsed = Number.parseInt(trimmed.slice(2), 16) >>> 0;
    const hex = statusCodeHex(parsed);
    const shortChinese = fullLabel.split('（')[0] || (tone === 'good' ? '正常' : tone === 'warning' ? '质量不确定' : '异常');
    const overflow = (parsed & 0x80) !== 0;
    const symMatch = /（([A-Za-z][A-Za-z0-9_]*)/.exec(fullLabel);
    return {
      badgeText: overflow ? `${shortChinese} · 队列溢出` : shortChinese,
      asciiCode: symMatch ? `${symMatch[1]} · ${hex}` : hex,
    };
  }

  const pairMatch = /^(.+?)（([A-Za-z0-9_.:/\s-]+)）$/.exec(fullLabel);
  if (pairMatch) {
    return { badgeText: pairMatch[1], asciiCode: pairMatch[2] };
  }

  if (/^[\x20-\x7e]+$/.test(trimmed)) {
    const badgeText = tone === 'good' ? '正常' : tone === 'warning' ? '质量不确定' : tone === 'bad' ? '异常' : '未知';
    return { badgeText, asciiCode: trimmed };
  }

  return { badgeText: fullLabel || '未知', asciiCode: '' };
}

function formatCompactTime(value?: string): string {
  if (!value) return '—';
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return value;
  const now = new Date();
  const pad = (n: number) => String(n).padStart(2, '0');
  const hhmmss = `${pad(date.getHours())}:${pad(date.getMinutes())}:${pad(date.getSeconds())}`;
  const sameDay =
    date.getFullYear() === now.getFullYear()
    && date.getMonth() === now.getMonth()
    && date.getDate() === now.getDate();
  return sameDay ? hhmmss : `${pad(date.getMonth() + 1)}/${pad(date.getDate())} ${hhmmss}`;
}

export default function PointsPage() {
  const [searchParams, setSearchParams] = useSearchParams();
  const PAGE_SIZE = readPageSize(searchParams, 50);
  const [draftQuery, setDraftQuery] = useState(searchParams.get('q') ?? '');
  const groupId = searchParams.get('group') ?? '';
  const query = searchParams.get('q') ?? '';
  const quality = normalizeQualityParam(searchParams.get('quality'));
  const [exporting, setExporting] = useState(false);
  const [exportError, setExportError] = useState('');
  const catalogSourceId = searchParams.get('catalog_source') ?? '';
  const portId = searchParams.get('port') ?? '';
  const deviceId = searchParams.get('device') ?? '';
  const compare = searchParams.get('compare') === '1';
  const explicitView = searchParams.get('view');
  const routeSourceId = searchParams.get('source') ?? '';
  const view = compare ? 'default' : explicitView || (routeSourceId ? 'source' : 'default');
  const sessionId = searchParams.get('session') ?? '';
  const leftSourceId = searchParams.get('left') ?? '';
  const rightSourceId = searchParams.get('right') ?? '';
  const page = Math.max(1, Number(searchParams.get('page') ?? 1) || 1);

  const hasAdvancedFilter = Boolean(catalogSourceId || portId || deviceId || (!compare && view === 'source'));
  const [advancedOpen, setAdvancedOpen] = useState(hasAdvancedFilter);
  useRelativeTick();

  useEffect(() => {
    if (hasAdvancedFilter) setAdvancedOpen(true);
  }, [hasAdvancedFilter]);

  const groupsQuery = useGroups();
  const sourcesQuery = useSources();
  const sessionsQuery = useSessions();
  const topologySourceId = catalogSourceId || (!groupId && view === 'source' ? routeSourceId : '');
  const topologyQuery = useSourceTopology(topologySourceId);
  const ports = topologyQuery.data?.ports ?? [];
  const devices = ports.find((port) => port.portId === portId)?.devices ?? [];
  const groupSources = useMemo(() => (sourcesQuery.data ?? []).filter((source) => !groupId || sourceHasGroup(source, groupId)), [groupId, sourcesQuery.data]);
  const selectedSession = sessionsQuery.data?.find((session) => session.id === sessionId);
  const sessionRequested = !compare && view === 'session' && Boolean(sessionId);
  const sessionEnded = sessionRequested && sessionsQuery.isSuccess && !selectedSession;
  const routeReady = view === 'default' || (view === 'session' && Boolean(selectedSession)) || (view === 'source' && Boolean(routeSourceId));
  const comparisonConfigured = Boolean(groupId && leftSourceId && rightSourceId);

  const effectiveCatalogSourceId = catalogSourceId || (!groupId && view === 'source' ? routeSourceId : '');
  const routeParams: ListParams = {
    page, pageSize: PAGE_SIZE, query, groupId, sourceId: effectiveCatalogSourceId, portId, deviceId, status: quality,
    sessionId: view === 'session' ? sessionId : undefined,
    routeSourceId: view === 'source' ? routeSourceId : undefined,
  };
  const pointsQuery = usePoints(routeParams, !compare && routeReady);
  // Both comparison requests must page over the same union directory. Applying
  // a quality filter independently would produce different node sets and make
  // an existing point look missing on one side.
  const leftParams: ListParams = { page, pageSize: PAGE_SIZE, query, groupId, sourceId: catalogSourceId, portId, deviceId, routeSourceId: leftSourceId };
  const rightParams: ListParams = { page, pageSize: PAGE_SIZE, query, groupId, sourceId: catalogSourceId, portId, deviceId, routeSourceId: rightSourceId };
  const comparisonQuery = usePointComparison(leftParams, rightParams, compare && comparisonConfigured);
  const points = pointsQuery.data?.items ?? [];
  const comparisonData = comparisonQuery.data;
  const comparison = useMemo(() => comparisonData ? joinComparison(comparisonData.left.items, comparisonData.right.items) : [], [comparisonData]);

  // Flash rows ONLY on a Good -> non-Good quality degradation, never on 1Hz normal value updates.
  const previousQualityGood = useRef<Map<string, boolean>>(new Map());
  const [degradedKeys, setDegradedKeys] = useState<Set<string>>(() => new Set());
  useEffect(() => {
    if (compare) {
      previousQualityGood.current.clear();
      return;
    }
    const newlyDegraded: string[] = [];
    const nextMap = new Map<string, boolean>();
    for (const point of points) {
      if (point.nodeClass.toLowerCase() === 'method') continue;
      const key = `${point.groupId}:${point.nodeId}`;
      const goodNow = point.sourcePresent && isGoodStatus(point.statusCode);
      const wasGood = previousQualityGood.current.get(key);
      if (wasGood === true && !goodNow) newlyDegraded.push(key);
      nextMap.set(key, goodNow);
    }
    previousQualityGood.current = nextMap;
    if (newlyDegraded.length === 0) return;
    setDegradedKeys((current) => {
      const merged = new Set(current);
      for (const key of newlyDegraded) merged.add(key);
      return merged;
    });
    const timer = window.setTimeout(() => {
      setDegradedKeys((current) => {
        const next = new Set(current);
        for (const key of newlyDegraded) next.delete(key);
        return next;
      });
    }, 1800);
    return () => window.clearTimeout(timer);
  }, [compare, points]);

  useEffect(() => setDraftQuery(query), [query]);

  const updateParams = (next: Record<string, string | number | undefined>) => {
    const params = new URLSearchParams(searchParams);
    for (const [key, value] of Object.entries(next)) {
      if (value === undefined || value === '' || (key === 'page' && value === 1)) params.delete(key);
      else params.set(key, String(value));
    }
    setSearchParams(params);
  };

  const advancedActiveCount = [catalogSourceId, portId, deviceId, !compare && view === 'source' ? routeSourceId || 'source' : ''].filter(Boolean).length;
  const routePerspective = compare ? 'compare' : view;
  const handlePerspectiveChange = (next: string) => {
    if (next === 'compare') {
      updateParams({ compare: '1', view: '', quality: '', source: '', session: '', page: 1 });
    } else if (next === 'session') {
      updateParams({ compare: '', view: 'session', source: '', left: '', right: '', page: 1 });
    } else if (next === 'source') {
      setAdvancedOpen(true);
      updateParams({ compare: '', view: 'source', session: '', left: '', right: '', page: 1 });
    } else {
      updateParams({ compare: '', view: '', source: '', session: '', left: '', right: '', page: 1 });
    }
  };

  const loading = compare ? comparisonQuery.isPending : pointsQuery.isPending;
  const error = compare ? comparisonQuery.error : pointsQuery.error;
  const activeData = compare ? comparisonData?.left : pointsQuery.data;
  const updatedAt = compare ? comparisonQuery.dataUpdatedAt : pointsQuery.dataUpdatedAt;
  const exportParams = compare ? leftParams : routeParams;
  const subbarCount = (compare || view === 'session' ? 1 : 0) + (advancedOpen ? 1 : 0);
  const scrollFrameClass = `table-scroll table-scroll-frame points-scroll-frame${
    subbarCount === 1 ? ' has-subbar-1' : subbarCount >= 2 ? ' has-subbar-2' : ''
  }`;
  const canShowSummary = Boolean(
    activeData
    && (compare
      ? comparisonConfigured
      : routeReady && !sessionEnded && !(sessionRequested && (sessionsQuery.isPending || Boolean(sessionsQuery.error)))),
  );
  const pageAbnormalCount = useMemo(
    () =>
      compare
        ? 0
        : points.filter(
            (point) =>
              point.nodeClass.toLowerCase() !== 'method'
              && (!point.sourcePresent || pointStatusTone(point.statusCode) !== 'good'),
          ).length,
    [compare, points],
  );
  const pageDifferenceCount = useMemo(
    () => (compare ? comparison.filter(({ left, right }) => !samePointValue(left, right)).length : 0),
    [compare, comparison],
  );
  const perspectiveBadge = compare
    ? { cls: 'pill-badge pill-warning', label: '双来源对比' }
    : view === 'session'
      ? { cls: 'pill-badge pill-blue', label: '指定 Session' }
      : view === 'source'
        ? { cls: 'pill-badge pill-warning', label: '指定来源（诊断）' }
        : { cls: 'pill-badge pill-neutral', label: '当前默认源' };
  const refreshPoints = () => {
    if (compare && comparisonConfigured) void comparisonQuery.refetch();
    else if (!compare && routeReady) void pointsQuery.refetch();
  };

  const handleExport = async () => {
    setExportError('');
    setExporting(true);
    try {
      await downloadFromApi(`/points/export${queryString(exportParams)}`, 'rcd-manager-points.csv');
    } catch (reason) {
      setExportError(apiErrorMessage(reason));
    } finally {
      setExporting(false);
    }
  };

  return (
    <div className="page points-page">
      <PageHeader
        title="点位浏览"
        code="POINTS"
        description="浏览 OPC 目录节点（变量与命令方法）；顶部和页脚的“变量”总数不包含 Method。"
        actions={(!compare && routeReady) || (compare && Boolean(groupId && leftSourceId && rightSourceId)) ? (
          <button type="button" className="button button-outline" disabled={exporting} onClick={() => void handleExport()}>
            <Download size={16} aria-hidden="true" />{exporting ? '正在导出…' : compare ? `导出 ${leftSourceId} 筛选结果` : '导出筛选结果'}
          </button>
        ) : undefined}
      />
      {exportError ? (
        <div className="inline-notice notice-error points-top-notice" role="alert">
          <AlertCircle size={15} aria-hidden="true" />
          <span>{exportError}</span>
        </div>
      ) : null}

      <FilterBar
        className="points-filter-bar"
        searchValue={draftQuery}
        onSearchChange={setDraftQuery}
        searchPlaceholder="搜索 Node ID 或 BrowseName"
        onSubmit={() => updateParams({ q: draftQuery.trim(), page: 1 })}
        enableSlashShortcut
        actions={(
          <>
            <button
              type="button"
              className={`button button-outline btn-compact${advancedActiveCount ? ' is-active' : ''}`}
              aria-expanded={advancedOpen}
              onClick={() => setAdvancedOpen((open) => !open)}
            >
              <SlidersHorizontal aria-hidden="true" size={14} />
              高级筛选{advancedActiveCount ? ` (${advancedActiveCount})` : ''}
              {advancedOpen ? <ChevronUp aria-hidden="true" size={14} /> : <ChevronDown aria-hidden="true" size={14} />}
            </button>
            <button
              className="button button-secondary btn-compact"
              type="button"
              disabled={compare ? !comparisonConfigured : !routeReady}
              onClick={refreshPoints}
            >
              <RefreshCw aria-hidden="true" size={14} />刷新
            </button>
          </>
        )}
      >
        <label className="field inline-field">
          <span>逻辑分组</span>
          <select value={groupId} onChange={(event) => updateParams({ group: event.target.value, page: 1, source: '', catalog_source: '', port: '', device: '', left: '', right: '' })}>
            <option value="">全部分组</option>
            {(groupsQuery.data ?? []).map((group) => <option key={group.id} value={group.id}>{group.name || group.id}</option>)}
          </select>
        </label>
        <label className="field inline-field is-narrow">
          <span>质量</span>
          <select value={compare ? '' : quality} disabled={compare} title={compare ? '双来源对比必须按同一并集目录分页' : undefined} onChange={(event) => updateParams({ quality: event.target.value, page: 1 })}>
            <option value="">全部质量</option>
            <option value="Good">正常</option>
            <option value="Bad">异常</option>
          </select>
        </label>
        <label className="field inline-field">
          <span>路由视角</span>
          <select value={routePerspective} onChange={(event) => handlePerspectiveChange(event.target.value)}>
            <option value="default">当前默认源</option>
            <option value="session">指定在线 Session</option>
            <option value="source">指定来源（诊断）</option>
            <option value="compare">双来源对比</option>
          </select>
        </label>
      </FilterBar>

      {compare ? (
        <div className="route-view-toolbar points-subbar is-diagnostic">
          <strong>对比来源</strong>
          {!groupId ? <span className="text-warning">请先选择一个分组</span> : <>
            <label className="field inline-field">
              <span>左侧</span>
              <select value={leftSourceId} onChange={(event) => updateParams({ left: event.target.value, page: 1 })}>
                <option value="">选择来源</option>
                {groupSources.map((source) => <option key={source.id} value={source.id}>{source.name || source.id}</option>)}
              </select>
            </label>
            <label className="field inline-field">
              <span>右侧</span>
              <select value={rightSourceId} onChange={(event) => updateParams({ right: event.target.value, page: 1 })}>
                <option value="">选择来源</option>
                {groupSources.map((source) => <option key={source.id} value={source.id}>{source.name || source.id}</option>)}
              </select>
            </label>
          </>}
        </div>
      ) : view === 'session' ? (
        <div className="route-view-toolbar points-subbar is-diagnostic">
          <strong>样本路由</strong>
          <label className="field inline-field route-picker">
            <span>Session</span>
            <select value={sessionId} onChange={(event) => updateParams({ session: event.target.value, page: 1 })}>
              <option value="">选择 Session</option>
              {sessionEnded ? <option value={sessionId}>{shortSessionId(sessionId)}（已结束）</option> : null}
              {(sessionsQuery.data ?? []).map((session) => <option key={session.id} value={session.id}>{shortClientName(session.clientName)} · {shortSessionId(session.id)}</option>)}
            </select>
          </label>
          <span className="route-view-hint">忠实显示该上级 Session 实际读取的路由</span>
        </div>
      ) : null}

      {advancedOpen ? (
        <section className="points-subbar points-advanced-strip" aria-label="高级筛选">
          {!compare && view === 'source' ? (
            <label className="field inline-field">
              <span>指定来源（诊断）</span>
              <select value={routeSourceId} onChange={(event) => updateParams({ source: event.target.value, port: '', device: '', page: 1 })}>
                <option value="">选择来源</option>
                {routeSourceId && !groupSources.some((source) => source.id === routeSourceId) ? <option value={routeSourceId}>{routeSourceId}</option> : null}
                {groupSources.map((source) => <option key={source.id} value={source.id}>{source.name || source.id}</option>)}
              </select>
            </label>
          ) : null}
          <label className="field inline-field">
            <span>目录成员</span>
            <select value={catalogSourceId} onChange={(event) => updateParams({ catalog_source: event.target.value, port: '', device: '', page: 1 })}>
              <option value="">并集全部点位</option>
              {groupSources.map((source) => <option key={source.id} value={source.id}>仅 {source.name || source.id} 提供</option>)}
            </select>
          </label>
          <label className="field inline-field">
            <span>串口</span>
            <select value={portId} disabled={!topologySourceId || topologyQuery.isLoading} onChange={(event) => updateParams({ port: event.target.value, device: '', page: 1 })}>
              <option value="">{topologySourceId ? '全部串口' : '先选目录成员'}</option>
              {portId && !ports.some((port) => port.portId === portId) ? <option value={portId}>{portId}（未发现）</option> : null}
              {ports.map((port) => <option key={port.portId} value={port.portId}>{port.portId}</option>)}
            </select>
          </label>
          <label className="field inline-field">
            <span>设备</span>
            <select value={deviceId} disabled={!portId} onChange={(event) => updateParams({ device: event.target.value, page: 1 })}>
              <option value="">全部设备</option>
              {deviceId && !devices.some((device) => device.deviceId === deviceId) ? <option value={deviceId}>{deviceId}（未发现）</option> : null}
              {devices.map((device) => <option key={device.deviceId} value={device.deviceId}>{device.name || '设备'} · 地址 {device.deviceAddress}</option>)}
            </select>
          </label>
          {!compare && view === 'source' ? (
            <span className="route-view-hint">不修改任何选源，仅用于检查指定下级数据</span>
          ) : null}
          {advancedActiveCount > 0 ? (
            <button
              type="button"
              className="button button-outline btn-compact points-advanced-clear"
              onClick={() => updateParams({ catalog_source: '', port: '', device: '', source: '', view: view === 'source' ? '' : view === 'default' ? '' : view, page: 1 })}
            >
              清空高级筛选
            </button>
          ) : null}
        </section>
      ) : null}

      {topologySourceId && topologyQuery.error ? (
        <div className="form-error notice-error" role="alert">
          无法加载此来源的串口 / 设备选项，点位查询仍按当前筛选执行。
          <button className="table-link" type="button" onClick={() => void topologyQuery.refetch()}>重试拓扑</button>
        </div>
      ) : null}
      {portId ? <p className="point-topology-hint">目录按 {topologySourceId} 的串口 / 设备过滤；样本仍按当前指定的路由读取。不同下级的实际串口名可以不同。</p> : null}

      <section className="table-panel content-panel points-table-panel">
        <div className="panel-heading points-panel-head">
          <div className="panel-heading-inline">
            <span className={perspectiveBadge.cls}>{perspectiveBadge.label}</span>
            {canShowSummary && activeData ? (
              <>
                <span className="points-total-label">匹配节点</span>
                <span className="count-badge mono">{formatNumber(activeData.total)}</span>
              </>
            ) : null}
          </div>
          {canShowSummary ? (
            <div className="points-panel-head-right">
              {compare && pageDifferenceCount > 0 ? (
                <span className="pill-badge pill-warning">
                  本页差异 <span className="mono">{pageDifferenceCount}</span>
                </span>
              ) : null}
              {!compare && pageAbnormalCount > 0 ? (
                <span className="pill-badge pill-bad">
                  本页异常 <span className="mono">{pageAbnormalCount}</span>
                </span>
              ) : null}
              {updatedAt ? (
                <span
                  className="points-snapshot-time"
                  title={formatDateTime(new Date(updatedAt).toISOString())}
                >
                  更新于 <span className="mono">{formatCompactTime(new Date(updatedAt).toISOString())}</span>
                </span>
              ) : null}
            </div>
          ) : null}
        </div>

        {error && activeData && (compare ? comparisonConfigured : routeReady) && !sessionEnded && !(sessionRequested && sessionsQuery.error) ? (
          <p className="text-warning points-stale-banner" role="status">
            刷新失败，当前保留上次成功读取的点位快照（{updatedAt ? formatDateTime(new Date(updatedAt).toISOString()) : '时间未知'}），不代表实时数据。
            <button className="table-link" type="button" onClick={refreshPoints}>重试读取</button>
          </p>
        ) : null}
        {compare && !comparisonConfigured ? (
          <EmptyState title="选择两个来源开始比较" description="对比限定在同一分组，不会修改默认源或任何在线 Session。" />
        ) : sessionRequested && sessionsQuery.isPending ? (
          <LoadingState label="正在核对目标 Session…" />
        ) : sessionRequested && sessionsQuery.error ? (
          <ErrorState error={sessionsQuery.error} onRetry={() => void sessionsQuery.refetch()} />
        ) : sessionEnded ? (
          <EmptyState title="目标 Session 已结束" description="原会话的旧点值已停止展示。请显式选择其他在线 Session；不会自动更换查看目标或回退到默认源。" />
        ) : !compare && !routeReady ? (
          <EmptyState title={view === 'session' ? '请选择在线 Session' : '请选择来源'} description="选择只用于查看，不会修改默认源或任何 Session 路由。" />
        ) : error && !activeData ? (
          <ErrorState error={error} onRetry={refreshPoints} />
        ) : loading && !activeData ? (
          <LoadingState label={compare ? '正在加载同一查询的双来源点位…' : undefined} />
        ) : compare ? (
          comparison.length === 0 ? (
            <>
              <EmptyState title="没有匹配的点位" description="请调整搜索、目录成员或质量条件。" />
              <Pagination onPageSizeChange={(size) => updateParams({ size, page: 1 })} page={activeData?.page ?? page} pageSize={PAGE_SIZE} total={activeData?.total ?? 0} onPageChange={(nextPage) => updateParams({ page: nextPage })} />
            </>
          ) : (
            <>
              <div className={scrollFrameClass}>
                <table className="data-table comparison-table">
                  <thead>
                    <tr>
                      <th>Node ID / 类型</th>
                      <th className="compare-side-left align-right">{leftSourceId} 当前值</th>
                      <th className="compare-side-left">{leftSourceId} 质量 / 时间</th>
                      <th className="compare-side-right align-right">{rightSourceId} 当前值</th>
                      <th className="compare-side-right">{rightSourceId} 质量 / 时间</th>
                      <th>比较</th>
                    </tr>
                  </thead>
                  <tbody>
                    {comparison.map(({ left, right }) => {
                      const point = left ?? right!;
                      const different = !samePointValue(left, right);
                      return (
                        <tr key={`${point.groupId}:${point.nodeId}`} className={different ? 'comparison-different virtual-row' : 'virtual-row'}>
                          <td>
                            <div className="point-id-line">
                              <strong className="mono point-node-id" title={point.nodeId}>{point.nodeId}</strong>
                              <span className="points-compact-copy">
                                <CopyTextButton value={point.nodeId} label="复制 NodeId" />
                              </span>
                            </div>
                            <span className="sub-cell mono">{point.dataType}</span>
                          </td>
                          <ComparisonValue point={left} />
                          <ComparisonQuality point={left} />
                          <ComparisonValue point={right} />
                          <ComparisonQuality point={right} />
                          <td>
                            <span className={`pill-badge ${different ? 'pill-warning' : 'pill-good'}`}>
                              {different ? '不同' : '一致'}
                            </span>
                          </td>
                        </tr>
                      );
                    })}
                  </tbody>
                </table>
              </div>
              <Pagination onPageSizeChange={(size) => updateParams({ size, page: 1 })} page={activeData?.page ?? page} pageSize={PAGE_SIZE} total={activeData?.total ?? 0} onPageChange={(nextPage) => updateParams({ page: nextPage })} />
            </>
          )
        ) : points.length === 0 ? (
          <>
            <EmptyState
              title={query || groupId || quality || catalogSourceId || portId || deviceId || routeSourceId ? '没有匹配的点位' : '暂无点位目录'}
              description={query || groupId || quality || catalogSourceId || portId || deviceId || routeSourceId ? '请调整搜索或筛选条件。' : '首次目录发现完成后，点位将显示在这里。'}
            />
            <Pagination onPageSizeChange={(size) => updateParams({ size, page: 1 })} page={pointsQuery.data?.page ?? page} pageSize={pointsQuery.data?.pageSize ?? PAGE_SIZE} total={pointsQuery.data?.total ?? 0} onPageChange={(nextPage) => updateParams({ page: nextPage })} />
          </>
        ) : (
          <>
            <div className={scrollFrameClass}>
              <table className="data-table responsive-table points-table">
                <thead>
                  <tr>
                    <th>节点 / BrowseName</th>
                    <th>逻辑组</th>
                    <th>当前来源</th>
                    <th>串口 / 设备</th>
                    <th>数据类型</th>
                    <th className="align-right">当前值</th>
                    <th>UA 质量</th>
                    <th>源时间戳</th>
                  </tr>
                </thead>
                <tbody>
                  {points.map((point) => {
                    const isMethod = point.nodeClass.toLowerCase() === 'method';
                    const rowKey = `${point.groupId}:${point.nodeId}`;
                    const degraded = degradedKeys.has(rowKey);
                    const tone: HealthState = isMethod ? 'unknown' : pointStatusTone(point.statusCode);
                    const healthRowClass = !isMethod
                      ? !point.sourcePresent || tone === 'bad'
                        ? ' health-row health-row-bad'
                        : tone === 'warning'
                          ? ' health-row health-row-warning'
                          : ''
                      : '';
                    const statusDisplay = isMethod ? undefined : splitStatusDisplay(point.statusCode);
                    const valueText = isMethod ? '—' : displayValue(point.value);
                    return (
                      <tr key={rowKey} className={`virtual-row${healthRowClass}${degraded ? ' quality-degraded-flash' : ''}`}>
                        <td data-label="节点 / BrowseName">
                          <div className="point-id-line">
                            <strong className="mono point-node-id" title={point.nodeId}>{point.nodeId}</strong>
                            <span className="points-compact-copy">
                              <CopyTextButton value={point.nodeId} label="复制 NodeId" />
                            </span>
                          </div>
                          {point.browseName !== point.nodeId || point.deleted ? (
                            <div className="sub-cell point-browse-row">
                              {point.browseName !== point.nodeId ? (
                                <span className="point-browse-name" title={point.browseName}>{point.browseName}</span>
                              ) : null}
                              {point.deleted ? <span className="pill-badge pill-bad points-retired-pill">已退役</span> : null}
                            </div>
                          ) : null}
                        </td>
                        <td data-label="逻辑组" className="mono">{point.groupId}</td>
                        <td data-label="当前来源">
                          <span className="mono">{point.selectedSourceId ?? '—'}</span>
                          {!point.sourcePresent ? <span className="sub-cell text-bad">选中源缺少该点</span> : null}
                        </td>
                        <td data-label="串口 / 设备">
                          <div className="point-ownership-cell">
                            <PointOwnership point={point} />
                          </div>
                        </td>
                        <td data-label="数据类型">
                          <span className="mono">{isMethod ? 'Method' : point.dataType}</span>
                          {point.kind ? <span className="sub-cell">{point.kind === 'manager_calculation' ? '管理端计算' : point.kind === 'calculation' ? '下级计算点' : point.kind === 'command' ? '命令' : '采集点'}</span> : null}
                        </td>
                        <td data-label="当前值" className="value-cell mono align-right" title={valueText}>{valueText}</td>
                        <td
                          data-label="UA 质量"
                          className={isMethod ? 'text-muted' : pointStatusClass(point.statusCode)}
                          title={isMethod ? undefined : statusCodeLabel(point.statusCode)}
                        >
                          {isMethod || !statusDisplay ? '—' : (
                            <div className="points-quality-cell">
                              <StatusBadge state={tone} label={statusDisplay.badgeText} compact />
                              {statusDisplay.asciiCode ? (
                                <span className="sub-cell mono points-status-code">{statusDisplay.asciiCode}</span>
                              ) : null}
                            </div>
                          )}
                        </td>
                        <td data-label="源时间戳" title={point.sourceTimestamp ? formatDateTime(point.sourceTimestamp) : undefined}>
                          {isMethod ? '—' : point.sourceTimestamp ? (
                            <>
                              <span>{formatRelativeTime(point.sourceTimestamp)}</span>
                              <span className="sub-cell mono points-compact-time">{formatCompactTime(point.sourceTimestamp)}</span>
                            </>
                          ) : '—'}
                        </td>
                      </tr>
                    );
                  })}
                </tbody>
              </table>
            </div>
            <Pagination onPageSizeChange={(size) => updateParams({ size, page: 1 })} page={pointsQuery.data?.page ?? page} pageSize={pointsQuery.data?.pageSize ?? PAGE_SIZE} total={pointsQuery.data?.total ?? 0} onPageChange={(nextPage) => updateParams({ page: nextPage })} />
          </>
        )}
      </section>
    </div>
  );
}

function joinComparison(left: Point[], right: Point[]): Array<{ left?: Point; right?: Point }> {
  const rows = new Map<string, { left?: Point; right?: Point }>();
  for (const point of left) rows.set(`${point.groupId}:${point.nodeId}`, { left: point });
  for (const point of right) {
    const key = `${point.groupId}:${point.nodeId}`;
    rows.set(key, { ...rows.get(key), right: point });
  }
  return [...rows.entries()].sort(([a], [b]) => a.localeCompare(b)).map(([, value]) => value);
}

function samePointValue(left?: Point, right?: Point): boolean {
  if (!left || !right) return false;
  return left.sourcePresent === right.sourcePresent && left.statusCode === right.statusCode && JSON.stringify(left.value) === JSON.stringify(right.value);
}

function ComparisonValue({ point }: { point?: Point }) {
  if (!point) return <td className="text-bad align-right">点位不存在</td>;
  if (!point.sourcePresent) return <td className="text-bad align-right">来源缺少该点</td>;
  const valueText = point.nodeClass.toLowerCase() === 'method' ? 'Method' : displayValue(point.value);
  return (
    <td className="value-cell align-right" title={valueText}>
      <div className="mono">{valueText}</div>
      <span className="sub-cell"><PointOwnership point={point} /></span>
    </td>
  );
}

function PointOwnership({ point }: { point: Point }) {
  if (!point.sourcePresent) return <span className="text-muted">选中源无此点</span>;
  if (point.portId) return <><span className="mono">{point.portId}</span><span className="sub-cell">{point.deviceId ? `设备 ${point.deviceId}` : point.kind === 'command' ? '共享串口命令' : '未指定设备'}</span></>;
  return <span className="text-muted">{point.kind === 'manager_calculation' ? '按默认来源集中计算' : point.kind === 'calculation' ? '跨设备 / 无设备计算' : point.kind === 'command' ? '共享命令' : '未提供归属'}</span>;
}

function ComparisonQuality({ point }: { point?: Point }) {
  if (!point || !point.sourcePresent) return <td className="text-bad">—</td>;
  const tone = pointStatusTone(point.statusCode);
  const statusDisplay = splitStatusDisplay(point.statusCode);
  return (
    <td className={pointStatusClass(point.statusCode)} title={statusCodeLabel(point.statusCode)}>
      <div className="points-quality-cell">
        <StatusBadge state={tone} label={statusDisplay.badgeText} compact />
        {statusDisplay.asciiCode ? (
          <span className="sub-cell mono points-status-code">{statusDisplay.asciiCode}</span>
        ) : null}
      </div>
      <span className="sub-cell" title={formatDateTime(point.sourceTimestamp)}>
        {point.sourceTimestamp ? (
          <>
            {formatRelativeTime(point.sourceTimestamp)} · <span className="mono points-compact-time">{formatCompactTime(point.sourceTimestamp)}</span>
          </>
        ) : '—'}
      </span>
    </td>
  );
}
