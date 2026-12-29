import { useState } from 'react';
import { Link } from 'react-router-dom';
import { useSources } from '../../api/queries';
import { useLowerLogs } from '../../api/lowerLogs';
import { CopyTextButton } from '../../components/CopyTextButton';
import { EmptyState, ErrorState, LoadingState } from '../../components/PageState';
import { Pagination } from '../../components/Pagination';
import { formatDateTime } from '../../lib/format';
import { evidenceLabel, resendCount } from './commandEvidence';

interface Summary {
  schema_version: number; ack_id: string | null; port_id: string; device_id: string;
  request: string; request_truncated: boolean; request_bytes: number;
  sent_count: number; attempt_count: number; max_attempts: number;
  result: string; last_error: string; duration_ms: number;
  failure_count: number; failures: { attempt: number; reason: string }[];
}

export function parseCommandSummary(message: string): Summary | undefined {
  try {
    const value = JSON.parse(message) as Summary;
    if (value?.schema_version !== 1 || !Number.isInteger(value.sent_count) || value.sent_count < 0 ||
      !Number.isInteger(value.attempt_count) || value.attempt_count < value.sent_count ||
      !Number.isInteger(value.max_attempts) || value.max_attempts < value.attempt_count ||
      typeof value.port_id !== 'string' || typeof value.device_id !== 'string' || typeof value.request !== 'string' ||
      typeof value.request_truncated !== 'boolean' || !Number.isSafeInteger(value.request_bytes) || value.request_bytes < 0 ||
      typeof value.last_error !== 'string' || !Number.isSafeInteger(value.duration_ms) || value.duration_ms < 0 ||
      !Number.isInteger(value.failure_count) || value.failure_count < 0 ||
      (value.ack_id !== null && typeof value.ack_id !== 'string') ||
      !['received', 'failed', 'expired', 'interrupted'].includes(value.result) ||
      !Array.isArray(value.failures) || value.failures.length > 8 || value.failure_count < value.failures.length ||
      value.failures.some((failure) => !failure || !Number.isInteger(failure.attempt) || failure.attempt < 0 || typeof failure.reason !== 'string')) return undefined;
    return value;
  } catch { return undefined; }
}

