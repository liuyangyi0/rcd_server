import type { ReactNode } from 'react';
import { useQuery } from '@tanstack/react-query';
import { Link, useInRouterContext } from 'react-router-dom';
import { CopyTextButton } from '../../components/CopyTextButton';
import { normalizeCommand } from '../../api/normalizers';
import { humanizeTechnicalMessage, stateLabel, statusCodeLabel } from '../../lib/labels';
import { request } from '../../api/client';
import { Drawer } from '../../components/Drawer';
import { EmptyState, ErrorState, LoadingState } from '../../components/PageState';
import { formatDateTime } from '../../lib/format';
import type { CommandAudit } from '../../api/types';
import {
  attemptStageClass,
  commandStateBadgeClass,
  commandVerdictTone,
  evidenceLabel,
  managerCompleteStageClass,
  resendCount,
  snapshotStageClass,
} from './commandEvidence';
import './CommandRow.css';

function DrilldownLink({ to, className, children }: { to: string; className?: string; children: ReactNode }) {
  const inRouter = useInRouterContext();
  return inRouter ? <Link to={to} className={className}>{children}</Link> : <a href={`#${to}`} className={className}>{children}</a>;
}

export interface CommandTraceDetail {
  command: { id: string; source_id: string; port: string; state: string; request?: string; started_at?: string; finished_at?: string };
  trace?: {
    protocol: string;
    gateway_instance_id: string;
    boot_id: string;
    physical_port?: string;
    history_gap: boolean;
    persistence_pending?: boolean;
    persistence_error?: string;
    snapshot?: {
      phase: string;
      ack_id: string;
      accepted: boolean;
      started_at?: string;
      attempt_count?: number;
      sent_count?: number;
      audit_incomplete: boolean;
      error: string;
      updated_at: string;
      attempts?: { attempt: number; sent: boolean; result: string; at: string }[] | null;
    };
  };
}

type Snapshot = NonNullable<CommandTraceDetail['trace']>['snapshot'];

function RecordedTime({ at }: { at?: string }) {
  if (!at || at.startsWith('0001-01-01') || !Number.isFinite(Date.parse(at))) return <span>时间未提供</span>;
  const fraction = at.match(/\.\d+/)?.[0] ?? '';
  return <time dateTime={at} title={at}>{formatDateTime(at)}{fraction}</time>;
}

function ExecutionTimeline({ command, snapshot }: { command: CommandAudit; snapshot: Snapshot }) {
  const attempts = snapshot?.attempts ?? [];
  const calls = snapshot?.attempt_count;
  const sent = snapshot?.sent_count;
  const countsKnown = calls != null && sent != null && Number.isSafeInteger(calls) &&
    Number.isSafeInteger(sent) && sent >= 0 && calls >= sent;
  return (
    <section className="command-execution" aria-label="执行时间线">
      <h3>执行时间线</h3>
      <div className="command-clock-box">
        <div className="command-clock-head">
          <span>管理端记录</span>
          <span className="clock-domain-tag" aria-hidden="true">MGR CLOCK</span>
        </div>
        <ol className="command-stages" aria-label="管理端记录">
          <li className="stage-ok"><strong>管理端开始处理</strong><RecordedTime at={command.createdAt} /></li>
          {command.completedAt ? (
            <li className={managerCompleteStageClass(command.result)}><strong>管理端结束等待</strong><RecordedTime at={command.completedAt} /></li>
          ) : null}
        </ol>
      </div>
      {snapshot ? (
        <>
          <p className="command-counts">{countsKnown
            ? `已记录：调用发送 ${calls} 次，完整写出 ${sent} 次，补发 ${resendCount(sent)} 次。`
            : '下级发送次数未知。'}</p>
          <div className="command-clock-box">
            <div className="command-clock-head">
              <span>下级记录</span>
              <span className="clock-domain-tag" aria-hidden="true">GW CLOCK</span>
            </div>
            <ol className="command-stages" aria-label="下级记录">
              {snapshot.started_at ? (
                <li className="stage-ok"><strong>下级开始记录</strong><RecordedTime at={snapshot.started_at} /></li>
              ) : null}
              {attempts.map((attempt) => (
                <li key={attempt.attempt} className={attemptStageClass(attempt)}>
                  <strong>第 {attempt.attempt} 次 · {attempt.sent ? '完整写出' : '未确认完整写出'}</strong>
                  <span className="command-attempt-time">本次发送开始 <RecordedTime at={attempt.at} /></span>
                  <span>{evidenceLabel(attempt.result)}</span>
                </li>
              ))}
              <li className={snapshotStageClass(snapshot.phase)}>
                <strong>下级快照更新</strong><RecordedTime at={snapshot.updated_at} />
                <span>{evidenceLabel(snapshot.phase)}</span>
              </li>
            </ol>
          </div>
          {countsKnown && attempts.length < calls ? (
            <p className="text-warning">仅取得 {attempts.length} 条逐次记录，缺少的发送过程无法还原。</p>
          ) : null}
          <p className="text-muted">两端分别计时。收到 ACK 表示协议确认，不代表已经核实设备动作反馈。</p>
        </>
      ) : null}
    </section>
  );
}

