import { useEffect, useMemo, useRef, useState } from 'react';
import { useQueries, useQueryClient } from '@tanstack/react-query';
import { CheckCircle2, Download, RefreshCw, ShieldCheck, XCircle } from 'lucide-react';
import { Link, useSearchParams } from 'react-router-dom';
import { useDeviceVersionMutation, type AcquisitionSnapshot, type DeviceVersionMutationInput } from '../api/operations';
import { queryKeys, useDeviceVersions, useSources } from '../api/queries';
import type { DeviceVersion, DeviceVersionParams, DeviceVersionSummary, ModuleType } from '../api/types';
import { FilterBar } from '../components/FilterBar';
import { InlineNotice } from '../components/InlineNotice';
import { Modal } from '../components/Modal';
import { PageHeader } from '../components/PageHeader';
import { EmptyState, ErrorState, LoadingState } from '../components/PageState';
import { Pagination, readPageSize } from '../components/Pagination';
import { StatusBadge } from '../components/StatusBadge';
import { api, ApiError, apiErrorMessage } from '../api/client';
import { downloadCsv } from '../lib/download';
import { formatDateTime } from '../lib/format';
import { humanizeTechnicalMessage } from '../lib/labels';
import './DeviceVersionsPage.css';

const SOURCE_CONCURRENCY = 3;

type RowOperation = { state: 'running' | 'success' | 'warning' | 'error'; message: string };

function isAbnormalVersion(row: DeviceVersion): boolean {
  if (row.typeMismatch || row.stale || !row.sourceOnline || Boolean(row.lastVersionError)) return true;
  const state = row.versionState.toLowerCase();
  return state.includes('fail') || state.includes('error') || state.includes('timeout');
}

function versionRowTone(row: DeviceVersion): 'bad' | 'warning' | null {
  const state = row.versionState.toLowerCase();
  if (row.typeMismatch || Boolean(row.lastVersionError) || state.includes('fail') || state.includes('error') || state.includes('timeout')) {
    return 'bad';
  }
  if (!row.sourceOnline || row.stale || (row.versionSupported && row.sourceOnline && !row.communicationOK)) {
    return 'warning';
  }
  return null;
}

