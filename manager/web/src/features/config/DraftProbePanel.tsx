import { ApiError, apiErrorMessage } from '../../api/client';
import type { SourceProbeResult, SourceProbeStage } from '../../api/types';
import { InlineNotice } from '../../components/InlineNotice';
import { probeStageLabel } from '../../lib/labels';

const CANONICAL_PROBE_STAGES = [
  'DiscoverEndpoints',
  'ConnectAndActivateSession',
  'ResolveNamespaceArray',
  'BrowseAndValidateCatalog',
] as const;

export interface DraftProbePanelProps {
  pending: boolean;
  result?: SourceProbeResult;
  error?: unknown;
}

export function DraftProbePanel({ pending, result, error }: DraftProbePanelProps) {
  if (!pending && !result && !error) return null;

  if (pending) {
    return (
      <div className="draft-probe-panel" aria-live="polite">
        <InlineNotice tone="info">
          <p role="status">正在测试连接：发现 Endpoint、建立 Session、解析 NamespaceArray 并浏览点表…</p>
        </InlineNotice>
      </div>
    );
  }

  if (error) {
    const unsupported = error instanceof ApiError && (error.status === 404 || error.status === 405);
    return (
      <div className="draft-probe-panel" aria-live="polite">
        <InlineNotice tone={unsupported ? 'warning' : 'error'}>
          <p role={unsupported ? 'status' : 'alert'}>
            {unsupported
              ? '当前管理端版本不支持保存前测连，可直接保存'
              : <><strong>连接测试失败</strong>：{apiErrorMessage(error)}</>}
          </p>
        </InlineNotice>
      </div>
    );
  }

  if (!result) return null;

  const byName = new Map<string, SourceProbeStage>();
  for (const stage of result.stages) {
    byName.set(stage.name, stage);
  }
  const extraStages = result.stages.filter(
    (stage) => !(CANONICAL_PROBE_STAGES as readonly string[]).includes(stage.name),
  );

  return (
    <div className="draft-probe-panel diagnostic-result" aria-live="polite">
      <InlineNotice tone={result.ok ? 'info' : 'error'}>
        <p role={result.ok ? 'status' : 'alert'}>
          <strong>{result.ok ? '连接测试通过' : '连接测试失败'}</strong>
          {result.error
            ? `：${result.error}（耗时 ${result.durationMs} ms）`
            : `：发现 ${result.variableCount} 个变量、${result.methodCount} 个串口命令方法（Endpoint ${result.endpointCount} 个，Namespace ${result.namespaceCount} 个，耗时 ${result.durationMs} ms）。`}
        </p>
      </InlineNotice>
      <ol className="probe-stages probe-stages-compact draft-probe-stages" aria-label="连接测试阶段">
        {CANONICAL_PROBE_STAGES.map((name) => {
          const stage = byName.get(name);
          if (!stage) {
            return (
              <li key={name} className="probe-pending">
                <span aria-hidden="true">·</span>
                <div className="probe-stage-body">
                  <strong>{probeStageLabel(name)}</strong>
                </div>
                <small className="probe-stage-duration">未执行</small>
              </li>
            );
          }
          return (
            <li key={stage.name} className={stage.ok ? 'probe-ok' : 'probe-bad'}>
              <span aria-hidden="true">{stage.ok ? '✓' : '×'}</span>
              <div className="probe-stage-body">
                <strong>{probeStageLabel(stage.name)}</strong>
                {stage.message ? <small>{stage.message}</small> : null}
              </div>
              <small className="probe-stage-duration mono">{stage.durationMs} ms</small>
            </li>
          );
        })}
        {extraStages.map((stage) => (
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
    </div>
  );
}
