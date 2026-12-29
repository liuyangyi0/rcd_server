import type { CommunicationPort, CommunicationStatus } from '../../api/communication';
import { StatusBadge } from '../../components/StatusBadge';
import { formatDateTime } from '../../lib/format';
import {
  candidateReady,
  candidateSummary,
  inputCoverage,
  inputMode,
  inputPolicy,
  inputRevision,
  label,
  pendingFills,
  receiveStateTone,
  transmissionSummary,
  transmitStateTone,
} from './status';

export default function PortOverview({
  port,
  status,
  stale,
}: {
  port: CommunicationPort;
  status: CommunicationStatus;
  stale: boolean;
}) {
  const tx = port.transmit;
  const previousFill = !tx?.complete_writes ? '暂无完整写出'
    : tx.last_complete_filled_inputs == null ? '下级未提供' : tx.last_complete_filled_inputs + ' 项';
  const hasErrors = Boolean(port.last_error || tx?.last_send_error || tx?.tx_result_unknown);
  const pendingDiff = Boolean(tx && !stale && candidateReady(port) && tx.change_pending);

  const rxCard = (
    <section className="communication-card" aria-labelledby="communication-rx-heading">
      <header className="communication-card-heading">
        <h2 id="communication-rx-heading">接收状态</h2>
        <span className="communication-card-caption">
          {port.enabled && !port.tasks.some((task) => task.enabled)
            ? '业务接收已停用'
            : 'RX · 当前进程累计'}
        </span>
      </header>
      <dl className="communication-detail-grid">
        <div>
          <dt>最近收到字节</dt>
          <dd className="mono">{formatDateTime(port.traffic.last_byte_at)}</dd>
        </div>
        <div>
          <dt>最近有效业务帧</dt>
          <dd className="mono">{formatDateTime(port.traffic.last_decoded_at)}</dd>
        </div>
      </dl>
      <dl className="communication-rx-counters">
        <div>
          <dt>串口重连</dt>
          <dd className={port.reconnects > 0 ? 'text-bad' : undefined}>{port.reconnects} 次</dd>
        </div>
        <div>
          <dt>拒绝帧</dt>
          <dd className={port.rejected_frames > 0 ? 'text-bad mono' : 'mono'}>{port.rejected_frames}</dd>
        </div>
        <div>
          <dt>丢弃字节</dt>
          <dd className={port.discarded_bytes > 0 ? 'text-bad mono' : 'mono'}>{port.discarded_bytes}</dd>
        </div>
        <div>
          <dt>半帧超时</dt>
          <dd className={port.partial_timeouts > 0 ? 'text-bad mono' : 'mono'}>{port.partial_timeouts}</dd>
        </div>
      </dl>
    </section>
  );

  const errorsCard = (
    <section
      className="communication-card communication-errors-card"
      data-tone={hasErrors ? 'bad' : undefined}
      aria-labelledby="communication-errors-heading"
    >
      <header className="communication-card-heading">
        <h2 id="communication-errors-heading">错误与异常</h2>
        <span className="communication-card-caption">核对错误与快照时间</span>
      </header>
      <dl className="communication-error-grid">
        <div>
          <dt>最近错误</dt>
          <dd className={port.last_error ? 'text-bad' : ''}>{port.last_error || '无已记录错误'}</dd>
        </div>
        {tx ? (
          <div>
            <dt>最近发送错误</dt>
            <dd className={tx.last_send_error ? 'text-bad' : ''}>
              {tx.last_send_error || '无已记录发送错误'}
            </dd>
          </div>
        ) : null}
      </dl>
      {tx?.tx_result_unknown ? (
        <p className="communication-warning">发送结果未知，已停止自动发送，需核对原事务。</p>
      ) : null}
    </section>
  );

  return (
    <section className="communication-overview" aria-label="通信运行概览">
      {tx ? (
        <div className="communication-diagnostic-grid">
          <div className="communication-overview-left">
            {rxCard}
            {errorsCard}
          </div>
          <section className="communication-card" aria-labelledby="communication-tx-heading">
            <header className="communication-card-heading">
              <div className="communication-card-heading-main">
                <h2 id="communication-tx-heading">发送状态</h2>
                <StatusBadge
                  state={stale ? 'unknown' : transmitStateTone(tx.transmit_state, tx.tx_result_unknown)}
                  label={stale ? `快照：${label(tx.transmit_state)}` : label(tx.transmit_state)}
                  compact
                />
              </div>
              <span className="communication-card-caption">
                TX · 发送{tx.transmit_enabled ? '开启' : '关闭'}
              </span>
            </header>
            <div className="communication-transmit-stage">
              <span>{stale ? '快照阶段' : '当前阶段'}</span>
              <strong>{label(tx.transmit_state)}</strong>
            </div>
            <p className="communication-readiness">{stale ? '上次快照 · ' : ''}{transmissionSummary(port)}</p>
            <div className="communication-transmit-metrics">
              <section aria-label="上一包">
                <h3>上一包</h3>
                <small>{tx.complete_writes ? '最近一次完整写出' : '等待首次写出'}</small>
                <dl>
                  <div>
                    <dt>上次完整写出时补齐</dt>
                    <dd>{previousFill}</dd>
                  </div>
                  <div>
                    <dt>写出包的输入版本</dt>
                    <dd className="mono">{tx.complete_writes ? inputRevision(tx.last_complete_revision) : '—'}</dd>
                  </div>
                </dl>
              </section>
              <section aria-label="下一包" className={pendingDiff ? 'is-pending-diff' : undefined}>
                <h3>下一包</h3>
                <small>{candidateSummary(port)}</small>
                <dl>
                  {tx.missing_input_policy === 'fill_normal' ? (
                    <div>
                      <dt>{stale ? '快照待发补齐' : '当前待发补齐'}</dt>
                      <dd>{pendingFills(port)}</dd>
                    </div>
                  ) : (
                    <div><dt>缺失输入</dt><dd>{tx.missing_inputs} 项</dd></div>
                  )}
                  <div><dt>最新输入版本</dt><dd className="mono">{inputRevision(tx.revision)}</dd></div>
                </dl>
              </section>
            </div>
            <section className="communication-inputs" aria-label="输入来源">
              <h3>输入来源</h3>
              <span>{stale ? '写入状态待确认' : inputMode(port)}</span>
              <p>{inputCoverage(port)}。</p>
              <p>{inputPolicy(port)}</p>
              {(tx.transmit_state === 'writing' || tx.transmit_state === 'draining') && (
                <p>在途包内容已固定。候选包与上一包比较，无法据此判断在途期间是否收到新输入。</p>
              )}
            </section>
          </section>
        </div>
      ) : (
        <div className="communication-diagnostic-grid is-rx-only">
          {rxCard}
          {errorsCard}
        </div>
      )}
      <section
        className="communication-card communication-config-card"
        aria-labelledby="communication-config-heading"
      >
        <header className="communication-card-heading">
          <h2 id="communication-config-heading">当前运行配置</h2>
          <StatusBadge
            state={stale ? 'unknown' : receiveStateTone(port.receive_state)}
            label={stale ? `快照：${label(port.receive_state)}` : label(port.receive_state)}
            compact
          />
        </header>
        <div className="communication-instance">
          <span>
            实例 <strong className="mono">{status.instance_id}</strong>
          </span>
          <span>
            软件 <strong className="mono">{status.software_version}</strong>
          </span>
          <span>串口开关：{port.enabled ? '启用' : '停用'}</span>
        </div>
        <dl className="communication-parameter-grid" aria-label="串口运行参数">
          <div className="communication-parameter-wide">
            <dt>设备路径</dt>
            <dd className="mono">{port.device}</dd>
          </div>
          <div>
            <dt>波特率</dt>
            <dd>{port.baud_rate} baud</dd>
          </div>
          <div>
            <dt>数据位</dt>
            <dd>{port.data_bits}位</dd>
          </div>
          <div>
            <dt>校验位</dt>
            <dd>{label(port.parity)}</dd>
          </div>
          <div>
            <dt>停止位</dt>
            <dd>{port.stop_bits}停止位</dd>
          </div>
        </dl>
        <div className="communication-protocols">
          {port.tasks.map((t) => (
            <div key={t.id}>
              <span>
                接收协议：<strong className="mono">{t.protocol}</strong>
              </span>
              <span className="communication-task-state">任务{t.enabled ? '启用' : '停用'}</span>
            </div>
          ))}
        </div>
      </section>
      <aside className="communication-overview-note">
        串口已打开只说明端口可用；解析成功帧才证明当前协议收到有效业务数据。完整写出不代表对方收到或动作完成。
      </aside>
    </section>
  );
}