export default function DeviceVersionsPage() {
  const queryClient = useQueryClient();
  const [searchParams, setSearchParams] = useSearchParams();
  const PAGE_SIZE = readPageSize(searchParams, 50);
  const [draftQuery, setDraftQuery] = useState(searchParams.get('q') ?? '');
  const sourceId = searchParams.get('source') ?? '';
  const portId = searchParams.get('port') ?? '';
  const moduleType = parseModuleType(searchParams.get('type'));
  const status = searchParams.get('status') ?? '';
  const queryText = searchParams.get('q') ?? '';
  const page = Math.max(1, Number(searchParams.get('page') ?? 1) || 1);
  const filterKey = searchParams.toString();
  const params = useMemo<DeviceVersionParams>(() => ({
    page, pageSize: PAGE_SIZE, query: queryText, sourceId, portId, moduleType, status,
  }), [PAGE_SIZE, moduleType, page, portId, queryText, sourceId, status]);
  const versionsQuery = useDeviceVersions(params);
  const sourcesQuery = useSources();
  const topologies = useQueries({ queries: (sourcesQuery.data ?? []).filter((source) => !sourceId || source.id === sourceId).map((source) => ({ queryKey: ['version-port-options', source.id], queryFn: () => api.sourceTopology(source.id), staleTime: 30_000 })) });
  const mutation = useDeviceVersionMutation();
  const [selected, setSelected] = useState<Map<string, DeviceVersion>>(() => new Map());
  const [typeTargets, setTypeTargets] = useState<DeviceVersion[]>([]);
  const [nextType, setNextType] = useState<ModuleType>('domestic');
  const [typeConfirmed, setTypeConfirmed] = useState(false);
  const [queryTargets, setQueryTargets] = useState<DeviceVersion[]>([]);
  const [queryConfirmed, setQueryConfirmed] = useState(false);
  const [rowOperations, setRowOperations] = useState<Map<string, RowOperation>>(() => new Map());
  const [batchRunning, setBatchRunning] = useState(false);
  const [dialogNeedsReview, setDialogNeedsReview] = useState(false);
  const inventoryUnavailable = versionsQuery.isError || !versionsQuery.data;
  const inventoryAvailable = useRef(false);
  inventoryAvailable.current = !inventoryUnavailable;
  const activeBatch = useRef<{ invalidated: boolean } | undefined>(undefined);
  // A recovered read may authorize a new user confirmation, but must never
  // revive a batch which lost its reviewed inventory while awaiting a request.
  if (inventoryUnavailable && activeBatch.current) activeBatch.current.invalidated = true;
  const dialogBlocked = inventoryUnavailable || dialogNeedsReview;
  const rows = versionsQuery.data?.items ?? [];
  const selectableRows = useMemo(() => rows.filter((row) => row.versionSupported && Boolean(row.stationRevision) && row.sourceOnline), [rows]);
  const pageKeys = useMemo(() => new Set(rows.map(versionKey)), [rows]);
  const selectedOnPage = useMemo(() => [...selected.values()].filter((row) => pageKeys.has(versionKey(row))), [pageKeys, selected]);
  const selectableForType = useMemo(() => [...selected.values()].filter((row) => row.versionSupported && Boolean(row.stationRevision) && row.sourceOnline), [selected]);
  const selectableDomestic = useMemo(() => [...selected.values()].filter(canQueryVersion), [selected]);
  const typeRevisionConflicts = useMemo(() => mismatchedRevisionSources(typeTargets), [typeTargets]);
  const queryRevisionConflicts = useMemo(() => mismatchedRevisionSources(queryTargets), [queryTargets]);
  const allPageSelected = selectableRows.length > 0 && selectableRows.every((row) => selected.has(versionKey(row)));
  const ports = [...new Map([...topologies.flatMap((query) => (query.data?.ports ?? []).map((port) => [port.portId, port.portName || port.portId] as const)), ...rows.map((row) => [row.portId, row.portName || row.portId] as const)]).entries()].sort((a, b) => a[1].localeCompare(b[1]));

  useEffect(() => setDraftQuery(queryText), [filterKey, queryText]);
  // Paging keeps the selection so a batch can span pages; any other filter change clears it.
  const selectionKey = useMemo(() => { const value = new URLSearchParams(searchParams); value.delete('page'); return value.toString(); }, [searchParams]);
  useEffect(() => { setSelected(new Map()); }, [selectionKey]);
  useEffect(() => {
    if (!versionsQuery.isError) return;
    setSelected(new Map());
    setTypeConfirmed(false); setQueryConfirmed(false);
    setDialogNeedsReview(true);
  }, [versionsQuery.isError]);

  const updateParams = (next: Record<string, string | number | undefined>) => {
    const updated = new URLSearchParams(searchParams);
    for (const [key, value] of Object.entries(next)) {
      if (value === undefined || value === '' || (key === 'page' && value === 1)) updated.delete(key);
      else updated.set(key, String(value));
    }
    setSearchParams(updated);
  };

  const updateRowOperation = (row: DeviceVersion, operation: RowOperation) => {
    setRowOperations((previous) => new Map(previous).set(versionKey(row), operation));
  };

  const execute = async (targets: DeviceVersion[], action: 'set_type' | 'query', configuredType?: ModuleType) => {
    if (targets.length === 0 || !inventoryAvailable.current || dialogNeedsReview || activeBatch.current) return;
    const batch = { invalidated: false };
    activeBatch.current = batch;
    setBatchRunning(true);
    const bySource = new Map<string, DeviceVersion[]>();
    for (const target of uniqueVersions(targets)) {
      const sourceRows = bySource.get(target.sourceId) ?? [];
      sourceRows.push(target);
      bySource.set(target.sourceId, sourceRows);
    }
    const jobs = [...bySource.values()].map((sourceRows) => async () => {
      let stationRevision = sourceRows[0].stationRevision;
      const sourceRevision = sourceRows[0].sourceRevision;
      if (sourceRows.some((row) => row.stationRevision !== stationRevision || row.sourceRevision !== sourceRevision)) {
        for (const skipped of sourceRows) {
          updateRowOperation(skipped, { state: 'warning', message: '同一来源选中站点的版本不一致，未提交；请刷新后重新选择核对' });
        }
        return;
      }
      for (let index = 0; index < sourceRows.length; index += 1) {
        if (batch.invalidated || !inventoryAvailable.current) {
          for (const skipped of sourceRows.slice(index)) updateRowOperation(skipped, { state: 'warning', message: '版本列表读取失败，未继续提交；请刷新后重新核对目标' });
          break;
        }
        const row = sourceRows[index];
        updateRowOperation(row, { state: 'running', message: action === 'query' ? '正在读取版本…' : '正在保存类型…' });
        const input: DeviceVersionMutationInput = action === 'query'
          ? { action: 'query', target: { id: row.sourceId, revision: row.sourceRevision }, stationRevision, portId: row.portId, deviceId: row.deviceId, deferInvalidation: true }
          : { action: 'set_type', target: { id: row.sourceId, revision: row.sourceRevision }, stationRevision, portId: row.portId, deviceId: row.deviceId, moduleType: configuredType ?? 'unknown', deferInvalidation: true };
        try {
          // Keep the revision paired with the operator's confirmed target.
          // A newer source-wide revision cannot prove that this station's
          // configuration or physical identity stayed unchanged. Never rebase
          // an old write intent automatically after a conflict.
          const result = await mutation.mutateAsync(input);
          stationRevision = result.station_revision || stationRevision;
          const station = findStationVersion(result, row);
          if (!station) {
            updateRowOperation(row, { state: 'warning', message: '下级响应缺少目标站点，结果待确认；请刷新核对，不会自动重试' });
            for (const skipped of sourceRows.slice(index + 1)) updateRowOperation(skipped, { state: 'warning', message: '同一来源前一项结果待确认，未继续提交' });
            break;
          }
          const versionState = station?.version_state?.toLowerCase() ?? '';
          const waiting = ['waiting', 'pending', 'querying'].some((state) => versionState.includes(state));
          const failed = ['fail', 'error', 'timeout'].some((state) => versionState.includes(state));
          if (result.status === 'Pending' || (action === 'query' && waiting)) {
            updateRowOperation(row, { state: 'warning', message: action === 'query' ? '查询已受理，等待下级完成并刷新结果' : '设置已受理，等待下级应用' });
            for (const skipped of sourceRows.slice(index + 1)) updateRowOperation(skipped, { state: 'warning', message: '同一来源前一项仍待完成，未继续提交' });
            break;
          } else if (action === 'query' && station?.type_mismatch) {
            updateRowOperation(row, { state: 'warning', message: station.last_version_error || '查询完成，但实测模块类型与配置不一致' });
          } else if (action === 'query' && (station?.last_version_error || failed)) {
            updateRowOperation(row, { state: 'error', message: station?.last_version_error ? `查询未成功：${station.last_version_error}` : '版本查询未成功，请刷新状态查看详情' });
          } else {
            updateRowOperation(row, { state: 'success', message: action === 'query' ? '版本查询完成' : '模块类型已保存' });
          }
        } catch (error) {
          updateRowOperation(row, { state: 'error', message: error instanceof ApiError && error.status === 409 ? `操作冲突，请刷新并重新核对目标；未自动重试。${apiErrorMessage(error)}` : apiErrorMessage(error) });
          for (const skipped of sourceRows.slice(index + 1)) updateRowOperation(skipped, { state: 'error', message: '同一来源前一项失败，为避免沿用过期版本，未继续执行' });
          break;
        }
      }
    });
    try {
      await runWithConcurrency(jobs, SOURCE_CONCURRENCY);
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: queryKeys.allDeviceVersions }),
        queryClient.invalidateQueries({ queryKey: queryKeys.allManagementAudit, refetchType: 'active' }),
      ]);
    } finally {
      if (activeBatch.current === batch) activeBatch.current = undefined;
      setBatchRunning(false);
      setSelected(new Map());
    }
  };

  const closeTypeDialog = () => {
    if (batchRunning) return;
    setTypeTargets([]);
    setTypeConfirmed(false);
  };
  const closeQueryDialog = () => {
    if (batchRunning) return;
    setQueryTargets([]);
    setQueryConfirmed(false);
  };

  const hasActiveFilter = Boolean(queryText || sourceId || portId || moduleType || status);

  return (
    <div className="page device-versions-page">
      <PageHeader
        title="设备版本"
        code="VERSIONS"
        description="按下级来源、物理串口与站点管理国产/俄供通信模块；版本信息不参与 OPC 分组选源。"
        actions={(
          <>
            <span className="pill-badge pill-neutral version-guard-pill">
              <ShieldCheck size={13} aria-hidden="true" />
              俄供/未配置不发查询
            </span>
            <button className="button button-outline btn-compact" type="button" disabled={rows.length === 0} onClick={() => exportVersionCsv(rows)}>
              <Download size={14} aria-hidden="true" />导出当前页 CSV
            </button>
          </>
        )}
      />

      <VersionSummary
        summary={versionsQuery.data?.summary}
        loading={versionsQuery.isPending}
        activeType={moduleType}
        activeStatus={status}
        disabled={batchRunning || inventoryUnavailable}
        onQuickFilter={(next) => updateParams({ ...next, page: 1 })}
      />

      <FilterBar
        searchValue={draftQuery}
        onSearchChange={(val) => {
          setDraftQuery(val);
          if (val === '' && queryText) updateParams({ q: '', page: 1 });
        }}
        searchPlaceholder="搜索来源、串口、站点或版本"
        onSubmit={() => updateParams({ q: draftQuery.trim(), page: 1 })}
        enableSlashShortcut
        className="device-version-toolbar"
        actions={(
          <>
            {hasActiveFilter ? (
              <button
                className="button button-outline btn-compact"
                type="button"
                disabled={batchRunning}
                onClick={() => { setDraftQuery(''); updateParams({ q: '', source: '', port: '', type: '', status: '', page: 1 }); }}
              >
                重置
              </button>
            ) : null}
            <button className="button button-secondary btn-compact" type="button" disabled={versionsQuery.isFetching || batchRunning} onClick={() => void versionsQuery.refetch()}>
              <RefreshCw className={versionsQuery.isFetching ? 'spin' : undefined} size={14} aria-hidden="true" />刷新
            </button>
          </>
        )}
      >
        <label className="field inline-field">
          <span>下级来源</span>
          <select value={sourceId} onChange={(event) => updateParams({ source: event.target.value, port: '', page: 1 })}>
            <option value="">全部来源</option>
            {(sourcesQuery.data ?? []).map((source) => <option key={source.id} value={source.id}>{source.name || source.id}</option>)}
          </select>
        </label>
        <label className="field inline-field">
          <span>串口</span>
          <select value={portId} onChange={(event) => updateParams({ port: event.target.value, page: 1 })}>
            <option value="">全部串口</option>
            {portId && !ports.some(([id]) => id === portId) ? <option value={portId}>{portId}</option> : null}
            {ports.map(([id, name]) => <option key={id} value={id}>{name}</option>)}
          </select>
        </label>
        <label className="field inline-field">
          <span>配置类型</span>
          <select value={moduleType} onChange={(event) => updateParams({ type: event.target.value, page: 1 })}>
            <option value="">全部类型</option>
            <option value="domestic">国产</option>
            <option value="legacy_russian">俄供</option>
            <option value="unknown">未配置</option>
          </select>
        </label>
        <label className="field inline-field">
          <span>状态</span>
          <select value={status} onChange={(event) => updateParams({ status: event.target.value, page: 1 })}>
            <option value="">全部状态</option>
            <option value="success">版本有效</option>
            <option value="mismatch">类型不一致</option>
            <option value="failed">查询失败</option>
            <option value="stale">数据已过期</option>
            <option value="offline_cached">离线缓存</option>
          </select>
        </label>
      </FilterBar>

      <section className="table-panel content-panel">
        <div className={`panel-heading device-version-panel-head${selected.size > 0 ? ' is-selecting' : ''}`}>
          <div className="device-version-batch-group">
            <span>已选择 <strong>{selected.size}</strong> 个站点{selected.size !== selectedOnPage.length ? `（当前页 ${selectedOnPage.length} 个）` : ''}</span>
            <button className="button button-outline btn-compact" type="button" disabled={inventoryUnavailable || selectableForType.length === 0 || batchRunning} title={selected.size > 0 && selectableForType.length === 0 ? '只有在线且支持版本管理的站点可以设置类型' : undefined} onClick={() => { setDialogNeedsReview(false); setTypeTargets(selectableForType); setNextType('domestic'); setTypeConfirmed(false); }}>批量设置类型</button>
            <button className="button button-primary btn-compact" type="button" disabled={inventoryUnavailable || selectableDomestic.length === 0 || batchRunning} title={selected.size > 0 && selectableDomestic.length === 0 ? '只有在线、启用且已配置为国产的站点可以查询' : undefined} onClick={() => { setDialogNeedsReview(false); setQueryTargets(selectableDomestic); setQueryConfirmed(false); }}>查询国产版本{selectableDomestic.length ? ` (${selectableDomestic.length})` : ''}</button>
            <button className="button button-secondary btn-compact" type="button" disabled={selected.size === 0 || batchRunning} onClick={() => setSelected(new Map())}>清除选择</button>
          </div>
          {versionsQuery.data ? (
            <p className={`version-snapshot-meta${versionsQuery.isError ? ' text-warning' : ''}`} role="status">
              版本列表最近成功读取：{formatDateTime(new Date(versionsQuery.dataUpdatedAt).toISOString())}
              {versionsQuery.isError ? ' · 以下是上次成功快照，不代表当前在线状态；选择、设置类型和版本查询已锁定。成功刷新后请重新核对目标。' : ''}
            </p>
          ) : null}
        </div>
        {versionsQuery.error ? versionsQuery.data ? <InlineNotice tone="warning"><p role="alert"><strong>版本列表刷新失败，保留上次成功快照</strong>。{apiErrorMessage(versionsQuery.error)}<button className="table-link" type="button" disabled={versionsQuery.isFetching} onClick={() => void versionsQuery.refetch()}>重试读取</button></p></InlineNotice> : <ErrorState error={versionsQuery.error} title="无法读取设备版本" onRetry={() => void versionsQuery.refetch()} /> : null}
        {versionsQuery.isPending && !versionsQuery.data ? <LoadingState label="正在读取全部下级设备版本…" /> : !versionsQuery.data ? null : rows.length === 0 ? <EmptyState title="没有匹配的设备版本" description={params.query || sourceId || portId || moduleType || status ? '请调整搜索或筛选条件。' : '新版下级连接并完成站点发现后，设备会显示在这里。'} /> : (
          <>
            <div className="table-scroll table-scroll-frame">
              <table className="data-table responsive-table device-version-table">
                <thead>
                  <tr>
                    <th className="selection-column"><input type="checkbox" aria-label="选择当前页全部站点" checked={allPageSelected} disabled={inventoryUnavailable || batchRunning || selectableRows.length === 0} onChange={(event) => setSelected((previous) => togglePage(previous, selectableRows, event.target.checked))} /></th>
                    <th>下级</th>
                    <th>串口 / 站点</th>
                    <th>模块类型</th>
                    <th>版本</th>
                    <th>状态</th>
                    <th>最后查询</th>
                    <th>操作</th>
                  </tr>
                </thead>
                <tbody>
                  {rows.map((row) => {
                    const key = versionKey(row);
                    const operation = rowOperations.get(key);
                    const queryDisabledReason = inventoryUnavailable ? '版本列表刷新失败，请成功刷新后重新核对目标' : queryDisabled(row);
                    const abnormal = isAbnormalVersion(row);
                    const rowTone = versionRowTone(row);
                    const rowClassName = [
                      'virtual-row',
                      rowTone ? `health-row health-row-${rowTone}` : '',
                      selected.has(key) ? 'selected-row' : '',
                    ].filter(Boolean).join(' ');
                    const showInlineDisabledReason = row.configuredModuleType === 'domestic' && row.sourceOnline && !inventoryUnavailable && Boolean(queryDisabledReason);
                    return (
                      <tr key={key} className={rowClassName}>
                        <td data-label="选择" className="selection-column"><input type="checkbox" aria-label={`选择 ${row.sourceName || row.sourceId} ${row.portId} ${row.deviceName || row.deviceId}`} checked={selected.has(key)} disabled={inventoryUnavailable || batchRunning || !row.versionSupported || !row.stationRevision || !row.sourceOnline} title={inventoryUnavailable ? queryDisabledReason : !row.versionSupported ? '此下级不支持设备版本管理' : !row.stationRevision ? '等待下级返回站点版本状态' : !row.sourceOnline ? '下级来源离线' : undefined} onChange={(event) => setSelected((previous) => toggleRow(previous, row, event.target.checked))} /></td>
                        <td data-label="下级"><strong>{row.sourceName || row.sourceId}</strong><span className="sub-cell mono">{row.sourceId}</span>{!row.sourceOnline ? <span className="sub-cell text-warning">下级离线</span> : null}</td>
                        <td data-label="串口 / 站点"><strong className="mono">{row.portName || row.portId}</strong>{row.portName && row.portName !== row.portId ? <span className="sub-cell mono">{row.portId}</span> : null}<span className="sub-cell">{row.deviceName || '站点'} · <span className="mono">{row.deviceId}</span></span>{row.sourceOnline && !row.communicationOK ? <span className="sub-cell text-warning">站点通信未确认</span> : null}</td>
                        <td data-label="模块类型">
                          <div className="version-type-configured">
                            <span>配置：</span>
                            <span className={`pill-badge ${row.configuredModuleType === 'domestic' ? 'pill-blue' : 'pill-neutral'}`}>{moduleTypeLabel(row.configuredModuleType)}</span>
                          </div>
                          <span className={row.typeMismatch ? 'sub-cell version-mismatch-tag' : 'sub-cell'}>实测：{moduleTypeLabel(row.detectedModuleType, true)}{row.typeMismatch ? ' · 不一致' : ''}</span>
                        </td>
                        <td data-label="版本"><span className="version-pair"><b>通信</b><VersionValue value={row.communicationModuleVersion} raw={row.communicationModuleVersionRaw} /></span><span className="version-pair"><b>PLC</b><VersionValue value={row.plcVersion} raw={row.plcVersionRaw} /></span></td>
                        <td data-label="状态"><VersionState row={row} />{row.versionPayload ? <span className="sub-cell version-payload">载荷：{row.versionPayload}</span> : null}{row.lastVersionError ? <span className="sub-cell text-bad version-error">{humanizeTechnicalMessage(row.lastVersionError)}</span> : null}</td>
                        <td data-label="最后查询"><span className="mono">{formatDateTime(row.lastVersionAttemptAt)}</span>{row.lastVersionSuccessAt && row.lastVersionSuccessAt !== row.lastVersionAttemptAt ? <span className="sub-cell">最近成功：<span className="mono">{formatDateTime(row.lastVersionSuccessAt)}</span></span> : null}</td>
                        <td data-label="操作">
                          <div className="device-version-actions">
                            <button className="button button-outline btn-compact" type="button" disabled={inventoryUnavailable || !row.versionSupported || !row.stationRevision || !row.sourceOnline || batchRunning} title={inventoryUnavailable ? queryDisabledReason : !row.versionSupported ? '此下级不支持设备版本管理' : !row.stationRevision ? '等待下级返回站点版本状态' : !row.sourceOnline ? '下级来源离线' : undefined} onClick={() => { setDialogNeedsReview(false); setTypeTargets([row]); setNextType(row.configuredModuleType); setTypeConfirmed(false); }}>设置类型</button>
                            <button className="button button-secondary btn-compact" type="button" disabled={Boolean(queryDisabledReason) || batchRunning} title={queryDisabledReason} onClick={() => { setDialogNeedsReview(false); setQueryTargets([row]); setQueryConfirmed(false); }}>查询版本</button>
                            {abnormal ? <Link className="button button-outline btn-compact" to={`/sources?operations=${encodeURIComponent(row.sourceId)}`}>下级运维</Link> : null}
                          </div>
                          {showInlineDisabledReason ? <span className="sub-cell operation-disabled-reason">{queryDisabledReason}</span> : null}
                          {operation ? <RowOperationStatus operation={operation} /> : null}
                        </td>
                      </tr>
                    );
                  })}
                </tbody>
              </table>
            </div>
            <Pagination onPageSizeChange={(size) => updateParams({ size, page: 1 })} page={versionsQuery.data?.page ?? page} pageSize={versionsQuery.data?.pageSize ?? PAGE_SIZE} total={versionsQuery.data?.total ?? 0} onPageChange={(nextPage) => updateParams({ page: nextPage })} />
          </>
        )}
        {!versionsQuery.error && versionsQuery.data && !rows.length ? <Pagination onPageSizeChange={(size) => updateParams({ size, page: 1 })} page={page} pageSize={PAGE_SIZE} total={versionsQuery.data.total} onPageChange={(nextPage) => updateParams({ page: nextPage })} /> : null}
      </section>

      <Modal open={typeTargets.length > 0} tone={nextType === 'domestic' ? 'warning' : 'default'} title={typeTargets.length === 1 ? '设置站点模块类型' : `批量设置 ${typeTargets.length} 个站点`} description="类型保存到物理站点，不影响 OPC 分组或当前选源。" onClose={closeTypeDialog} footer={<><button className="button button-secondary" type="button" disabled={batchRunning} onClick={closeTypeDialog}>取消</button><button className="button button-primary" type="button" disabled={dialogBlocked || typeRevisionConflicts.length > 0 || batchRunning || (nextType === 'domestic' && !typeConfirmed)} onClick={() => void execute(typeTargets, 'set_type', nextType).finally(closeTypeDialog)}>{batchRunning ? '正在保存…' : '确认保存'}</button></>}>
        {dialogBlocked ? <InlineNotice tone="warning">版本列表未能保持有效读取，原确认已失效。请成功刷新后取消并重新打开操作，核对最新目标。</InlineNotice> : null}
        {typeRevisionConflicts.length > 0 ? <InlineNotice tone="warning">同一来源（{typeRevisionConflicts.join('、')}）的已选站点对应不同配置版本，无法合并批量提交。请刷新列表并重新选择后再核对提交。</InlineNotice> : null}
        <label className="field"><span>模块类型</span><select value={nextType} disabled={batchRunning} onChange={(event) => { setNextType(event.target.value as ModuleType); setTypeConfirmed(false); }}><option value="unknown">未配置（不发送版本请求）</option><option value="legacy_russian">俄供原模块（不发送版本请求）</option><option value="domestic">国产自研模块</option></select></label>
        {nextType === 'domestic' ? <InlineNotice tone="warning">保存为国产后，下级会在安全轮询点主动查询一次版本号；同一串口仍保持严格串行。</InlineNotice> : <InlineNotice>未知和俄供类型不会发送地址 50 10 的版本查询。</InlineNotice>}
        {nextType === 'domestic' ? <label className="operations-check"><input type="checkbox" checked={typeConfirmed} onChange={(event) => setTypeConfirmed(event.target.checked)} />我确认这些站点为国产模块，并允许下级发送一次版本请求</label> : null}
        <TargetPreview rows={typeTargets} />
      </Modal>

      <Modal open={queryTargets.length > 0} tone="warning" title={queryTargets.length === 1 ? '查询设备版本' : `查询 ${queryTargets.length} 个国产站点`} description="请求会插入正常轮询之间，不会并发占用同一物理串口。" onClose={closeQueryDialog} footer={<><button className="button button-secondary" type="button" disabled={batchRunning} onClick={closeQueryDialog}>取消</button><button className="button button-primary" type="button" disabled={dialogBlocked || queryRevisionConflicts.length > 0 || !queryConfirmed || batchRunning} onClick={() => void execute(queryTargets, 'query').finally(closeQueryDialog)}>{batchRunning ? '正在查询…' : '开始查询'}</button></>}>
        {dialogBlocked ? <InlineNotice tone="warning">版本列表未能保持有效读取，原确认已失效。请成功刷新后取消并重新打开操作，核对最新目标。</InlineNotice> : null}
        {queryRevisionConflicts.length > 0 ? <InlineNotice tone="warning">同一来源（{queryRevisionConflicts.join('、')}）的已选站点对应不同配置版本，无法合并批量提交。请刷新列表并重新选择后再核对提交。</InlineNotice> : null}
        <InlineNotice tone="warning">查询使用现场串口。单站超时不会自动重试，最后成功版本会保留并标记过期。</InlineNotice>
        <label className="operations-check"><input type="checkbox" checked={queryConfirmed} onChange={(event) => setQueryConfirmed(event.target.checked)} />我确认对所选国产站点发送版本查询</label>
        <TargetPreview rows={queryTargets} />
      </Modal>
    </div>
  );
}

