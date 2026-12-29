import type { CommunicationPoint, CommunicationPort } from '../../api/communication';
import type { HealthState } from '../../api/types';
import { CopyTextButton } from '../../components/CopyTextButton';
import { StatusBadge } from '../../components/StatusBadge';
import { formatDateTime } from '../../lib/format';
import { inputSource, label, managerName, pointAccess } from './status';

function pointQualityTone(quality: string): HealthState {
  if (quality === 'Good') return 'good';
  if (quality === 'Waiting' || quality === 'WaitingForData' || quality === 'WaitingValue') return 'warning';
  if (quality === 'NoCommunication' || quality === 'Configuration') return 'bad';
  return 'unknown';
}

function pointRowClass(point: CommunicationPoint): string | undefined {
  const tone = pointQualityTone(point.quality);
  if (tone === 'bad' || Boolean(point.error)) return 'comm-row-bad';
  if (tone === 'warning') return 'comm-row-warning';
  return undefined;
}

function PointValue({ value }: { value: unknown }) {
  const text = typeof value === 'string' ? value : (JSON.stringify(value) ?? '—');
  return text.length <= 60 ? (
    <code className="mono">{text}</code>
  ) : (
    <details>
      <summary className="mono">{text.slice(0, 60)}…</summary>
      <pre className="mono">{text}</pre>
    </details>
  );
}

type Props = { items: CommunicationPoint[]; port: CommunicationPort; stale: boolean };

export default function PointTable({ items, port, stale }: Props) {
  const valueLabel = items[0]?.direction === 'tx' ? '输入值 / 来源' : '接收值';
  return (
    <div className="table-scroll table-scroll-frame communication-table-scroll" tabIndex={0} aria-label="通信点位表格">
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
              <tr key={point.direction + ':' + point.name} className={pointRowClass(point)}>
                <td data-label="变量">
                  <div className="communication-point-name-row">
                    <strong className="mono">{name}</strong>
                    <CopyTextButton value={'ns=2;s=' + name} label="复制管理端 NodeId" />
                  </div>
                  <small className="mono">{point.node_id}</small>
                </td>
                <td data-label="类型 / 权限">
                  <span className="pill-badge pill-neutral mono">{point.data_type}</span>
                  <small>{pointAccess(point, port, stale)}</small>
                </td>
                <td data-label={valueLabel}>
                  <PointValue value={point.value} />
                  {point.direction === 'tx' && <small>{inputSource(point, stale)}</small>}
                </td>
                <td data-label="质量 / 时间">
                  <StatusBadge state={pointQualityTone(point.quality)} label={point.quality === 'Waiting' ? '等待首值' : label(point.quality)} compact />
                  <small className="mono">{formatDateTime(point.source_timestamp)}</small>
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