export default function SerialCommandAttempts() {
  const sources = useSources();
  const [selected, setSelected] = useState('');
  const sourceId = selected || sources.data?.[0]?.id || '';
  const [filter, setFilter] = useState<'all' | 'retried' | 'three'>('retried');
  const [page, setPage] = useState(1);
  const [pageSize, setPageSize] = useState(25);
  const logs = useLowerLogs({ sourceId, commandAttempts: filter, page, pageSize });

  return (
    <section className="table-panel content-panel serial-command-attempts" aria-label="串口发送明细">
      <div className="panel-heading">
        <div className="panel-heading-main">
          <h2>串口发送明细</h2>
          <p className="panel-subtitle">下级独立实发记录，与上方审计独立；无记录不代表没有补发；ACK 仅确认通信，不代表已核实设备动作反馈。</p>
        </div>
        {sourceId ? (
          <Link to={`/lower-logs?source=${encodeURIComponent(sourceId)}`}>查看该来源原始日志</Link>
        ) : null}
      </div>
      <div className="filter-bar serial-attempts-bar">
        <div className="filter-bar-fields">
          <label className="field inline-field">
            <span>明细来源</span>
            <select value={sourceId} onChange={(event) => { setSelected(event.target.value); setPage(1); }}>
              {!sourceId ? <option value="">请选择来源</option> : null}
              {(sources.data ?? []).map((source) => (
                <option key={source.id} value={source.id}>{source.name || source.id}</option>
              ))}
            </select>
          </label>
          <label className="field inline-field">
            <span>发送情况</span>
            <select value={filter} onChange={(event) => { setFilter(event.target.value as typeof filter); setPage(1); }}>
              <option value="retried">发生补发（至少 2 次）</option>
              <option value="three">发送至少 3 次</option>
              <option value="all">全部发送结果</option>
            </select>
          </label>
        </div>
        <div className="filter-bar-actions">
          <button type="button" className="button button-secondary btn-compact" disabled={!sourceId} onClick={() => void logs.refetch()}>
            刷新发送明细
          </button>
        </div>
      </div>
      {sources.isError ? (
        <ErrorState error={sources.error} onRetry={() => void sources.refetch()} />
      ) : sources.isLoading || (sourceId && logs.isLoading) ? (
        <LoadingState />
      ) : logs.isError ? (
        <ErrorState error={logs.error} onRetry={() => void logs.refetch()} />
      ) : !sourceId ? (
        <EmptyState title="请先配置下级来源" />
      ) : (
        <>
          {logs.data?.items.length ? (
            <div className="table-scroll table-scroll-frame serial-attempts-scroll">
              <table className="data-table responsive-table serial-attempts-table">
                <thead>
                  <tr>
                    <th>结束时间</th>
                    <th>串口 / 站点</th>
                    <th>下级命令编号</th>
                    <th>命令报文</th>
                    <th>发送 / 补发</th>
                    <th>最终结果</th>
                    <th>补发原因 / 错误</th>
                    <th className="align-right">耗时</th>
                  </tr>
                </thead>
                <tbody>
                  {logs.data.items.map((event) => {
                    const value = parseCommandSummary(event.message);
                    if (!value) {
                      return (
                        <tr key={`${event.bootId}:${event.sequence}`}>
                          <td colSpan={8}>无法解析发送明细，请查看原始日志。</td>
                        </tr>
                      );
                    }
                    const retried = value.sent_count > 1;
                    const succeeded = value.result === 'received';
                    const resultText = succeeded
                      ? retried
                        ? '补发后成功（ACK）'
                        : '首次成功（ACK）'
                      : value.result === 'expired'
                        ? '执行期限已到'
                        : value.result === 'interrupted'
                          ? '执行中断，结果未知'
                          : '未获得成功确认';
                    return (
                      <tr key={`${event.bootId}:${event.sequence}`} className={!succeeded ? 'health-row health-row-bad' : undefined}>
                        <td data-label="结束时间" className="mono">{formatDateTime(event.timestamp)}</td>
                        <td data-label="串口 / 站点">
                          <span className="mono">{value.port_id}</span>
                          <span className="sub-cell">站点 <span className="mono">{value.device_id}</span></span>
                        </td>
                        <td data-label="下级命令编号" title={`来源 ${sourceId}；启动 ${event.bootId}；事件 ${event.sequence}`}>
                          <span className="command-id-inline">
                            <span className="mono">{value.ack_id ?? '无编号'}</span>
                            {value.ack_id ? <CopyTextButton value={value.ack_id} label="复制下级命令编号" /> : null}
                          </span>
                          <span className="sub-cell">启动：<span className="mono">{event.bootId}</span></span>
                        </td>
                        <td data-label="命令报文">
                          <code className="command-payload">{value.request}</code>
                          {value.request_truncated ? <span className="sub-cell">仅前 256 字节 / 共 {value.request_bytes} 字节</span> : null}
                        </td>
                        <td data-label="发送 / 补发" className={retried ? 'text-warning' : ''}>
                          <strong>发送 {value.sent_count} 次 · 补发 {resendCount(value.sent_count)} 次</strong>
                          <span className="sub-cell">尝试 {value.attempt_count} / 上限 {value.max_attempts} 次</span>
                        </td>
                        <td data-label="最终结果">
                          <span className={`status-badge status-compact ${succeeded ? 'status-good' : 'status-bad cmd-state-bad'}`}>
                            <i className="status-badge-dot" aria-hidden="true" />
                            {resultText}
                          </span>
                        </td>
                        <td data-label="补发原因 / 错误">
                          {value.failures.map((failure, index) => (
                            <span className="sub-cell" key={index}>第 {failure.attempt} 次：{evidenceLabel(failure.reason)}</span>
                          ))}
                          {value.failure_count > value.failures.length ? (
                            <span className="sub-cell">共 {value.failure_count} 次异常，仅保留最后 8 次</span>
                          ) : null}
                          {!value.failures.length ? '—' : null}
                        </td>
                        <td data-label="耗时" className="mono align-right">{value.duration_ms} ms</td>
                      </tr>
                    );
                  })}
                </tbody>
              </table>
            </div>
          ) : (
            <EmptyState
              title="暂无符合条件的串口发送明细"
              description="旧下级不提供次数。请确认下级已更新并启用日志推送，或选择“全部发送结果”。"
            />
          )}
          <p className="serial-attempts-footnote">
            发送 3 次 = 首次发送 + 补发 2 次；收到 ACK 即结束，不会凑次数继续发送。需新版下级启用 HTTP 日志推送，明细在命令结束后上报，受日志保留周期与推送容量限制，历史命令不补算次数。
          </p>
          <Pagination
            page={page}
            pageSize={pageSize}
            total={logs.data?.total ?? 0}
            onPageChange={setPage}
            onPageSizeChange={(size) => { setPageSize(size); setPage(1); }}
          />
        </>
      )}
    </section>
  );
}