function VersionSummary({
  summary,
  loading,
  activeType,
  activeStatus,
  disabled,
  onQuickFilter,
}: {
  summary?: DeviceVersionSummary;
  loading: boolean;
  activeType: ModuleType | '';
  activeStatus: string;
  disabled: boolean;
  onQuickFilter: (next: { type?: string; status?: string }) => void;
}) {
  const items: Array<{
    label: string;
    value: number | undefined;
    tone?: 'warning' | 'bad';
    active: boolean;
    nextFilter: { type: string; status: string };
  }> = [
    { label: '设备总数', value: summary?.total, active: !activeType && !activeStatus, nextFilter: { type: '', status: '' } },
    { label: '国产配置', value: summary?.domestic, active: activeType === 'domestic' && !activeStatus, nextFilter: { type: activeType === 'domestic' && !activeStatus ? '' : 'domestic', status: '' } },
    { label: '俄供配置', value: summary?.legacyRussian, active: activeType === 'legacy_russian' && !activeStatus, nextFilter: { type: activeType === 'legacy_russian' && !activeStatus ? '' : 'legacy_russian', status: '' } },
    { label: '未配置', value: summary?.unknown, active: activeType === 'unknown' && !activeStatus, nextFilter: { type: activeType === 'unknown' && !activeStatus ? '' : 'unknown', status: '' } },
    { label: '类型不一致', value: summary?.mismatch, tone: (summary?.mismatch ?? 0) > 0 ? 'bad' : undefined, active: activeStatus === 'mismatch' && !activeType, nextFilter: { type: '', status: activeStatus === 'mismatch' && !activeType ? '' : 'mismatch' } },
    { label: '查询失败', value: summary?.failed, tone: (summary?.failed ?? 0) > 0 ? 'bad' : undefined, active: activeStatus === 'failed' && !activeType, nextFilter: { type: '', status: activeStatus === 'failed' && !activeType ? '' : 'failed' } },
    { label: '离线缓存', value: summary?.offlineCached, tone: (summary?.offlineCached ?? 0) > 0 ? 'warning' : undefined, active: activeStatus === 'offline_cached' && !activeType, nextFilter: { type: '', status: activeStatus === 'offline_cached' && !activeType ? '' : 'offline_cached' } },
  ];
  const lowerSoftware = summary?.lowerSoftwareVersions ?? [];
  return (
    <div className="device-version-summary-area">
      <section className="device-version-summary" aria-label="设备版本汇总">
        {items.map((item) => (
          <button
            key={item.label}
            type="button"
            className={`version-kpi-cell${item.active ? ' is-active' : ''}`}
            aria-pressed={item.active}
            disabled={disabled}
            data-tone={item.tone}
            onClick={() => onQuickFilter(item.nextFilter)}
          >
            <span>{item.label}</span>
            <strong>{loading && item.value === undefined ? '—' : (item.value ?? 0).toLocaleString('zh-CN')}</strong>
          </button>
        ))}
      </section>
      <section className="lower-software-summary" aria-label="下级软件版本">
        <div className="lower-software-heading">
          <span>下级软件版本</span>
          {lowerSoftware.length > 1 ? (
            <span className="pill-badge pill-warning version-multi-badge">多版本并存</span>
          ) : (
            <small>按来源去重</small>
          )}
        </div>
        <div className="lower-software-list">
          {loading && !summary ? (
            <span className="text-muted">正在读取…</span>
          ) : lowerSoftware.length ? (
            lowerSoftware.map((item) => (
              <div className="lower-software-item" key={`${item.softwareVersion}\u0000${item.buildCommit}`}>
                <strong>{item.softwareVersion || '版本未知'}</strong>
                <code title={item.buildCommit}>{item.buildCommit ? item.buildCommit.slice(0, 8) : '无构建提交'}</code>
                <span>{item.sourceCount.toLocaleString('zh-CN')} 个来源</span>
              </div>
            ))
          ) : (
            <span className="text-muted">尚未获取下级软件版本</span>
          )}
        </div>
      </section>
    </div>
  );
}

