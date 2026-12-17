import type { CommandAudit } from '../../api/types';
import { formatDateTime } from '../../lib/format';
import { humanizeTechnicalMessage, operationLabel, stateLabel, statusCodeLabel } from '../../lib/labels';
import { isGoodStatus } from '../../lib/status';
import './CommandRow.css';

function resultNote(command: CommandAudit) {
  if (command.result === 'Queued') return '等待串口空闲，尚未发送';
  if (command.result === 'TimedOut' && command.tracking?.phase === 'AckReceived') return '随后确认收到 ACK';
  if (command.error) return humanizeTechnicalMessage(command.error);
  if (command.statusCode && !isGoodStatus(command.statusCode)) return statusCodeLabel(command.statusCode);
  if (command.tracking?.phase === 'AckReceived') return '已收到 ACK';
  return '';
}

export default function CommandRow({ command, open }: { command: CommandAudit; open: (id: string) => void }) {
  const { result, tracking } = command;
  const waiting = result === 'Queued' || result === 'Waiting';
  const success = /^(received|succeeded|success)$/i.test(result);
  const tone = waiting ? 'waiting' : success ? 'success' : 'failed';
  const note = resultNote(command);
  return (
    <tr className="virtual-row">
      <td data-label="开始时间">{formatDateTime(command.createdAt)}</td>
      <td data-label="来源 / 串口">
        <strong>{command.sourceId}</strong>
        <span className="sub-cell">{command.port}</span>
      </td>
      <td data-label="操作 / 目标">
        {operationLabel(command.operation)}
        <span className="sub-cell">{command.nodeId || command.id}</span>
      </td>
      <td data-label="结果">
        <span className={'command-result command-result-' + tone}>{stateLabel(result)}</span>
        {note && (
          <span className="sub-cell command-result-note" title={note}>
            {note}
          </span>
        )}
        {tracking?.persistencePending && <span className="sub-cell text-warning">管理端审计等待补存</span>}
        {tracking?.auditIncomplete ? (
          <span className="sub-cell text-warning">执行记录待补齐或不完整</span>
        ) : (
          tracking?.historyGap && <span className="sub-cell text-warning">历史记录待完整核对</span>
        )}
      </td>
      <td data-label="耗时">{command.durationMs !== undefined ? command.durationMs + ' ms' : '—'}</td>
      <td data-label="详情">
        <button
          type="button"
          className="button button-small button-secondary"
          onClick={() => open(command.id)}
        >
          执行过程
        </button>
      </td>
    </tr>
  );
}
