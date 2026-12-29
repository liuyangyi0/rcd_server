import { useEffect, useRef, useState } from 'react';
import { api, apiErrorMessage } from '../../api/client';
import type { Source, SourceProbeResult } from '../../api/types';
import { InlineNotice } from '../../components/InlineNotice';
import { LoadingState } from '../../components/PageState';
import { Modal } from '../../components/Modal';
import { probeStageLabel, stateLabel } from '../../lib/labels';
import './SourcesLayout.css';

interface ProbeState {
  sourceId: string;
  pending: boolean;
  data?: SourceProbeResult;
  error?: unknown;
}

export interface SourceDiagnosticsModalProps {
  source?: Source;
  mode?: 'probe' | 'conflicts';
  onClose: () => void;
  onOpenOperations?: (source: Source) => void;
  onViewLogs?: (source: Source) => void;
  onEditSource?: (source: Source) => void;
}

export function SourceDiagnosticsModal({ source, mode, onClose, onOpenOperations, onViewLogs, onEditSource }: SourceDiagnosticsModalProps) {
  const [probeState, setProbeState] = useState<ProbeState>();
  const activeSeq = useRef(0);
  const activeSourceId = source && mode === 'probe' ? source.id : '';

  useEffect(() => {
    activeSeq.current += 1;
    if (!activeSourceId) {
      setProbeState(undefined);
      return;
    }
    const seq = activeSeq.current;
    setProbeState({ sourceId: activeSourceId, pending: true });
    void api.probeSource(activeSourceId).then((data) => {
      if (activeSeq.current !== seq) return;
      setProbeState({ sourceId: activeSourceId, pending: false, data });
    }).catch((error: unknown) => {
      if (activeSeq.current !== seq) return;
      setProbeState({ sourceId: activeSourceId, pending: false, error });
    });
    return () => {
      activeSeq.current += 1;
    };
  }, [activeSourceId]);

  const matchingState = activeSourceId && probeState?.sourceId === activeSourceId ? probeState : undefined;
  const pending = Boolean(activeSourceId && (!matchingState || matchingState.pending));
  const error = matchingState?.error;
  const result = matchingState?.data;
  const probeFailedOrWarned = Boolean(
    source && mode === 'probe' && !pending && (error || (result && (!result.ok || result.stages.some((stage) => !stage.ok)))),
  );
  const isCatalogConflictState = Boolean(
    source && (source.catalogState.toLowerCase().includes('conflict') || source.catalogState.toLowerCase().includes('error')),
  );
  const hasConflicts = Boolean(
    source && mode === 'conflicts' && ((source.catalogConflicts?.length ?? 0) > 0 || isCatalogConflictState),
  );
  const showRecovery = Boolean(source && (probeFailedOrWarned || hasConflicts));

  const footer = showRecovery && source ? (
    <div className="diagnostics-footer-actions">
      <div className="diagnostics-recovery-group">
        {onOpenOperations ? (
          <button type="button" className="button button-primary" onClick={() => onOpenOperations(source)}>打开下级运维</button>
        ) : (
          <a className="button button-primary" href={`#/sources?operations=${encodeURIComponent(source.id)}`} onClick={onClose}>打开下级运维</a>
        )}
        {onViewLogs ? (
          <button type="button" className="button button-outline" onClick={() => onViewLogs(source)}>查看下级日志</button>
        ) : (
          <a className="button button-outline" href={`#/lower-logs?source=${encodeURIComponent(source.id)}`} onClick={onClose}>查看下级日志</a>
        )}
        {onEditSource ? (
          <button type="button" className="button button-outline" onClick={() => onEditSource(source)}>编辑连接</button>
        ) : null}
      </div>
      <button type="button" className="button button-secondary" onClick={onClose}>关闭</button>
    </div>
  ) : (
    <button type="button" className="button button-secondary" onClick={onClose}>关闭</button>
  );

  return <Modal
    open={Boolean(source && mode)}
    title={mode === 'probe' ? `连接测试 · ${source?.id ?? ''}` : `点位目录冲突 · ${source?.id ?? ''}`}
    description={source?.endpoint}
    onClose={onClose}
    width="large"
    tone={probeFailedOrWarned || hasConflicts ? 'danger' : undefined}
    footer={footer}
  >
    {mode === 'probe' ? pending ? <LoadingState label="正在发现 Endpoint、登录并浏览点表…" /> : error ? <InlineNotice tone="error"><p>{apiErrorMessage(error)}</p></InlineNotice> : result ? <div className="diagnostic-result">
      <InlineNotice tone={result.ok ? 'info' : 'error'}><p><strong>{result.ok ? '连接测试通过' : '连接测试失败'}</strong>{result.error ? `：${result.error}` : `，发现 ${result.variableCount} 个变量和 ${result.methodCount} 个方法。`}</p></InlineNotice>
      <dl className="probe-kpi-strip">
        <div><dt>Endpoint 数量</dt><dd className="mono">{result.endpointCount}</dd></div>
        <div><dt>Namespace 数量</dt><dd className="mono">{result.namespaceCount}</dd></div>
        <div><dt>总耗时</dt><dd className="mono">{result.durationMs} ms</dd></div>
        <div><dt>测试时间</dt><dd className="mono">{new Date(result.testedAt).toLocaleString('zh-CN', { hour12: false })}</dd></div>
      </dl>
      <ol className="probe-stages probe-stages-compact">
        {result.stages.map((stage) => (
          <li key={stage.name} className={stage.ok ? 'probe-ok' : 'probe-bad'}>
            <span aria-hidden="true">{stage.ok ? '✓' : '×'}</span>
            <div className="probe-stage-body">
              <strong>{probeStageLabel(stage.name)}</strong>
              {stage.message ? <small>{stage.message}</small> : null}
            </div>
            <small className="probe-stage-duration mono">{stage.durationMs} ms</small>
          </li>
        ))}
      </ol>
    </div> : null : null}
    {mode === 'conflicts' ? (source?.catalogConflicts?.length ?? 0) > 0 ? (
      <div className="conflict-list conflict-list-enhanced">{source?.catalogConflicts?.map((conflict, index) => <article key={`${conflict.kind}:${conflict.identifier}:${index}`}><strong className="mono">{conflict.identifier}</strong><span className="mono">{conflict.kind} · {conflict.groupId || '跨组'} · {conflict.sourceIds.join(', ')}</span><p>{conflict.message}</p></article>)}</div>
    ) : isCatalogConflictState ? (
      <InlineNotice tone="error">
        <p><strong>点位目录已隔离（{stateLabel(source?.catalogState ?? '')}）</strong></p>
        <p>{source?.lastError || '该来源的点位目录或设备拓扑处于冲突隔离状态，暂不可用于选源。请检查设备映射、下级配置或查看下级日志。'}</p>
      </InlineNotice>
    ) : (
      <InlineNotice><p>该来源当前没有点位目录冲突。</p></InlineNotice>
    ) : null}
  </Modal>;
}