function VersionValue({ value, raw }: { value?: string; raw?: number }) {
  if (!value && raw === undefined) return <span className="text-muted">—</span>;
  return (
    <>
      <strong className="mono">{value || '—'}</strong>
      {raw !== undefined ? <code className="version-raw">0x{raw.toString(16).padStart(4, '0').toUpperCase()}</code> : null}
    </>
  );
}

function VersionState({ row }: { row: DeviceVersion }) {
  if (!row.versionSupported) return <StatusBadge state="unknown" label="下级版本功能不支持" compact />;
  if (!row.stationRevision) return <StatusBadge state="unknown" label="等待版本状态" compact />;
  if (row.typeMismatch) return <StatusBadge state="bad" label="类型不一致" compact />;
  if (!row.sourceOnline && row.cached) return <StatusBadge state="warning" label="离线缓存" compact />;
  if (row.stale) return <StatusBadge state="warning" label="已过期" compact />;
  const state = row.versionState.toLowerCase();
  if (state.includes('fail') || state.includes('error') || state.includes('timeout')) return <StatusBadge state="bad" label="查询失败" compact />;
  if (row.configuredModuleType === 'legacy_russian') return <StatusBadge state="unknown" label="俄供·不查询" compact />;
  if (row.configuredModuleType === 'unknown') return <StatusBadge state="unknown" label="未配置" compact />;
  if (row.communicationModuleVersion || row.plcVersion) return <StatusBadge state="good" label="版本有效" compact />;
  return <StatusBadge state="unknown" label="等待首查" compact />;
}

