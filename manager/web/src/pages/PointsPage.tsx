import { useEffect, useMemo, useState } from 'react';
import { Download, RefreshCw, Search } from 'lucide-react';
import { useSearchParams } from 'react-router-dom';
import { api } from '../api/client';
import { useGroups, usePoints, useSessions, useSources } from '../api/queries';
import type { ListParams, Point } from '../api/types';
import { InlineNotice } from '../components/InlineNotice';
import { EmptyState, ErrorState, LoadingState } from '../components/PageState';
import { PageHeader } from '../components/PageHeader';
import { Pagination } from '../components/Pagination';
import { StatusBadge } from '../components/StatusBadge';
import { useEventStreamInfo } from '../hooks/useEventStream';
import { useServerOffsetMs } from '../hooks/useServerClock';
import {
  displayValue,
  formatDateTime,
  formatNumber,
  formatPointType,
  hasSignificantWhitespace,
  shortSessionId,
} from '../lib/format';
import { statusCodeLabel, statusCodeTitle } from '../lib/labels';
import { isBadStatus, statusTone } from '../lib/status';

const DEFAULT_PAGE_SIZE = 50;
const ALLOWED_PAGE_SIZES = [50, 100, 200] as const;
const STALE_POINT_MS = 60_000;

type PointFilter = '' | 'bad' | 'writable';

