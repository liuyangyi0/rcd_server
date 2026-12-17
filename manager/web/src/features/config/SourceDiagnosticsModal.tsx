import { useEffect, useRef, useState } from 'react';
import { useMutation } from '@tanstack/react-query';
import { RefreshCw } from 'lucide-react';
import { api, apiErrorMessage } from '../../api/client';
import type { Source, SourceProbeResult } from '../../api/types';
import { InlineNotice } from '../../components/InlineNotice';
import { LoadingState } from '../../components/PageState';
import { Modal } from '../../components/Modal';
import { formatDateTime, hasSignificantWhitespace } from '../../lib/format';
import { conflictKindLabel, probeStageLabel } from '../../lib/labels';

export function SourceDiagnosticsModal({ source, mode, onClose }: { source?: Source; mode?: 'probe' | 'conflicts'; onClose: () => void }) {
  const requestSeq = useRef(0);
  const [outcome, setOutcome] = useState<{ seq: number; sourceId: string; data?: SourceProbeResult; error?: unknown }>();
  const probe = useMutation({
    mutationFn: ({ id }: { id: string; seq: number }) => api.probeSource(id),
    onSuccess: (data, variables) => {
      if (variables.seq !== requestSeq.current) return;
      setOutcome({ seq: variables.seq, sourceId: variables.id, data });
    },
    onError: (error, variables) => {
      if (variables.seq !== requestSeq.current) return;
      setOutcome({ seq: variables.seq, sourceId: variables.id, error });
    },
  });

  const lastProbeKey = useRef('');
  const triggerProbe = (sourceId: string) => {
    const seq = requestSeq.current + 1;
    requestSeq.current = seq;
    setOutcome(undefined);
    probe.reset();
    probe.mutate({ id: sourceId, seq });
  };

  useEffect(() => {
    const key = source && mode === 'probe' ? source.id : '';
    if (!key) {
      lastProbeKey.current = '';
      requestSeq.current += 1;
      setOutcome(undefined);
      probe.reset();
      return;
    }
    if (lastProbeKey.current === key) return;
    lastProbeKey.current = key;
    triggerProbe(key);
    // A new modal invocation is keyed by source/mode.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [source?.id, mode]);

  const currentOutcome = outcome && outcome.seq === requestSeq.current && outcome.sourceId === source?.id ? outcome : undefined;
  const result = currentOutcome?.data && (!currentOutcome.data.sourceId || currentOutcome.data.sourceId === source?.id)
    ? currentOutcome.data
    : undefined;
  const probeError = currentOutcome?.error;
  const isProbing = Boolean(source && mode === 'probe') && !result && !probeError && probe.isPending;
  const conflictCount = source?.catalogConflicts?.length ?? 0;
  const hasConflictFallback = Boolean(
    source && (source.catalogState.toLowerCase().includes('conflict') || source.catalogState.toLowerCase().includes('error') || source.lastError),
  );

  return (
    <Modal
      open={Boolean(source && mode)}
      title={mode === 'probe' ? `测试连接 · ${source?.name || source?.id || ''}` : `点表冲突 · ${source?.name || source?.id || ''}`}
      description={source?.endpoint}
      onClose={onClose}
      width="large"
      footer={
        <>
          {mode === 'probe' && source ? (
            <button
              type="button"
              className="button button-outline"
              disabled={probe.isPending}
              onClick={() => triggerProbe(source.id)}
            >
              <RefreshCw size={15} aria-hidden="true" />
              {probe.isPending ? '测试中…' : '重新测试'}
            </button>
          ) : null}
          <button type="button" className="button button-secondary" onClick={onClose}>关闭</button>
        </>
      }
    >
      {mode === 'probe' ? (
        isProbing ? (
          <LoadingState label="正在发现服务端点、建立认证并浏览点表…" />
        ) : probeError ? (
          <InlineNotice tone="error"><p>{apiErrorMessage(probeError)}</p></InlineNotice>
        ) : result ? (
          <div className="diagnostic-result">
            <InlineNotice tone={result.ok ? 'info' : 'error'}>
              <p>
                <strong>{result.ok ? '连接测试通过' : '连接测试失败'}</strong>
                {result.error ? `：${result.error}` : `，发现 ${result.variableCount} 个点位和 ${result.methodCount} 个控制方法。`}
              </p>
            </InlineNotice>
            <dl className="settings-list compact-settings-list">
              <div><dt>服务端点数量</dt><dd>{result.endpointCount}</dd></div>
              <div><dt>命名空间数量</dt><dd>{result.namespaceCount}</dd></div>
              <div><dt>总耗时</dt><dd>{result.durationMs} ms</dd></div>
              <div><dt>测试时间</dt><dd>{formatDateTime(result.testedAt)}</dd></div>
            </dl>
            <ol className="probe-stages">
              {result.stages.map((stage) => (
                <li key={stage.name} className={stage.ok ? 'probe-ok' : 'probe-bad'}>
                  <span>{stage.ok ? '✓' : '×'}</span>
                  <div>
                    <strong>{probeStageLabel(stage.name)}</strong>
                    <small>{stage.durationMs} ms{stage.message ? ` · ${stage.message}` : ''}</small>
                  </div>
                </li>
              ))}
            </ol>
          </div>
        ) : null
      ) : null}

      {mode === 'conflicts' ? (
        conflictCount === 0 ? (
          hasConflictFallback ? (
            <InlineNotice tone="error">
              <p>{source?.lastError || '该采集源当前处于点表冲突隔离状态，请重连并扫描点表或检查下级点位定义。'}</p>
            </InlineNotice>
          ) : (
            <InlineNotice><p>该采集源当前没有点表冲突。</p></InlineNotice>
          )
        ) : (
          <div className="conflict-list">
            {source?.catalogConflicts?.map((conflict, index) => {
              const hasWs = hasSignificantWhitespace(conflict.identifier);
              return (
                <article key={`${conflict.kind}:${conflict.identifier}:${index}`}>
                  <strong
                    className={hasWs ? 'node-id-exact node-id-whitespace' : 'node-id-exact'}
                    title={hasWs ? `精确标识：${JSON.stringify(conflict.identifier)}` : undefined}
                  >
                    {conflict.identifier || '（无点位标识）'}
                  </strong>
                  <span>{conflictKindLabel(conflict.kind)} · {conflict.groupId || '跨分组'} · 涉及采集源：{conflict.sourceIds.join(', ')}</span>
                  <p>{conflict.message}</p>
                </article>
              );
            })}
          </div>
        )
      ) : null}
    </Modal>
  );
}