function RowOperationStatus({ operation }: { operation: RowOperation }) {
  return <span className={`device-version-operation operation-${operation.state}`}>{operation.state === 'success' ? <CheckCircle2 size={12} aria-hidden="true" /> : operation.state === 'error' ? <XCircle size={12} aria-hidden="true" /> : operation.state === 'running' ? <RefreshCw className="spin" size={12} aria-hidden="true" /> : null}{humanizeTechnicalMessage(operation.message)}</span>;
}

function TargetPreview({ rows }: { rows: DeviceVersion[] }) {
  return (
    <div className="device-version-targets">
      <strong>操作目标</strong>
      <ul>
        {rows.slice(0, 8).map((row) => (
          <li key={versionKey(row)}>
            <span>{row.sourceName || row.sourceId}</span>
            {' · '}
            <span className="mono">{row.portName || row.portId}</span>
            {' · '}
            <span>{row.deviceName || row.deviceId}</span>
          </li>
        ))}
      </ul>
      {rows.length > 8 ? <span>另有 {rows.length - 8} 个站点</span> : null}
    </div>
  );
}

function moduleTypeLabel(type: ModuleType, detected = false): string {
  if (type === 'domestic') return '国产';
  if (type === 'legacy_russian') return '俄供';
  return detected ? '未检测' : '未配置';
}