export function CommandTraceBody({ detail }: { detail: CommandTraceDetail }) {
  const value = detail.trace?.snapshot;
  const command = normalizeCommand(detail.command);
  const verdictTone = commandVerdictTone(command, detail.trace);
  return (
    <>
      <section className={`command-verdict-card verdict-${verdictTone}`}>
        <div className="command-verdict-top">
          <span className={commandStateBadgeClass(command.result)}>
            <i className="status-badge-dot" aria-hidden="true" />
            {stateLabel(command.result)}
          </span>
          {command.durationMs != null ? <span className="command-verdict-duration mono">{command.durationMs} ms</span> : null}
          <div className="command-verdict-copy">
            <CopyTextButton value={detail.command.id} label="复制命令编号" />
          </div>
        </div>
        <div className="command-number">
          <span>命令编号 <code>{detail.command.id}</code></span>
        </div>
      </section>
      {command.sourceId ? (
        <div className="command-trace-links" aria-label="关联排障入口">
          <DrilldownLink className="button button-small button-outline btn-compact" to={`/points?source=${encodeURIComponent(command.sourceId)}&quality=bad`}>异常点位</DrilldownLink>
          <DrilldownLink className="button button-small button-outline btn-compact" to={`/lower-logs?source=${encodeURIComponent(command.sourceId)}`}>下级日志</DrilldownLink>
          <DrilldownLink className="button button-small button-outline btn-compact" to={`/sources?operations=${encodeURIComponent(command.sourceId)}`}>下级运维</DrilldownLink>
          <DrilldownLink className="button button-small button-outline btn-compact" to={`/communication?source=${encodeURIComponent(command.sourceId)}`}>串口通信</DrilldownLink>
        </div>
      ) : null}
      <dl className="command-trace-meta">
        <div>
          <dt>来源 / 串口</dt>
          <dd>
            {command.sourceId} · {detail.trace?.physical_port || command.port}
          </dd>
        </div>
        <div>
          <dt>分组 / 目标</dt>
          <dd>
            {command.groupId || '—'} · {command.nodeId || '—'}
          </dd>
        </div>
        <div>
          <dt>协议状态</dt>
          <dd>{command.statusCode ? statusCodeLabel(command.statusCode) : '—'}</dd>
        </div>
      </dl>
      {detail.command.state === 'TimedOut' && value?.phase === 'AckReceived' ? (
        <p className="inline-notice notice-warning command-late-ack">管理端原请求已超时；随后确认下级收到 ACK。原超时结果保留。</p>
      ) : null}
      {detail.trace?.persistence_pending ? (
        <p role="status" className="inline-notice notice-warning">
          管理端审计等待补存，后台仅补记录，不会重发命令。{detail.trace.persistence_error}
        </p>
      ) : null}
      {value?.audit_incomplete ? (
        <p role="alert" className="inline-notice notice-warning">下级审计记录不完整，以下次数和过程仅代表已获得的记录，不能据此排除其他发送。</p>
      ) : null}
      {detail.trace?.history_gap && !value?.audit_incomplete ? (
        <p role="status" className="inline-notice notice-warning">
          历史记录尚未核对完整。{value ? '已取得下级执行快照，以下次数来自该快照。' : '尚无下级快照可供核对。'}
        </p>
      ) : null}
      <ExecutionTimeline command={command} snapshot={value} />
      {detail.command.state === 'Queued' ? (
        <EmptyState title="等待串口空闲" description="命令内容和目标已固定，正在等待同一串口的前一条命令结束，尚未发送给下级。" />
      ) : !detail.trace ? (
        <EmptyState title="旧协议或历史记录，无法精确关联" description="独立发送明细仍可查看；不按报文内容或时间猜测关联。" />
      ) : !value ? (
        <EmptyState title="尚未取得下级执行记录" description="请求可能尚未执行，也可能已执行但确认丢失。系统只补查，不自动重发命令。" />
      ) : null}
      <h3 className="drawer-section-title">原始记录</h3>
      <h4 className="command-raw-subheading">纪元与会话</h4>
      <dl className="command-trace-meta">
        {detail.trace ? (
          <>
            <div>
              <dt>下级编号</dt>
              <dd>
                <span className="command-id-inline">
                  <code>{value?.ack_id || '未提供'}</code>
                  {value?.ack_id ? <CopyTextButton value={value.ack_id} label="复制下级编号" /> : null}
                </span>
              </dd>
            </div>
            <div><dt>下级实例</dt><dd><code>{detail.trace.gateway_instance_id || '未提供'}</code></dd></div>
            <div><dt>启动编号</dt><dd><code>{detail.trace.boot_id || '未提供'}</code></dd></div>
          </>
        ) : null}
        <div>
          <dt>上级 Session</dt>
          <dd>
            {command.sessionId ? (
              <span className="command-id-inline">
                <code className="mono">{command.sessionId}</code>
                <CopyTextButton value={command.sessionId} label="复制 Session ID" />
              </span>
            ) : (
              '—'
            )}
          </dd>
        </div>
      </dl>
      <h4 className="command-raw-subheading">报文与错误</h4>
      <dl className="command-trace-meta">
        <div>
          <dt>请求</dt>
          <dd>
            <code className="command-frame-code">{command.request || '—'}</code>
          </dd>
        </div>
        <div>
          <dt>响应 / ACK</dt>
          <dd>
            <code className="command-frame-code">
              {command.response || (command.result === 'Queued'
                ? '尚未发送'
                : value?.phase === 'AckReceived'
                  ? '下级已确认 ACK，未记录原文'
                  : '暂无记录')}
            </code>
          </dd>
        </div>
        {command.error ? (
          <div>
            <dt>错误</dt>
            <dd className="text-bad command-error-box">
              {humanizeTechnicalMessage(command.error)}
              {humanizeTechnicalMessage(command.error) !== command.error ? <> · <code>{command.error}</code></> : null}
            </dd>
          </div>
        ) : null}
        {value?.error ? (
          <div>
            <dt>下级错误</dt>
            <dd className="text-bad command-error-box">{humanizeTechnicalMessage(value.error)}</dd>
          </div>
        ) : null}
      </dl>
    </>
  );
}

