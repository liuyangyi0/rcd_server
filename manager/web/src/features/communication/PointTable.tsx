import type { CommunicationPoint, CommunicationPort } from '../../api/communication';
import { CopyTextButton } from '../../components/CopyTextButton';
import { formatDateTime } from '../../lib/format';
import { inputSource, label, managerName, pointAccess } from './status';

function PointValue({ value }: { value: unknown }) {
  const text = typeof value === 'string' ? value : (JSON.stringify(value) ?? '—');
  return text.length <= 60 ? (
    <code>{text}</code>
  ) : (
    <details>
      <summary>{text.slice(0, 60)}…</summary>
      <pre>{text}</pre>
    </details>
  );
}

type Props = { items: CommunicationPoint[]; port: CommunicationPort; stale: boolean };

export default function PointTable({ items, port, stale }: Props) {
  const valueLabel = items[0]?.direction === 'tx' ? '输入值 / 来源' : '接收值';
  return (
    <div className="table-scroll communication-table-scroll" tabIndex={0} aria-label="通信点位表格">
      <table className="data-table communication-points-table">
        <thead>
          <tr>
            <th>管理端变量 / 下级 NodeId</th>
            <th>类型 / 权限</th>
            <th>{valueLabel}</th>
            <th>质量 / 更新时间</th>
            <th>含义</th>
          </tr>
        </thead>
        <tbody>
          {items.map((point) => {
            const name = managerName(point.name);
            return (
              <tr key={point.direction + ':' + point.name}>
                <td data-label="变量">
                  <strong>{name}</strong>{' '}
                  <CopyTextButton value={'ns=2;s=' + name} label="复制管理端 NodeId" />
                  <small>{point.node_id}</small>
                </td>
                <td data-label="类型 / 权限">
                  {point.data_type}
                  <small>{pointAccess(point, port, stale)}</small>
                </td>
                <td data-label={valueLabel}>
                  <PointValue value={point.value} />
                  {point.direction === 'tx' && <small>{inputSource(point, stale)}</small>}
                </td>
                <td data-label="质量 / 时间">
                  {point.quality === 'Waiting' ? '等待首值' : label(point.quality)}
                  <small>{formatDateTime(point.source_timestamp)}</small>
                  {point.error ? <small className="text-bad">{point.error}</small> : null}
                </td>
                <td data-label="含义">{point.description || '—'}</td>
              </tr>
            );
          })}
        </tbody>
      </table>
    </div>
  );
}