function parseModuleType(value: string | null): ModuleType | '' {
  return value === 'domestic' || value === 'legacy_russian' || value === 'unknown' ? value : '';
}

function queryDisabled(row: DeviceVersion): string | undefined {
  if (!row.versionSupported) return '此下级不支持设备版本管理';
  if (!row.stationRevision) return '等待下级返回站点版本状态';
  if (row.configuredModuleType !== 'domestic') return '必须先将站点明确配置为国产模块';
  if (!row.sourceOnline) return '下级来源离线';
  if (!row.portEnabled) return '串口已停用';
  if (!row.portAppliedEnabled) return '串口启用设置尚未应用';
  if (!row.portOpen) return '串口尚未打开';
  if (!row.deviceReadEnabled) return '站点已停读';
  if (!row.appliedDeviceReadEnabled) return '站点恢复读取设置尚未应用';
  if (row.controlPending || row.pendingCommands > 0) return '串口存在待处理控制或命令';
  return undefined;
}

function canQueryVersion(row: DeviceVersion): boolean {
  return !queryDisabled(row);
}

function versionKey(row: DeviceVersion): string {
  return `${row.sourceId}\u0000${row.portId}\u0000${row.deviceId}`;
}

function uniqueVersions(rows: DeviceVersion[]): DeviceVersion[] {
  return [...new Map(rows.map((row) => [versionKey(row), row])).values()];
}

