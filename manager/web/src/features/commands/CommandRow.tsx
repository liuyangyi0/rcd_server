import type { CommandAudit } from '../../api/types';
import { formatDateTime } from '../../lib/format';
import { humanizeTechnicalMessage, operationLabel, stateLabel, statusCodeLabel } from '../../lib/labels';
import { isGoodStatus } from '../../lib/status';
import { commandRowTone, commandStateBadgeClass, resendCount } from './commandEvidence';
import './CommandRow.css';

function resultNote(command: CommandAudit) {
  if (command.result === 'Queued') return '等待串口空闲，尚未发送';
  if (command.result === 'TimedOut' && command.tracking?.phase === 'AckReceived') return '随后确认收到 ACK';
  if (command.error) return humanizeTechnicalMessage(command.error);
  if (command.statusCode && !isGoodStatus(command.statusCode)) return statusCodeLabel(command.statusCode);
  if (command.tracking?.phase === 'AckReceived') return '已收到 ACK';
  return '';
}

export default function CommandRow({
  command,
  selected = false,
  open,
}: {
  command: CommandAudit;
  selected?: boolean;
  open: (id: string) => void;
}) {
  const { result, tracking } = command;
  const note = resultNote(command);
  const rowTone = commandRowTone(command);
  const showRetryChip = Number.isSafeInteger(tracking?.sentCount) && (tracking?.sentCount ?? 0) > 1;
  const rowClassName = [
    'virtual-row',
    rowTone ? `health-row health-row-${rowTone}` : '',
    selected ? 'selected-row' : '',
  ]
    .filter(Boolean)
    .join(' ');

  return (
    <tr className={rowClassName}>
      <td data-label="开始时间" className="mono">
        {formatDateTime(command.createdAt)}
      </td>
      <td data-label="来源 / 串口">
        <div className="command-source-line">
          <strong>{command.sourceId}</strong>
          {command.groupId ? <span className="group-id-chip mono">{command.groupId}</span> : null}
        </div>
        <span className="sub-cell mono">{command.port}</span>
      </td>
      <td data-label="操作 / 目标">
        {operationLabel(command.operation)}
        <span className="sub-cell mono">{command.nodeId || command.id}</span>
      </td>
      <td data-label="结果">
        <div className="command-result-head">
          <span className={commandStateBadgeClass(result)}>
            <i className="status-badge-dot" aria-hidden="true" />
            {stateLabel(result)}
          </span>
          {showRetryChip ? (
            <span className="pill-badge pill-warning cmd-retry-chip">
              补发 {resendCount(tracking!.sentCount!)} 次
            </span>
          ) : null}
        </div>
        {note ? (
          <span className="sub-cell command-result-note" title={note}>
            {note}
          </span>
        ) : null}
        {tracking?.persistencePending ? <span className="sub-cell text-warning">管理端审计等待补存</span> : null}
        {tracking?.auditIncomplete ? (
          <span className="sub-cell text-warning">执行记录待补齐或不完整</span>
        ) : (
          tracking?.historyGap ? <span className="sub-cell text-warning">历史记录待完整核对</span> : null
        )}
      </td>
      <td data-label="耗时" className="mono align-right">
        {command.durationMs !== undefined ? `${command.durationMs} ms` : '—'}
      </td>
      <td data-label="详情">
        <div className="row-actions">
          <button
            type="button"
            className="button button-secondary btn-compact"
            onClick={() => open(command.id)}
          >
            执行过程
          </button>
        </div>
      </td>
    </tr>
  );
}