export function commandRefreshInterval(current?: CommandTraceDetail): number | false {
  if (!current || current.command.state === 'Queued' || current.command.state === 'Waiting') return 2000;
  const trace = current.trace;
  if (!trace) return false;
  if (trace.persistence_pending || trace.history_gap || trace.snapshot?.audit_incomplete) return 10000;
  const terminal = ['AckReceived', 'Failed', 'SentUnconfirmed', 'Expired', 'Unknown'];
  return terminal.includes(trace.snapshot?.phase ?? '') ? false : 10000;
}

export default function CommandTraceDrawer({ id, onClose }: { id: string; onClose: () => void }) {
  const detail = useQuery({
    queryKey: ['commands', 'detail', id],
    enabled: Boolean(id),
    queryFn: async () => (await request(`/commands/${encodeURIComponent(id)}`)) as CommandTraceDetail,
    refetchInterval: (query) => (id ? commandRefreshInterval(query.state.data) : false),
  });
  return (
    <Drawer open={Boolean(id)} title="命令执行过程" onClose={onClose}>
      {id && detail.isError && detail.data ? (
        <p role="status" className="inline-notice notice-warning">
          刷新失败，当前保留上次读取的执行记录，正在等待重新确认。
        </p>
      ) : null}
      {id &&
        (detail.data ? (
          <CommandTraceBody detail={detail.data} />
        ) : detail.isLoading ? (
          <LoadingState />
        ) : detail.isError ? (
          <ErrorState error={detail.error} onRetry={() => void detail.refetch()} />
        ) : null)}
    </Drawer>
  );
}