function mismatchedRevisionSources(rows: DeviceVersion[]): string[] {
  const seen = new Map<string, { stationRevision: string; sourceRevision: number; label: string }>();
  const mismatched = new Set<string>();
  for (const row of uniqueVersions(rows)) {
    const existing = seen.get(row.sourceId);
    if (!existing) {
      seen.set(row.sourceId, { stationRevision: row.stationRevision, sourceRevision: row.sourceRevision, label: row.sourceName || row.sourceId });
    } else if (existing.stationRevision !== row.stationRevision || existing.sourceRevision !== row.sourceRevision) {
      mismatched.add(existing.label);
    }
  }
  return [...mismatched];
}

function toggleRow(previous: Map<string, DeviceVersion>, row: DeviceVersion, checked: boolean): Map<string, DeviceVersion> {
  const next = new Map(previous);
  if (checked) next.set(versionKey(row), row);
  else next.delete(versionKey(row));
  return next;
}

function togglePage(previous: Map<string, DeviceVersion>, rows: DeviceVersion[], checked: boolean): Map<string, DeviceVersion> {
  const next = new Map(previous);
  for (const row of rows) {
    if (checked) next.set(versionKey(row), row);
    else next.delete(versionKey(row));
  }
  return next;
}

function findStationVersion(snapshot: AcquisitionSnapshot, row: DeviceVersion) {
  return snapshot.ports.find((port) => port.port_id === row.portId)?.devices.find((device) => device.device_id === row.deviceId);
}

