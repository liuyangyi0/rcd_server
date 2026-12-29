import { useEffect, useId, useRef, useState } from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { getRedundancy, redundancyKey, saveRedundancy, setSessionAutomatic, type RedundancyPolicy, type RedundancyView } from '../../api/redundancy';
import { apiErrorMessage } from '../../api/client';
import type { Group, Source, UaSession } from '../../api/types';
import { sourceHasGroup } from '../../lib/sourceGroups';
import { InlineNotice } from '../../components/InlineNotice';
import { Modal } from '../../components/Modal';
import { ErrorState, LoadingState } from '../../components/PageState';
import { StatusBadge } from '../../components/StatusBadge';
import { formatDateTime, formatNumber, shortClientName, shortSessionId } from '../../lib/format';
import './SelectionLayout.css';

interface Props { group: Group; sources: Source[]; sessions: UaSession[]; onClose: () => void }
type RedundancyTab = 'policy' | 'monitor';
interface StagedSessionChange { automatic: boolean; revision: number }

const comparisonLabels: Record<string, string> = {
  Disabled: '未开启',
  Unknown: '不可比较（通信/质量/时间条件不满足）',
  Confirming: '差异确认中',
  Different: '存在持续差异',
  Equal: '一致',
};

const failoverTimings: Array<[keyof Pick<RedundancyPolicy, 'failure_seconds' | 'healthy_seconds' | 'cooldown_seconds'>, string, number]> = [
  ['failure_seconds', '故障持续时间（秒）', 300],
  ['healthy_seconds', '备用源正常确认（秒）', 300],
  ['cooldown_seconds', '切源冷却时间（秒）', 3600],
];

const compareTimings: Array<[keyof Pick<RedundancyPolicy, 'difference_seconds' | 'max_skew_ms'>, string, number]> = [
  ['difference_seconds', '差异持续时间（秒）', 300],
  ['max_skew_ms', '最大源时间差（毫秒）', 60000],
];

export function RedundancyDialog(props: Props) {
  const query = useQuery({ queryKey: redundancyKey(props.group.id), queryFn: () => getRedundancy(props.group.id), refetchInterval: 3000 });
  if (query.data) {
    /* A failed background refresh keeps the editor mounted, so an unsaved draft is not lost. */
    return (
      <RedundancyEditorModal
        {...props}
        view={query.data}
        refreshError={query.error}
        onRetry={() => void query.refetch()}
      />
    );
  }
  return (
    <Modal
      open
      title={`${props.group.name || props.group.id} · 自动切源与差异告警`}
      width="large"
      tone={props.group.pendingCommandCount > 0 ? 'warning' : undefined}
      onClose={props.onClose}
    >
      {query.error ? <ErrorState error={query.error} onRetry={() => void query.refetch()} /> : <LoadingState />}
    </Modal>
  );
}

