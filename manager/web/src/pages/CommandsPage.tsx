import { useEffect, useMemo, useState } from 'react';
import { Download, RefreshCw } from 'lucide-react';
import { useSearchParams } from 'react-router-dom';
import { apiErrorMessage, downloadFromApi, queryString } from '../api/client';
import { useCommands, useGroups, useSources } from '../api/queries';
import { FilterBar } from '../components/FilterBar';
import { EmptyState, ErrorState, LoadingState } from '../components/PageState';
import { PageHeader } from '../components/PageHeader';
import { Pagination, readPageSize } from '../components/Pagination';
import CommandAuditHealth from '../features/commands/CommandAuditHealth';
import CommandRow from '../features/commands/CommandRow';
import CommandTraceDrawer from '../features/commands/CommandTraceDrawer';
import SerialCommandAttempts from '../features/commands/SerialCommandAttempts';
import { sourceHasGroup } from '../lib/sourceGroups';
import './CommandsPage.css';

export default function CommandsPage() {
  const [detailId, setDetailId] = useState('');
  const [params, setParams] = useSearchParams();
  const PAGE_SIZE = readPageSize(params, 50);
  const page = Math.max(1, Number(params.get('page') ?? 1) || 1);
  const query = params.get('q') ?? '';
  const groupId = params.get('group') ?? '';
  const sourceId = params.get('source') ?? '';
  const status = params.get('status') ?? '';
  const [draft, setDraft] = useState(query);
  const [exporting, setExporting] = useState(false);
  const [exportError, setExportError] = useState('');
  useEffect(() => setDraft(query), [query]);
  const groups = useGroups();
  const sources = useSources();
  const groupSources = useMemo(
    () => (sources.data ?? []).filter((source) => !groupId || sourceHasGroup(source, groupId)),
    [groupId, sources.data],
  );
  const listParams = { page, pageSize: PAGE_SIZE, query, groupId, sourceId, status };
  const commandsQuery = useCommands(listParams);
  const commands = commandsQuery.data?.items ?? [];
  const hasActiveFilters = Boolean(query || groupId || sourceId || status);

  const update = (next: Record<string, string | number | undefined>) => {
    const value = new URLSearchParams(params);
    for (const [key, item] of Object.entries(next)) {
      if (item === undefined || item === '' || (key === 'page' && item === 1)) value.delete(key);
      else value.set(key, String(item));
    }
    setDetailId('');
    setParams(value);
  };

  const resetFilters = () => {
    setDraft('');
    update({ q: '', group: '', source: '', status: '', page: 1 });
  };

  const handleExport = async () => {
    setExportError('');
    setExporting(true);
    try {
      await downloadFromApi(`/commands/export${queryString(listParams)}`, 'rcd-manager-commands.csv');
    } catch (reason) {
      setExportError(apiErrorMessage(reason));
    } finally {
      setExporting(false);
    }
  };

  return (
    <div className="page commands-page">
      <PageHeader
        title="命令记录"
        code="COMMANDS"
        description="写入成功表示已受理。设备 ACK 仅确认通信，实际动作请核对设备反馈。"
        actions={
          <button
            type="button"
            className="button button-small button-outline"
            disabled={exporting}
            onClick={() => void handleExport()}
          >
            <Download aria-hidden="true" size={14} />
            {exporting ? '正在导出…' : '导出筛选结果'}
          </button>
        }
      />
      <CommandAuditHealth />
      {exportError ? (
        <div className="inline-notice notice-error" role="alert">
          {exportError}
        </div>
      ) : null}

      <FilterBar
        className="commands-filter-bar"
        searchValue={draft}
        onSearchChange={setDraft}
        searchPlaceholder="搜索命令、来源、端口或 Session"
        onSubmit={() => update({ q: draft.trim(), page: 1 })}
        enableSlashShortcut
        actions={
          <>
            {hasActiveFilters ? (
              <button className="button button-secondary btn-compact" type="button" onClick={resetFilters}>
                重置
              </button>
            ) : null}
            <button className="button button-secondary btn-compact" type="button" onClick={() => void commandsQuery.refetch()}>
              <RefreshCw aria-hidden="true" size={14} />刷新
            </button>
          </>
        }
      >
        <label className="field inline-field">
          <span>分组</span>
          <select value={groupId} onChange={(event) => update({ group: event.target.value, source: '', page: 1 })}>
            <option value="">全部分组</option>
            {(groups.data ?? []).map((group) => (
              <option key={group.id} value={group.id}>{group.name || group.id}</option>
            ))}
          </select>
        </label>
        <label className="field inline-field">
          <span>来源</span>
          <select value={sourceId} onChange={(event) => update({ source: event.target.value, page: 1 })}>
            <option value="">全部来源</option>
            {sourceId && !groupSources.some((source) => source.id === sourceId) ? (
              <option value={sourceId}>{sourceId}</option>
            ) : null}
            {groupSources.map((source) => (
              <option key={source.id} value={source.id}>{source.name || source.id}</option>
            ))}
          </select>
        </label>
        <label className="field inline-field">
          <span>结果</span>
          <select value={status} onChange={(event) => update({ status: event.target.value, page: 1 })}>
            <option value="">全部结果</option>
            <option value="Queued">排队待发送</option>
            <option value="Waiting">等待响应</option>
            <option value="Received">成功</option>
            <option value="Failed">失败</option>
            <option value="TimedOut">超时</option>
          </select>
        </label>
      </FilterBar>

      <section className="table-panel content-panel command-audit-panel">
        <div className="panel-heading">
          <div className="panel-heading-inline">
            <h2>命令审计记录</h2>
            <span className="count-badge">{commandsQuery.data?.total ?? 0}</span>
          </div>
        </div>
        {commandsQuery.isError && commandsQuery.data ? (
          <p role="status" className="text-warning">
            刷新失败，当前保留上次读取的命令记录；可点击“刷新”重试。
          </p>
        ) : null}
        {commandsQuery.isLoading && !commandsQuery.data ? (
          <LoadingState />
        ) : commandsQuery.isError && !commandsQuery.data ? (
          <ErrorState error={commandsQuery.error} onRetry={() => void commandsQuery.refetch()} />
        ) : commands.length === 0 ? (
          <EmptyState
            title={hasActiveFilters ? '没有匹配的命令记录' : '暂无命令记录'}
            description="管理程序不会在这里提供主动发送命令的入口；命令只能由上级 OPC 客户端发起。"
          />
        ) : (
          <div className="table-scroll table-scroll-frame" aria-busy={commandsQuery.isFetching}>
            <table className="data-table responsive-table command-audit-table">
              <thead>
                <tr>
                  <th>开始时间</th>
                  <th>来源 / 串口</th>
                  <th>操作 / 目标</th>
                  <th>结果</th>
                  <th className="align-right">耗时</th>
                  <th>详情</th>
                </tr>
              </thead>
              <tbody>
                {commands.map((command) => (
                  <CommandRow
                    key={command.id}
                    command={command}
                    selected={detailId === command.id}
                    open={setDetailId}
                  />
                ))}
              </tbody>
            </table>
          </div>
        )}
        {commandsQuery.data ? (
          <Pagination
            onPageSizeChange={(size) => update({ size, page: 1 })}
            page={commandsQuery.data.page ?? page}
            pageSize={commandsQuery.data.pageSize ?? PAGE_SIZE}
            total={commandsQuery.data.total}
            onPageChange={(value) => update({ page: value })}
          />
        ) : null}
      </section>
      <SerialCommandAttempts />
      <CommandTraceDrawer id={detailId} onClose={() => setDetailId('')} />
    </div>
  );
}