export async function runWithConcurrency(jobs: Array<() => Promise<void>>, concurrency: number): Promise<void> {
  let cursor = 0;
  const worker = async () => {
    while (cursor < jobs.length) {
      const index = cursor;
      cursor += 1;
      await jobs[index]();
    }
  };
  await Promise.all(Array.from({ length: Math.min(Math.max(1, concurrency), jobs.length) }, worker));
}

function exportVersionCsv(rows: DeviceVersion[]) {
  const headings = ['下级来源', 'RCD版本', '构建提交', '串口', '站点', '配置类型', '实测类型', '通信模块版本', '通信模块原始值', 'PLC版本', 'PLC原始值', '状态', '最后查询', '最后成功', '错误'];
  const records = rows.map((row) => [row.sourceId, row.rcdSoftwareVersion, row.rcdBuildCommit, row.portId, row.deviceName || row.deviceId, moduleTypeLabel(row.configuredModuleType), moduleTypeLabel(row.detectedModuleType, true), row.communicationModuleVersion, rawVersion(row.communicationModuleVersionRaw), row.plcVersion, rawVersion(row.plcVersionRaw), row.versionState, row.lastVersionAttemptAt, row.lastVersionSuccessAt, row.lastVersionError]);
  downloadCsv(`rcd-device-versions-${new Date().toISOString().slice(0, 10)}.csv`, [headings, ...records]);
}

function rawVersion(value?: number): string {
  return value === undefined ? '' : `0x${value.toString(16).padStart(4, '0').toUpperCase()}`;
}