function RedundancyEditorModal({
  group,
  sources,
  sessions,
  view,
  refreshError,
  onRetry,
  onClose,
}: Props & { view: RedundancyView; refreshError: unknown; onRetry: () => void }) {
  const client = useQueryClient();
  const rawFormId = useId();
  const policyFormId = `redundancy-policy-form-${rawFormId.replace(/[^A-Za-z0-9_-]/g, '')}`;
  const mounted = useRef(true);
  useEffect(() => { mounted.current = true; return () => { mounted.current = false; }; }, []);
  const [activeTab, setActiveTab] = useState<RedundancyTab>('policy');
  const [draft, setDraft] = useState<RedundancyPolicy>(view.policy);
  const [acknowledged, setAcknowledged] = useState(false);
  const [message, setMessage] = useState('');
  const [savingSessions, setSavingSessions] = useState(false);
  const [stagedSessions, setStagedSessions] = useState<Record<string, StagedSessionChange>>({});
  const [sessionMessage, setSessionMessage] = useState('');
  const [sessionError, setSessionError] = useState('');

  const members = sources.filter((source) => sourceHasGroup(source, group.id));
  const stale = draft.revision !== view.policy.revision;
  const update = <K extends keyof RedundancyPolicy>(key: K, value: RedundancyPolicy[K]) => {
    setDraft((old) => ({ ...old, [key]: value }));
    setMessage('');
  };
  const refresh = async () => {
    await Promise.all([
      client.invalidateQueries({ queryKey: redundancyKey(group.id) }),
      client.invalidateQueries({ queryKey: ['sessions'] }),
      client.invalidateQueries({ queryKey: ['groups'] }),
    ]);
  };
  const save = useMutation({
    mutationFn: saveRedundancy,
    onSuccess: async (policy) => {
      client.setQueryData<RedundancyView>(redundancyKey(group.id), (current) => (current ? { ...current, policy } : current));
      setDraft(policy);
      setAcknowledged(false);
      setMessage('策略已保存；在线 Session 的参与方式请在“会话参与与实时比对”页签逐个设置并保存。');
      await refresh();
    },
  });

  const activeSessionIds = new Set(sessions.map((session) => session.id));
  useEffect(() => {
    if (savingSessions) return;
    setStagedSessions((previous) => {
      const keys = Object.keys(previous);
      if (keys.every((id) => activeSessionIds.has(id))) return previous;
      const next: Record<string, StagedSessionChange> = {};
      for (const id of keys) {
        if (activeSessionIds.has(id)) next[id] = previous[id];
      }
      return next;
    });
  }, [sessions, savingSessions]);
  const stagedEntries = Object.entries(stagedSessions).filter(([sessionId]) => activeSessionIds.has(sessionId));
  const dirtySessionCount = stagedEntries.length;
  const staleSessionIds = stagedEntries
    .filter(([sessionId, staged]) => {
      const route = view.routes[sessionId];
      return !route || route.revision !== staged.revision;
    })
    .map(([sessionId]) => sessionId);
  const invalidAutoStaged = stagedEntries.some(([, staged]) => staged.automatic && !view.policy.enabled);

  const stageSessionMode = (sessionId: string, automatic: boolean, route: { automatic: boolean; revision: number }) => {
    setSessionMessage('');
    setSessionError('');
    setStagedSessions((previous) => {
      const next = { ...previous };
      if (automatic === route.automatic) {
        delete next[sessionId];
      } else {
        next[sessionId] = { automatic, revision: route.revision };
      }
      return next;
    });
  };

  const resetStagedSessions = () => {
    setStagedSessions({});
    setSessionError('');
    setSessionMessage('');
  };

  const saveStagedSessions = async () => {
    if (dirtySessionCount === 0 || savingSessions || group.pendingCommandCount > 0 || staleSessionIds.length > 0 || invalidAutoStaged) return;
    setSavingSessions(true);
    setSessionError('');
    setSessionMessage('');
    const succeeded: string[] = [];
    const failed: Array<{ sessionId: string; error: unknown }> = [];
    try {
      for (const [sessionId, staged] of stagedEntries) {
        try {
          await setSessionAutomatic(group.id, sessionId, staged.automatic, staged.revision);
          succeeded.push(sessionId);
        } catch (error) {
          failed.push({ sessionId, error });
        }
      }
      if (succeeded.length > 0) {
        if (mounted.current) {
          setStagedSessions((previous) => {
            const next = { ...previous };
            for (const id of succeeded) delete next[id];
            return next;
          });
        }
        await refresh();
      }
      if (!mounted.current) return;
      if (failed.length > 0 && succeeded.length > 0) {
        setSessionMessage(`部分保存成功：已保存 ${succeeded.length} 个会话（${succeeded.map((id) => shortSessionId(id)).join('、')}）。`);
        setSessionError(`其余 ${failed.length} 个会话保存失败（${failed.map((item) => shortSessionId(item.sessionId)).join('、')}）：${apiErrorMessage(failed[0].error)}`);
      } else if (failed.length > 0) {
        setSessionError(apiErrorMessage(failed[0].error));
      } else if (succeeded.length > 0) {
        setSessionMessage(`已保存 ${succeeded.length} 个会话的自动切源参与设置。`);
      }
    } finally {
      setSavingSessions(false);
    }
  };

  const sourceOptions = (selected: string) => (
    <>
      <option value="">请选择来源</option>
      {selected && !members.some((source) => source.id === selected) ? <option value={selected}>{selected}（已不在组内）</option> : null}
      {members.map((source) => <option key={source.id} value={source.id}>{source.name || source.id} · {source.id}</option>)}
    </>
  );

  const policyFooter = activeTab === 'policy' ? (
    <div className="redundancy-policy-footer-bar">
      <label className="checkbox-field redundancy-footer-check">
        <input type="checkbox" checked={acknowledged} onChange={(e) => setAcknowledged(e.target.checked)} />
        <span>已确认本组物理设备对应关系，以及自动切源对后续控制命令和计算的影响</span>
      </label>
      <div className="redundancy-policy-actions">
        {group.pendingCommandCount > 0 ? <span className="text-warning redundancy-lock-text">本组有待处理命令，策略保存已锁定</span> : null}
        <button
          className="button button-primary"
          type="submit"
          form={policyFormId}
          disabled={!acknowledged || stale || save.isPending || group.pendingCommandCount > 0}
        >
          {save.isPending ? '正在保存…' : '保存策略'}
        </button>
      </div>
    </div>
  ) : undefined;

  return (
    <Modal
      open
      title={`${group.name || group.id} · 自动切源与差异告警`}
      width="large"
      tone={view.difference_alarm_active || group.pendingCommandCount > 0 ? 'warning' : undefined}
      onClose={() => { if (!savingSessions) onClose(); }}
      footer={policyFooter}
    >
      <div className="redundancy-editor redundancy-editor-shell">
        <div className="redundancy-tabs-header">
          <div className="tabs-bar" role="tablist" aria-label="自动切源与差异告警分区">
            <button
              id="redundancy-tab-policy"
              type="button"
              role="tab"
              aria-selected={activeTab === 'policy'}
              aria-controls="redundancy-panel-policy"
              className={`tab-pill${activeTab === 'policy' ? ' active' : ''}`}
              onClick={() => setActiveTab('policy')}
            >
              策略配置
            </button>
            <button
              id="redundancy-tab-monitor"
              type="button"
              role="tab"
              aria-selected={activeTab === 'monitor'}
              aria-controls="redundancy-panel-monitor"
              className={`tab-pill${activeTab === 'monitor' ? ' active' : ''}`}
              onClick={() => setActiveTab('monitor')}
            >
              会话参与与实时比对
              {dirtySessionCount > 0 ? <span className="redundancy-tab-badge" title="有待保存的会话参与修改">{dirtySessionCount}</span> : null}
              {view.difference_count > 0 ? <span className="redundancy-tab-badge is-warn" title="当前持续差异点数量">{view.difference_count}</span> : null}
            </button>
          </div>
          <div className="redundancy-context-meta">
            <span className="pill-badge pill-neutral mono">默认源 {group.defaultSourceId || '未设置'}</span>
            <span className="pill-badge pill-neutral mono">策略 r{view.policy.revision}</span>
            {group.pendingCommandCount > 0 ? <span className="pill-badge pill-warning">命令锁定 {formatNumber(group.pendingCommandCount)}</span> : null}
          </div>
        </div>

        <div className="redundancy-scroll-body">
          {refreshError ? <ErrorState error={refreshError} title="状态刷新失败，下方为上次读取的策略与状态" onRetry={onRetry} /> : null}

          {activeTab === 'policy' ? (
            <div id="redundancy-panel-policy" className="redundancy-panel" role="tabpanel" aria-labelledby="redundancy-tab-policy">
              <InlineNotice tone="info">
                <p>整组切换会改变该 Session 后续控制命令的目标。命令等待 ACK 时不切换；没有健康备用源时保持原来源；恢复后不自动切回。</p>
              </InlineNotice>
              <form
                id={policyFormId}
                className="redundancy-policy-cards"
                onSubmit={(event) => {
                  event.preventDefault();
                  if (!acknowledged || stale || save.isPending || group.pendingCommandCount > 0) return;
                  save.mutate(draft);
                }}
              >
                <fieldset className="redundancy-card redundancy-card-failover" disabled={save.isPending}>
                  <div className="redundancy-card-header">
                    <h3>自动切源策略</h3>
                    <StatusBadge state={draft.enabled ? 'good' : 'unknown'} label={draft.enabled ? '已开启' : '默认关闭'} compact />
                  </div>
                  <label className="checkbox-field">
                    <input type="checkbox" checked={draft.enabled} onChange={(e) => update('enabled', e.target.checked)} />
                    开启本组自动切源（新 Session 默认参与，已有 Session 单独设置）
                  </label>
                  <label className="checkbox-field">
                    <input type="checkbox" checked={draft.default_automatic} onChange={(e) => update('default_automatic', e.target.checked)} />
                    组默认来源也自动切换，中央计算跟随（独立开关，需同时开启自动切源）
                  </label>
                  <div className="redundancy-timing-grid">
                    {failoverTimings.map(([key, label, max]) => (
                      <label className="field" key={key}>
                        <span>{label}</span>
                        <input required type="number" min={1} max={max} step={1} value={draft[key]} onChange={(e) => update(key, Number(e.target.value))} />
                      </label>
                    ))}
                  </div>
                  <div className="redundancy-priority-list">
                    <p>候选优先级由上到下。仅完整覆盖本组、实际站点通信正常且采集点质量正常的来源可成为目标。</p>
                    {draft.priority.map((id, index) => (
                      <div className="redundancy-priority" key={index}>
                        <span className="redundancy-priority-index mono" aria-hidden="true">{String(index + 1).padStart(2, '0')}</span>
                        <label className="field">
                          <span>第 {index + 1} 优先来源</span>
                          <select required value={id} onChange={(e) => update('priority', draft.priority.map((old, i) => (i === index ? e.target.value : old)))}>
                            {sourceOptions(id)}
                          </select>
                        </label>
                        <button className="button button-small button-outline" type="button" onClick={() => update('priority', draft.priority.filter((_, i) => i !== index))}>移除</button>
                      </div>
                    ))}
                    <div>
                      <button className="button button-secondary button-small" type="button" disabled={draft.priority.length >= members.length} onClick={() => update('priority', [...draft.priority, members.find((s) => !draft.priority.includes(s.id))?.id ?? ''])}>添加候选来源</button>
                    </div>
                  </div>
                </fieldset>

                <fieldset className="redundancy-card redundancy-card-compare" disabled={save.isPending}>
                  <div className="redundancy-card-header">
                    <h3>差异告警策略</h3>
                    <StatusBadge state={draft.compare_enabled ? 'warning' : 'unknown'} label={draft.compare_enabled ? '已开启 · 仅告警不切源' : '默认关闭'} compact />
                  </div>
                  <label className="checkbox-field">
                    <input type="checkbox" checked={draft.compare_enabled} onChange={(e) => update('compare_enabled', e.target.checked)} />
                    开启后台持续差异告警（不会因差异自动切源）
                  </label>
                  <div className="redundancy-compare-pair">
                    <label className="field">
                      <span>比较来源一</span>
                      <select required={draft.compare_enabled} value={draft.left_source_id} onChange={(e) => update('left_source_id', e.target.value)}>
                        {sourceOptions(draft.left_source_id)}
                      </select>
                    </label>
                    <span className="redundancy-compare-vs" aria-hidden="true">⇄</span>
                    <label className="field">
                      <span>比较来源二</span>
                      <select required={draft.compare_enabled} value={draft.right_source_id} onChange={(e) => update('right_source_id', e.target.value)}>
                        {sourceOptions(draft.right_source_id)}
                      </select>
                    </label>
                  </div>
                  <div className="redundancy-tolerance-grid">
                    {compareTimings.map(([key, label, max]) => (
                      <label className="field" key={key}>
                        <span>{label}</span>
                        <input required type="number" min={1} max={max} step={1} value={draft[key]} onChange={(e) => update(key, Number(e.target.value))} />
                      </label>
                    ))}
                    <label className="field">
                      <span>数值允许绝对偏差</span>
                      <input required type="number" min={0} step="any" value={draft.absolute_tolerance} onChange={(e) => update('absolute_tolerance', Number(e.target.value))} />
                    </label>
                    <label className="field">
                      <span>数值允许相对偏差（0～1，0.01 = 1%）</span>
                      <input required type="number" min={0} max={1} step="any" value={draft.relative_tolerance} onChange={(e) => update('relative_tolerance', Number(e.target.value))} />
                    </label>
                  </div>
                  <p className="redundancy-card-hint">差异需超过绝对/相对容差的较大者；开关量和字符串直接比较。通信异常、坏质量及时间差过大的数据不比较；“不可比较”不代表原告警已恢复。</p>
                </fieldset>

                {stale ? (
                  <div className="form-error redundancy-stale-alert" role="alert">
                    <span>策略已被其他操作修改，请重新加载后编辑。</span>
                    <button className="button button-small button-outline" type="button" onClick={() => { setDraft(view.policy); save.reset(); }}>重新加载策略</button>
                  </div>
                ) : null}
                {save.error ? <div className="form-error" role="alert">{apiErrorMessage(save.error)}</div> : null}
                {message ? <p role="status" className="success-banner">{message}</p> : null}
              </form>
            </div>
          ) : (
            <div id="redundancy-panel-monitor" className="redundancy-panel" role="tabpanel" aria-labelledby="redundancy-tab-monitor">
              <section className="redundancy-card" aria-label="在线 Session 参与方式">
                <div className="redundancy-card-header">
                  <h3>在线 Session 参与方式</h3>
                  <StatusBadge state={view.policy.enabled ? 'good' : 'unknown'} label={view.policy.enabled ? '组自动切源已开启' : '组自动切源关闭'} compact />
                </div>
                <p className="redundancy-card-hint">手动写入 SelectedSourceId 或使用原“切源”操作，会把该 Session 本组设为手动固定。开启组策略不会强行接管已有 Session；调整下拉框后请点击下方“保存会话参与设置”生效。</p>
                {group.pendingCommandCount > 0 ? (
                  <InlineNotice tone="warning">
                    <p>本组有 {formatNumber(group.pendingCommandCount)} 条待处理命令，会话参与方式设置已锁定。</p>
                  </InlineNotice>
                ) : null}
                {staleSessionIds.length > 0 ? (
                  <div className="form-error" role="alert">
                    所修改会话的路由版本已变化或会话已结束，请先重置修改后重新核对。
                  </div>
                ) : null}
                {invalidAutoStaged ? (
                  <div className="form-error" role="alert">
                    本组自动切源策略当前已关闭，不能保存“跟随自动”设置；请重置或先开启组策略。
                  </div>
                ) : null}
                {sessionError ? <div className="form-error" role="alert">{sessionError}</div> : null}
                {sessionMessage ? <div className="success-banner" role="status">{sessionMessage}</div> : null}
                {sessions.length ? (
                  <>
                    <div className="table-scroll table-scroll-frame">
                      <table className="data-table">
                        <thead><tr><th>Session</th><th>实际来源</th><th>参与方式</th></tr></thead>
                        <tbody>
                          {sessions.map((session) => {
                            const route = view.routes[session.id];
                            const staged = stagedSessions[session.id];
                            const effectiveAutomatic = staged ? staged.automatic : Boolean(route?.automatic);
                            return (
                              <tr key={session.id} className={staged ? 'redundancy-staged-row' : undefined}>
                                <td title={`${session.clientName || '匿名客户端'} · ${session.id}`}>
                                  <div className="redundancy-session-cell">
                                    <strong>{shortClientName(session.clientName)}</strong>
                                    {staged ? <span className="redundancy-staged-tag">待保存</span> : null}
                                  </div>
                                  <span className="sub-cell mono">{shortSessionId(session.id)}</span>
                                </td>
                                <td className="mono">{route?.source_id || '未选择'}</td>
                                <td>
                                  <select
                                    aria-label={`${session.id} 参与方式`}
                                    value={effectiveAutomatic ? 'auto' : 'manual'}
                                    disabled={!route || savingSessions || group.pendingCommandCount > 0}
                                    onChange={(e) => route && stageSessionMode(session.id, e.target.value === 'auto', route)}
                                  >
                                    <option value="manual">手动固定</option>
                                    <option value="auto" disabled={!view.policy.enabled}>跟随自动{!view.policy.enabled ? '（组策略未开启）' : ''}</option>
                                  </select>
                                </td>
                              </tr>
                            );
                          })}
                        </tbody>
                      </table>
                    </div>
                    <div className="redundancy-session-actions">
                      <span role="status">
                        {dirtySessionCount > 0 ? `已暂存 ${dirtySessionCount} 个会话修改，尚未提交` : '当前无待保存的会话参与修改'}
                      </span>
                      <div>
                        <button className="button button-small button-outline" type="button" disabled={dirtySessionCount === 0 || savingSessions} onClick={resetStagedSessions}>重置修改</button>
                        <button
                          className="button button-small button-primary"
                          type="button"
                          disabled={dirtySessionCount === 0 || savingSessions || group.pendingCommandCount > 0 || staleSessionIds.length > 0 || invalidAutoStaged}
                          onClick={() => void saveStagedSessions()}
                        >
                          {savingSessions ? '正在保存…' : '保存会话参与设置'}
                        </button>
                      </div>
                    </div>
                  </>
                ) : (
                  <p className="redundancy-card-hint">暂无在线 Session</p>
                )}
              </section>

              <section className="redundancy-card" aria-label="实时比对与来源资格">
                <div className="redundancy-card-header">
                  <h3>当前检测结果</h3>
                  <StatusBadge state={view.difference_alarm_active ? 'warning' : view.comparison_state === 'Equal' ? 'good' : 'unknown'} label={comparisonLabels[view.comparison_state] || view.comparison_state} compact />
                </div>
                <dl className="redundancy-monitor-stats">
                  <div><dt>已比较点数</dt><dd className="mono">{formatNumber(view.compared_count)}</dd></div>
                  <div><dt>跳过点数</dt><dd className="mono">{formatNumber(view.skipped_count)}</dd></div>
                  <div><dt>持续差异</dt><dd className={`mono${view.difference_count > 0 ? ' text-warning' : ''}`}>{formatNumber(view.difference_count)}</dd></div>
                  <div><dt>候选健康源</dt><dd className="mono">{view.health.filter((item) => item.healthy).length} / {view.health.length}</dd></div>
                </dl>
                <p className="redundancy-monitor-meta">
                  <span>最近检测：<span className="mono">{formatDateTime(view.evaluated_at)}</span></span>
                  <span>最近切源：<span className="mono">{formatDateTime(view.last_switch_at)}</span></span>
                </p>
                {view.last_switch_reason ? <p className="redundancy-card-hint">{view.last_switch_reason}</p> : null}
                {view.last_error ? <p className="text-warning">{view.last_error}</p> : null}
                {view.difference_alarm_active ? <p className="text-warning" role="status">数据差异告警尚未恢复；当前不可比较时会保留原告警。</p> : null}
                {view.health.length > 0 ? (
                  <div className="table-scroll table-scroll-frame">
                    <table className="data-table">
                      <thead><tr><th>来源</th><th>自动切源资格</th><th>原因</th></tr></thead>
                      <tbody>
                        {view.health.map((h) => (
                          <tr key={h.source_id}>
                            <td className="mono">{h.source_id}</td>
                            <td><StatusBadge compact state={h.healthy ? 'good' : 'bad'} label={h.healthy ? '正常（仍需满足确认时间）' : '不可用'} /></td>
                            <td>{h.reason}</td>
                          </tr>
                        ))}
                      </tbody>
                    </table>
                  </div>
                ) : (
                  <p className="redundancy-card-hint">暂无来源资格检测记录。</p>
                )}
                {view.differences.length ? (
                  <>
                    <p className="redundancy-card-hint">以下最多显示 20 个差异点，告警中心保留发生及恢复记录。</p>
                    <div className="table-scroll table-scroll-frame">
                      <table className="data-table">
                        <thead><tr><th>KKS</th><th>{view.policy.left_source_id}</th><th>{view.policy.right_source_id}</th><th>持续起点</th></tr></thead>
                        <tbody>
                          {view.differences.map((d) => (
                            <tr key={d.node_id}>
                              <td className="mono">{d.node_id}</td>
                              <td className="mono">{String(d.left)}</td>
                              <td className="mono">{String(d.right)}</td>
                              <td className="mono">{formatDateTime(d.since)}</td>
                            </tr>
                          ))}
                        </tbody>
                      </table>
                    </div>
                  </>
                ) : null}
              </section>
            </div>
          )}
        </div>
      </div>
    </Modal>
  );
}