export default function PointsPage() {
  const [searchParams, setSearchParams] = useSearchParams();
  const stream = useEventStreamInfo();
  const serverOffsetMs = useServerOffsetMs();

  const groupId = searchParams.get('group') ?? '';
  const query = searchParams.get('q') ?? '';
  const rawQuality = (searchParams.get('quality') ?? '').toLowerCase();
  const filter: PointFilter = rawQuality === 'bad' ? 'bad' : rawQuality === 'writable' ? 'writable' : '';
  const routeSourceId = searchParams.get('route_source') ?? searchParams.get('source') ?? '';
  const sessionId = searchParams.get('session') ?? '';
  const page = Math.max(1, Number(searchParams.get('page') ?? 1) || 1);
  const rawLimit = Number(searchParams.get('limit') ?? DEFAULT_PAGE_SIZE);
  const pageSize = (ALLOWED_PAGE_SIZES as readonly number[]).includes(rawLimit) ? rawLimit : DEFAULT_PAGE_SIZE;

  const [draftQuery, setDraftQuery] = useState(query);

  const groupsQuery = useGroups();
  const sourcesQuery = useSources();
  const sessionsQuery = useSessions();

  const groups = groupsQuery.data ?? [];
  const sources = sourcesQuery.data ?? [];
  const sessions = sessionsQuery.data ?? [];

  const sourceById = useMemo(() => new Map(sources.map((s) => [s.id, s])), [sources]);
  const groupSources = useMemo(
    () => sources.filter((source) => !groupId || source.groupId === groupId),
    [groupId, sources],
  );
  const groupSourceCount = useMemo(() => {
    const counts = new Map<string, number>();
    for (const source of sources) {
      counts.set(source.groupId, (counts.get(source.groupId) ?? 0) + 1);
    }
    return counts;
  }, [sources]);

  // Unified perspective selector value: "default" | "source:<id>" | "session:<id>"
  const perspectiveValue = sessionId
    ? `session:${sessionId}`
    : routeSourceId
      ? `source:${routeSourceId}`
      : 'default';

  const sessionDisconnected = Boolean(sessionId && sessionsQuery.isSuccess && !sessions.some((s) => s.id === sessionId));
  const sourceMissing = Boolean(!sessionId && routeSourceId && sourcesQuery.isSuccess && !groupSources.some((s) => s.id === routeSourceId));

  const updateParams = (next: Record<string, string | number | undefined>, replace = false) => {
    setSearchParams((prev) => {
      const params = new URLSearchParams(prev);
      for (const [key, value] of Object.entries(next)) {
        if (value === undefined || value === '' || (key === 'page' && value === 1) || (key === 'limit' && value === DEFAULT_PAGE_SIZE)) {
          params.delete(key);
        } else {
          params.set(key, String(value));
        }
      }
      // Keep URL canonical by removing legacy alias when route_source is explicitly managed
      if ('route_source' in next) {
        params.delete('source');
      }
      return params;
    }, replace ? { replace: true } : undefined);
  };

  useEffect(() => setDraftQuery(query), [query]);

  // Debounced instant search (no submit button needed)
  useEffect(() => {
    const normalized = normalizePointSearchQuery(draftQuery);
    if (normalized === query) return;
    const timer = window.setTimeout(() => {
      updateParams({ q: normalized, page: 1 }, true);
    }, 250);
    return () => window.clearTimeout(timer);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [draftQuery, query]);

  // Auto-resolve groupId if a routeSourceId is present in URL without groupId
  useEffect(() => {
    if (routeSourceId && !groupId && sources.length > 0) {
      const matched = sources.find((item) => item.id === routeSourceId);
      if (matched?.groupId) {
        updateParams({ group: matched.groupId }, true);
      }
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [groupId, routeSourceId, sources]);

  const effectiveGroupId = useMemo(() => {
    if (groupId) return groupId;
    if (routeSourceId) return sourceById.get(routeSourceId)?.groupId ?? '';
    return '';
  }, [groupId, routeSourceId, sourceById]);

  const backendParams: ListParams = {
    page,
    pageSize,
    query,
    groupId: effectiveGroupId,
    status: filter === 'bad' ? 'Bad' : '',
    kind: filter === 'writable' ? 'writable' : undefined,
    sessionId: sessionId || undefined,
    routeSourceId: !sessionId && routeSourceId ? routeSourceId : undefined,
  };

  // Fallback polling when SSE is not connected so live values never silently freeze
  const fallbackPollMs = stream.state === 'connected' ? false : 5_000;
  const pointsQuery = usePoints(backendParams, true, fallbackPollMs);

  const visiblePoints = pointsQuery.data?.items ?? [];
  const totalCount = pointsQuery.data?.total ?? 0;
  const effectivePage = pointsQuery.data?.page ?? page;

  useEffect(() => {
    if (pointsQuery.isFetching || !pointsQuery.data || totalCount <= 0) return;
    const totalPages = Math.max(1, Math.ceil(totalCount / pageSize));
    if (page > totalPages) {
      updateParams({ page: totalPages }, true);
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [page, pageSize, pointsQuery.data, pointsQuery.isFetching, totalCount]);

  const pageStats = useMemo(() => {
    let good = 0;
    let bad = 0;
    let missing = 0;
    let latestTs: string | undefined;
    let latestMs = 0;
    for (const point of visiblePoints) {
      if (!isMethodPoint(point)) {
        if (!point.selectedSourceId || !point.sourcePresent) {
          missing += 1;
        } else if (isBadStatus(point.statusCode)) {
          bad += 1;
        } else {
          good += 1;
        }
        if (point.effectiveTimestamp) {
          const ms = new Date(point.effectiveTimestamp).getTime();
          if (Number.isFinite(ms) && ms > latestMs) {
            latestMs = ms;
            latestTs = point.effectiveTimestamp;
          }
        }
      }
    }
    return { good, bad, missing, latestTs };
  }, [visiblePoints]);

  const handlePerspectiveChange = (value: string) => {
    if (value === 'default') {
      updateParams({ route_source: '', session: '', page: 1 });
    } else if (value.startsWith('source:')) {
      const nextSourceId = value.slice('source:'.length);
      const matched = sourceById.get(nextSourceId);
      updateParams({
        route_source: nextSourceId,
        session: '',
        ...(matched?.groupId ? { group: matched.groupId } : {}),
        page: 1,
      });
    } else if (value.startsWith('session:')) {
      const nextSessionId = value.slice('session:'.length);
      updateParams({ session: nextSessionId, route_source: '', page: 1 });
    }
  };

  const exportUrl = api.pointsExportUrl(backendParams);

  return (
    <div className="page points-page">
      <PageHeader
        title="点位浏览"
        description="实时查看分组并集点表、点位质量与各采集源归属，支持按默认源、指定采集源或在线上位机视角排查。"
        actions={
          <>
            <a className="button button-outline" href={exportUrl}>
              <Download size={15} aria-hidden="true" />
              导出 CSV
            </a>
            <button className="button button-secondary" type="button" onClick={() => void pointsQuery.refetch()}>
              <RefreshCw size={15} aria-hidden="true" />
              刷新
            </button>
          </>
        }
      />

      {/* Single-row streamlined filter bar */}
      <div className="toolbar filter-toolbar points-toolbar">
        <label className="search-field search-field-instant">
          <Search aria-hidden="true" size={16} />
          <input
            value={draftQuery}
            placeholder="即时搜索点位名称或点位标识"
            aria-label="搜索点位"
            onChange={(event) => setDraftQuery(event.target.value)}
            onKeyDown={(event) => {
              if (event.key === 'Enter') {
                event.preventDefault();
                updateParams({ q: normalizePointSearchQuery(draftQuery), page: 1 });
              }
            }}
          />
        </label>

        <label className="field inline-field">
          <span>分组</span>
          <select
            aria-label="分组"
            value={effectiveGroupId}
            onChange={(event) => {
              const nextGroup = event.target.value;
              const currentSource = routeSourceId ? sourceById.get(routeSourceId) : undefined;
              const clearSource = Boolean(routeSourceId && (!nextGroup || (currentSource && currentSource.groupId !== nextGroup)));
              updateParams({ group: nextGroup, ...(clearSource ? { route_source: '' } : {}), page: 1 });
            }}
          >
            <option value="">全部分组</option>
            {groups.map((group) => (
              <option key={group.id} value={group.id}>{group.name || group.id}</option>
            ))}
          </select>
        </label>

        <label className="field inline-field perspective-field">
          <span>数据视角</span>
          <select
            aria-label="数据视角"
            value={perspectiveValue}
            onChange={(event) => handlePerspectiveChange(event.target.value)}
          >
            <option value="default">分组默认源</option>
            {sessionDisconnected ? (
              <option value={`session:${sessionId}`}>
                已断开上位机 · {shortSessionId(sessionId)}（不可用）
              </option>
            ) : null}
            {sourceMissing ? (
              <option value={`source:${routeSourceId}`}>
                不可用采集源 · {routeSourceId}（已移除）
              </option>
            ) : null}
            {groupSources.length > 0 ? (
              <optgroup label="指定采集源">
                {groupSources.map((source) => (
                  <option key={source.id} value={`source:${source.id}`}>
                    {source.name || source.id}（{source.id}）
                  </option>
                ))}
              </optgroup>
            ) : null}
            {sessions.length > 0 ? (
              <optgroup label="指定在线上位机">
                {sessions.map((session) => (
                  <option key={session.id} value={`session:${session.id}`}>
                    {session.clientName} · {shortSessionId(session.id)}
                  </option>
                ))}
              </optgroup>
            ) : null}
          </select>
        </label>

        <label className="field inline-field">
          <span>筛选</span>
          <select
            aria-label="筛选"
            value={filter}
            onChange={(event) => updateParams({ quality: event.target.value, page: 1 })}
          >
            <option value="">全部点位</option>
            <option value="bad">仅质量异常</option>
            <option value="writable">仅可写命令点</option>
          </select>
        </label>
      </div>

      {sessionDisconnected || sourceMissing ? (
        <div className="perspective-warning-banner" role="alert">
          <InlineNotice tone="warning">
            <p className="perspective-warning-row">
              <span>
                {sessionDisconnected
                  ? `该上位机（${shortSessionId(sessionId)}）已断开连接，无法继续按其视角查询，请切回分组默认源。`
                  : `所选采集源（${routeSourceId}）已不在当前分组列表中，请切回分组默认源。`}
              </span>
              <button
                type="button"
                className="button button-small button-secondary"
                onClick={() => updateParams({ session: '', route_source: '', page: 1 })}
              >
                切回分组默认源
              </button>
            </p>
          </InlineNotice>
        </div>
      ) : null}

      {/* Compact summary bar */}
      <div className="points-summary-bar">
        <span>
          共 <strong>{formatNumber(totalCount)}</strong> 项
        </span>
        <span className="meta-sep">·</span>
        <span>
          当前页：<i className="text-good">正常 {formatNumber(pageStats.good)}</i>
          {' / '}
          <i className={pageStats.bad > 0 ? 'text-bad' : 'text-muted'}>异常 {formatNumber(pageStats.bad)}</i>
          {pageStats.missing > 0 ? <>{' / '}<i className="text-warning">未提供 {formatNumber(pageStats.missing)}</i></> : null}
        </span>
        <span className="summary-spacer" />
        <span className="text-muted">
          {pageStats.latestTs ? `最近更新时间：${formatDateTime(pageStats.latestTs)}` : '暂无实时时间戳'}
          {stream.state !== 'connected' ? ' · 推送未连接，已启用 5 秒自动轮询' : ''}
        </span>
      </div>

      <section className="table-panel content-panel">
        {pointsQuery.isError ? (
          <ErrorState error={pointsQuery.error} onRetry={() => void pointsQuery.refetch()} />
        ) : pointsQuery.isLoading && !pointsQuery.data ? (
          <LoadingState label="正在加载点位数据…" />
        ) : visiblePoints.length === 0 ? (
          <EmptyState
            title={query || effectiveGroupId || filter ? '没有匹配的点位' : '暂无点位目录'}
            description={query || effectiveGroupId || filter ? '请调整搜索词或筛选条件。' : '采集源完成首次点表扫描后，点位将自动展示在这里。'}
          />
        ) : (
          <>
            <div className={`table-scroll${pointsQuery.isFetching ? ' is-refreshing' : ''}`}>
              <table className="data-table points-table">
                <thead>
                  <tr>
                    <th>点位名称 / ID</th>
                    <th>类型</th>
                    <th>当前值</th>
                    <th>质量状态</th>
                    <th>更新时间</th>
                    <th>采集源归属</th>
                  </tr>
                </thead>
                <tbody>
                  {visiblePoints.map((point) => {
                    const isMethod = isMethodPoint(point);
                    const hasWs = hasSignificantWhitespace(point.nodeId);
                    const hasBrowseWs = hasSignificantWhitespace(point.browseName);
                    const tone = statusTone(point.statusCode);
                    const memberCountInGroup = groupSourceCount.get(point.groupId) ?? 0;
                    const singleSourceOnly = memberCountInGroup > 1 && point.sourceIds.length === 1;
                    const effectiveMs = point.effectiveTimestamp ? new Date(point.effectiveTimestamp).getTime() : Number.NaN;
                    const isStale = !isMethod && tone === 'good' && Number.isFinite(effectiveMs) && ((Date.now() + serverOffsetMs) - effectiveMs) > STALE_POINT_MS;
                    const selectedSource = point.selectedSourceId ? sourceById.get(point.selectedSourceId) : undefined;
                    const showSeparateBrowseName = point.browseName && point.browseName !== point.nodeId;

                    return (
                      <tr key={`${point.groupId}:${point.nodeId}`} className="virtual-row">
                        <td>
                          <div className="point-name-row">
                            {showSeparateBrowseName ? (
                              <strong
                                className={hasBrowseWs ? 'node-id-exact node-id-whitespace' : undefined}
                                title={hasBrowseWs ? `精确名称：${JSON.stringify(point.browseName)}` : undefined}
                              >
                                {point.browseName}
                              </strong>
                            ) : (
                              <strong
                                className={hasWs ? 'node-id-exact node-id-whitespace' : 'node-id-exact'}
                                title={hasWs ? `精确标识：${JSON.stringify(point.nodeId)}` : undefined}
                              >
                                {point.nodeId}
                              </strong>
                            )}
                            {point.writable ? <span className="pill-badge pill-blue">可写</span> : null}
                            {point.deleted ? <span className="pill-badge pill-bad">已退役</span> : null}
                          </div>
                          {showSeparateBrowseName ? (
                            <span
                              className={`sub-cell ${hasWs ? 'node-id-exact node-id-whitespace' : 'node-id-exact'}`}
                              title={hasWs ? `精确标识：${JSON.stringify(point.nodeId)}` : undefined}
                            >
                              {point.nodeId}
                            </span>
                          ) : null}
                          {point.parentPath ? <span className="sub-cell">{point.parentPath}</span> : null}
                        </td>

                        <td>
                          <span>{formatPointType(point.dataType, point.valueRank, point.nodeClass, point.inputArguments, point.outputArguments)}</span>
                        </td>

                        <td className="value-cell">
                          {isMethod ? <span className="text-muted">—</span> : displayValue(point.value)}
                        </td>

                        <td>
                          {isMethod ? (
                            <span className="text-muted">—</span>
                          ) : (
                            <StatusBadge
                              state={tone}
                              label={statusCodeLabel(point.statusCode)}
                              title={statusCodeTitle(point.statusCode, point.rawStatusCode)}
                              compact
                            />
                          )}
                        </td>

                        <td className={isStale ? 'text-warning' : undefined} title={isStale ? '超过 60 秒未更新' : undefined}>
                          {isMethod ? <span className="text-muted">—</span> : formatDateTime(point.effectiveTimestamp)}
                        </td>

                        <td>
                          {!point.selectedSourceId ? (
                            <span className="text-warning">未指定采集源</span>
                          ) : (
                            <div>
                              <span>{selectedSource?.name || point.selectedSourceId}</span>
                              {!point.sourcePresent ? <span className="pill-badge pill-bad inline-gap">当前源未提供</span> : null}
                            </div>
                          )}
                          <span className="sub-cell">
                            {point.sourceIds.length > 0 ? `提供源：${point.sourceIds.join(', ')}` : `分组：${point.groupId}`}
                            {singleSourceOnly ? <span className="pill-badge pill-warning inline-gap">单源独有</span> : null}
                          </span>
                        </td>
                      </tr>
                    );
                  })}
                </tbody>
              </table>
            </div>

            {visiblePoints.length > 0 || totalCount > 0 ? (
              <Pagination
                page={effectivePage}
                pageSize={pageSize}
                total={totalCount}
                onPageChange={(nextPage) => updateParams({ page: nextPage })}
                onPageSizeChange={(nextSize) => updateParams({ limit: nextSize, page: 1 })}
              />
            ) : null}
          </>
        )}
      </section>
    </div>
  );
}

export function normalizePointSearchQuery(value: string): string {
  return value.trim() === '' ? '' : value;
}

export function isMethodPoint(point?: Point): boolean {
  return point?.nodeClass.toLowerCase() === 'method';
}

export function isWritableOrMethod(point: Point): boolean {
  return point.writable || isMethodPoint(point);
}
