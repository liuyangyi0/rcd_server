import { useMemo, useState } from 'react';
import { ArrowLeftRight, ChevronDown, Lock, Pencil, Plus, RotateCcw, Trash2 } from 'lucide-react';
import { useMutation, useQueries, useQueryClient } from '@tanstack/react-query';
import { api, apiErrorMessage } from '../api/client';
import { queryKeys, useGroups, useSessions, useSources } from '../api/queries';
import { getRedundancy, redundancyKey } from '../api/redundancy';
import type { Group } from '../api/types';
import { DeleteConfirmModal } from '../features/config/DeleteConfirmModal';
import { GroupFormModal } from '../features/config/GroupFormModal';
import { SourceSwitchDialog } from '../features/selection/SourceSwitchDialog';
import { GroupDetailDrawer } from '../features/selection/GroupDetailDrawer';
import { RedundancyDialog } from '../features/selection/RedundancyDialog';
import { EmptyState, ErrorState, LoadingState } from '../components/PageState';
import { PageHeader } from '../components/PageHeader';
import { StatusBadge } from '../components/StatusBadge';
import { useRelativeTick } from '../hooks/useRelativeTick';
import { formatNumber, formatRelativeTime, shortClientName, shortSessionId } from '../lib/format';
import { stateLabel } from '../lib/labels';
import { sourceHealth } from '../lib/status';
import { sourceHasGroup, sourceSelectableForGroup } from '../lib/sourceGroups';
import { useSessionSelection } from '../hooks/useSessionSelection';
import '../features/selection/SelectionLayout.css';

export default function GroupsPage() {
  useRelativeTick();
  const client = useQueryClient();
  const groupsQuery = useGroups();
  const sourcesQuery = useSources();
  const sessionsQuery = useSessions();
  const groups = groupsQuery.data ?? [];
  const sources = sourcesQuery.data ?? [];
  const sessions = sessionsQuery.data ?? [];
  const redundancyQueries = useQueries({
    queries: groups.map((group) => ({
      queryKey: redundancyKey(group.id),
      queryFn: () => getRedundancy(group.id),
      retry: false,
      staleTime: 30_000,
      refetchOnWindowFocus: false,
    })),
  });
  const redundancyMap = new Map(groups.map((group, index) => [group.id, redundancyQueries[index]]));
  const { sessionId, setSessionId, session: effectiveSession } = useSessionSelection(sessions);
  const [formGroup, setFormGroup] = useState<Group | 'new'>();
  const [switchState, setSwitchState] = useState<{ group: Group; mode: 'session' | 'default'; sessionId: string }>();
  const [deleteGroup, setDeleteGroup] = useState<Group>();
  const [detailGroupId, setDetailGroupId] = useState<string>();
  const [redundancyGroupId, setRedundancyGroupId] = useState<string>();
  const [routeFilter, setRouteFilter] = useState<'all' | 'deviated' | 'attention'>('all');
  const [message, setMessage] = useState('');
  const sessionEnded = Boolean(sessionId && !effectiveSession && sessionsQuery.isSuccess);
  const sourceMap = useMemo(() => new Map(sources.map((source) => [source.id, source])), [sources]);
  const detailGroup = groups.find((group) => group.id === detailGroupId);
  const deviationCount = groups.filter((group) => effectiveSession && (effectiveSession.selectedSources[group.id] ?? group.defaultSourceId) !== group.defaultSourceId).length;
  const lockedGroupCount = groups.filter((group) => group.pendingCommandCount > 0).length;
  const totalPendingCommands = groups.reduce((sum, group) => sum + group.pendingCommandCount, 0);
  const visibleGroups = groups.filter((group) => {
    if (routeFilter === 'all') return true;
    const selectedId = effectiveSession ? (effectiveSession.selectedSources[group.id] ?? group.defaultSourceId) : '';
    const deviated = Boolean(effectiveSession && selectedId !== group.defaultSourceId);
    if (routeFilter === 'deviated') return deviated;
    const activeSource = sourceMap.get(effectiveSession ? selectedId : group.defaultSourceId);
    const activeHealth = sourceHealth(activeSource);
    const diffAlarm = Boolean(redundancyMap.get(group.id)?.data?.difference_alarm_active);
    return group.pendingCommandCount > 0 || diffAlarm || activeHealth !== 'good';
  });

  const removeMutation = useMutation({
    mutationFn: (group: Group) => api.deleteGroup(group.id, group.selectionRevision),
    onSuccess: async (_, group) => {
      await Promise.all([
        client.invalidateQueries({ queryKey: queryKeys.groups }),
        client.invalidateQueries({ queryKey: queryKeys.allSources }),
        client.invalidateQueries({ queryKey: queryKeys.overview }),
      ]);
      setMessage(`分组 ${group.id} 已删除`);
      setDeleteGroup(undefined);
      setDetailGroupId(undefined);
    },
  });

  const loading = groupsQuery.isLoading || sourcesQuery.isLoading || sessionsQuery.isLoading;
  const firstError = groupsQuery.error ?? sourcesQuery.error ?? sessionsQuery.error;

  const refreshAll = () => {
    void Promise.all([
      groupsQuery.refetch(),
      sourcesQuery.refetch(),
      sessionsQuery.refetch(),
      client.invalidateQueries({ queryKey: ['redundancy'] }),
    ]);
  };

  return (
    <div className="page groups-workbench">
      <PageHeader
        title="分组与选源"
        code="GROUPS"
        description="每个 OPC Session 按整逻辑设备组独立选源；自动切源与差异告警默认关闭，手动切源会退出自动。"
        actions={<button className="button button-primary" type="button" onClick={() => setFormGroup('new')}><Plus aria-hidden="true" size={16} />新建分组</button>}
      />

      <section className="session-context-bar groups-session-bar" aria-label="当前查看会话">
        <label className="field inline-field session-context-picker">
          <span>当前查看会话</span>
          <select value={sessionId} onChange={(event) => setSessionId(event.target.value)} disabled={sessions.length === 0}>
            <option value="">{sessions.length === 0 ? '暂无在线会话' : '选择在线会话'}</option>
            {sessionEnded ? <option value={sessionId}>{shortSessionId(sessionId)}（已结束）</option> : null}
            {sessions.map((session) => <option key={session.id} value={session.id}>{shortClientName(session.clientName)} · {shortSessionId(session.id)} · {session.remoteAddress}</option>)}
          </select>
        </label>
        <div className="session-context-stat"><span>在线 Session</span><strong className="mono">{sessions.length}</strong></div>
        <div className="session-context-stat"><span>路由偏差</span><strong className={`mono ${effectiveSession ? (deviationCount ? 'text-warning' : 'text-good') : 'text-muted'}`}>{effectiveSession ? `${deviationCount} / ${groups.length}` : '—'}</strong></div>
        <div className="session-context-stat" title={totalPendingCommands > 0 ? `共 ${formatNumber(totalPendingCommands)} 条待处理命令锁定选源` : '当前无待处理命令锁定'}>
          <span>命令锁组</span>
          <strong className={`mono ${lockedGroupCount > 0 ? 'text-warning' : 'text-muted'}`}>{formatNumber(lockedGroupCount)} 组</strong>
        </div>
        <div className="context-actions"><button className="button button-secondary button-small" type="button" onClick={refreshAll}><RotateCcw aria-hidden="true" size={15} />刷新</button></div>
      </section>
      {sessionEnded ? <div className="form-error" role="status">原目标 Session {shortSessionId(sessionId)} 已结束，已禁用按 Session 切源；请显式选择其他在线会话，不会自动更换目标。</div> : null}

      {message ? <div className="success-banner" role="status">{message}<button type="button" onClick={() => setMessage('')}>关闭</button></div> : null}

      <section className="table-panel content-panel groups-route-panel">
        <div className="panel-heading groups-panel-heading">
          <div className="groups-panel-head-left">
            <h2>逻辑组路由列表</h2>
            <span className="count-badge">{formatNumber(visibleGroups.length)}</span>
            {groups.length > 0 ? (
              <div className="tabs-bar groups-quick-filters" role="group" aria-label="逻辑组快速筛选">
                <button type="button" className={`tab-pill${routeFilter === 'all' ? ' active' : ''}`} aria-pressed={routeFilter === 'all'} onClick={() => setRouteFilter('all')}>全部</button>
                <button type="button" className={`tab-pill${routeFilter === 'deviated' ? ' active' : ''}`} aria-pressed={routeFilter === 'deviated'} onClick={() => setRouteFilter('deviated')}>偏离默认</button>
                <button type="button" className={`tab-pill${routeFilter === 'attention' ? ' active' : ''}`} aria-pressed={routeFilter === 'attention'} onClick={() => setRouteFilter('attention')}>告警或锁定</button>
              </div>
            ) : null}
          </div>
          <div className="groups-inline-legend" aria-hidden="true">
            <span><i className="legend-swatch legend-session" />Session 路由</span>
            <span><i className="legend-swatch legend-default" />新会话·计算</span>
          </div>
        </div>
        {loading ? <LoadingState /> : firstError ? <ErrorState error={firstError} onRetry={refreshAll} /> : groups.length === 0 ? <EmptyState title="尚未配置分组" description="创建第一个分组后，可在“下级来源”中添加来源。" action={<button className="button button-primary" type="button" onClick={() => setFormGroup('new')}><Plus aria-hidden="true" size={16} />新建分组</button>} /> : visibleGroups.length === 0 ? (
          <EmptyState
            title="没有匹配的逻辑组"
            description="当前筛选条件下没有符合的逻辑设备组。"
            action={<button className="button button-secondary" type="button" onClick={() => setRouteFilter('all')}>重置筛选</button>}
          />
        ) : (
          <div className="table-scroll table-scroll-frame"><table className="data-table responsive-table groups-route-table groups-route-table-compact"><thead><tr><th>逻辑设备组</th><th>Session 选中源</th><th>默认源</th><th>选中源健康</th><th>默认源质量</th><th>自动切源</th><th>成员 / 命令</th><th>选源版本</th><th className="align-right">操作</th></tr></thead><tbody>{visibleGroups.map((group) => {
            const selectedId = effectiveSession ? (effectiveSession.selectedSources[group.id] ?? group.defaultSourceId) : '';
            const source = sourceMap.get(selectedId);
            const health = sourceHealth(source);
            const quality = group;
            const deviated = Boolean(effectiveSession && selectedId !== group.defaultSourceId);
            const alternativeCount = sources.filter((item) => item.id !== selectedId && sourceHasGroup(item, group.id) && sourceSelectableForGroup(item, group.id)).length;
            const healthyMembers = sources.filter((item) => sourceHasGroup(item, group.id) && sourceHealth(item) === 'good').length;
            const switchDisabledReason = !effectiveSession ? '请先选择在线 Session' : group.pendingCommandCount > 0 ? '本组有待处理命令，选源已锁定' : alternativeCount === 0 ? '本组没有其他可选来源' : undefined;
            const redundancyQuery = redundancyMap.get(group.id);
            const redundancyPolicy = redundancyQuery?.data?.policy;
            const autoEnabled = Boolean(redundancyPolicy?.enabled);
            const compareEnabled = Boolean(redundancyPolicy?.compare_enabled);
            const diffAlarmActive = Boolean(redundancyQuery?.data?.difference_alarm_active);
            const capsuleLabel = redundancyPolicy
              ? (autoEnabled ? '自动切源：已开启' : '自动切源：关闭')
              : redundancyQuery?.isError
                ? '自动切源：未确认'
                : '自动切源：关闭';
            const capsuleTone = diffAlarmActive
              ? 'is-warning'
              : autoEnabled
                ? 'is-enabled'
                : '';
            const rowTone = health === 'bad'
              ? 'bad'
              : (health === 'warning' || group.pendingCommandCount > 0 || diffAlarmActive)
                ? 'warning'
                : health;
            return <tr key={group.id} className={`${detailGroupId === group.id ? 'selected-row ' : ''}health-row health-row-${rowTone}`}>
              <td data-label="逻辑设备组"><button className="group-name-button" type="button" onClick={() => setDetailGroupId(group.id)}><strong>{group.name || group.id}</strong><span className="mono">{group.id}</span></button></td>
              <td data-label="此 Session 选中源">
                <span className={`route-chip route-chip-session mono${effectiveSession && selectedId ? '' : ' is-empty'}`}>{effectiveSession ? selectedId || '未设置' : '—'}</span>
                {deviated ? <span className="route-deviation route-deviation-block">偏离默认</span> : <span className="sub-cell">{effectiveSession ? '与默认一致' : sessionEnded ? '目标会话已结束' : '尚未选择会话'}</span>}
              </td>
              <td data-label="新 Session 默认源">
                <span className={`route-chip route-chip-default mono${group.defaultSourceId ? '' : ' is-empty'}`}>{group.defaultSourceId || '未设置'}</span>
                <span className="sub-cell">新会话 · 计算</span>
              </td>
              <td data-label="选中源健康">
                <StatusBadge state={health} label={source ? (!source.enabled ? '已停用' : stateLabel(source.connectionState)) : '未知'} compact />
                <span className="sub-cell">{source ? `${stateLabel(source.sessionState)} · ${stateLabel(source.subscriptionState)}` : '未找到来源'}</span>
              </td>
              <td data-label="默认源质量">
                {quality?.qualityKnown ? (
                  <span className="quality-stack mono">
                    <span className="text-good">Good {formatNumber(quality.goodPoints)}</span>
                    <span className={quality.badPoints ? 'text-bad' : 'text-muted'}>Bad {formatNumber(quality.badPoints)}</span>
                  </span>
                ) : (
                  <span className="text-muted">目录 <span className="mono">{formatNumber(quality?.totalPoints ?? 0)}</span> 点</span>
                )}
              </td>
              <td data-label="自动切源">
                <button
                  className={`auto-switch-capsule ${capsuleTone}`.trim()}
                  type="button"
                  aria-label={`配置 ${group.id} 自动切源与差异告警（${capsuleLabel}）`}
                  title="点击配置自动切源策略、会话参与及数据差异告警"
                  onClick={() => setRedundancyGroupId(group.id)}
                >
                  <span className="capsule-dot" aria-hidden="true" />
                  <span>{capsuleLabel}</span>
                </button>
                {diffAlarmActive ? (
                  <span className="sub-cell text-warning">差异告警触发中</span>
                ) : redundancyPolicy ? (
                  <span className="sub-cell">差异：{compareEnabled ? '开' : '关'}{redundancyPolicy.default_automatic ? ' · 默认跟随' : ''}</span>
                ) : redundancyQuery?.isError ? (
                  <span className="sub-cell">点击核对策略</span>
                ) : null}
              </td>
              <td data-label="成员 / 命令">
                <span className="mono" title={`${group.sourceCount} 个成员，其中 ${healthyMembers} 个在线健康`}>{healthyMembers}/{group.sourceCount} 健康</span>
                {group.pendingCommandCount > 0 ? (
                  <span className="sub-cell">
                    <span className="pill-badge pill-warning group-lock-badge" title={`本组有 ${group.pendingCommandCount} 条待处理命令，选源已锁定`}>
                      <Lock size={12} aria-hidden="true" />锁定 {formatNumber(group.pendingCommandCount)}
                    </span>
                  </span>
                ) : (
                  <span className="sub-cell">无命令锁</span>
                )}
              </td>
              <td data-label="选源版本">
                <span className="mono">{effectiveSession ? `r${effectiveSession.routeRevisions[group.id] ?? group.selectionRevision}` : '—'}</span>
                <span className="sub-cell">{formatRelativeTime(group.lastSelectedAt)}</span>
              </td>
              <td data-label="操作" className="align-right">
                <div className="row-actions">
                  <button className="button button-small button-outline btn-compact" type="button" disabled={Boolean(switchDisabledReason)} title={switchDisabledReason} onClick={() => setSwitchState({ group, mode: 'session', sessionId })}><ArrowLeftRight size={14} aria-hidden="true" />{alternativeCount ? '切源' : '无可切来源'}</button>
                  <button className="icon-button icon-action-btn" type="button" title="查看详情" aria-label={`查看 ${group.id}`} onClick={() => setDetailGroupId(group.id)}><ChevronDown size={15} aria-hidden="true" /></button>
                  <button className="icon-button icon-action-btn" type="button" title="编辑分组" aria-label={`编辑 ${group.id}`} onClick={() => setFormGroup(group)}><Pencil size={15} aria-hidden="true" /></button>
                  <button className="icon-button icon-action-btn danger-icon" type="button" title="删除分组" aria-label={`删除 ${group.id}`} onClick={() => { removeMutation.reset(); setDeleteGroup(group); }}><Trash2 size={15} aria-hidden="true" /></button>
                </div>
              </td>
            </tr>;
          })}</tbody></table></div>
        )}
      </section>

      {sessions.length > 0 && groups.length > 0 ? <details className="session-route-comparison"><summary>在线 Session 路由对照 <span>查看 {sessions.length} 个 Session 在各分组的实际来源</span></summary><div className="table-scroll table-scroll-frame"><table className="data-table compact-table"><thead><tr><th>Session</th><th>远端</th>{groups.map((group) => <th key={group.id}>{group.name || group.id}</th>)}<th>最后活动</th></tr></thead><tbody>{sessions.map((session) => <tr key={session.id}><td title={session.clientName}><strong>{shortClientName(session.clientName)}</strong><span className="sub-cell mono" title={session.id}>{shortSessionId(session.id)}</span></td><td>{session.remoteAddress}</td>{groups.map((group) => { const selected = session.selectedSources[group.id] ?? group.defaultSourceId; const different = selected !== group.defaultSourceId; return <td key={group.id} className={different ? 'text-blue' : ''}>{selected || '未设置'}<span className="sub-cell">{different ? '偏离默认' : '与默认一致'}</span></td>; })}<td>{formatRelativeTime(session.lastSeenAt)}</td></tr>)}</tbody></table></div></details> : null}

      {detailGroup ? <GroupDetailDrawer key={detailGroup.id} group={detailGroup} sources={sources} sessions={sessions} sessionId={sessionId} onSessionChange={setSessionId} onClose={() => setDetailGroupId(undefined)} /> : null}
      {groups.find((g) => g.id === redundancyGroupId) ? <RedundancyDialog key={redundancyGroupId} group={groups.find((g) => g.id === redundancyGroupId)!} sources={sources} sessions={sessions} onClose={() => setRedundancyGroupId(undefined)} /> : null}
      <GroupFormModal open={Boolean(formGroup)} group={formGroup === 'new' ? undefined : formGroup} onClose={() => setFormGroup(undefined)} onSaved={setMessage} />
      {switchState ? <SourceSwitchDialog open mode={switchState.mode} group={groups.find((group) => group.id === switchState.group.id) ?? switchState.group} sources={sources.filter((source) => sourceHasGroup(source, switchState.group.id))} sessions={sessions} initialSessionId={switchState.sessionId} onClose={() => setSwitchState(undefined)} onSuccess={setMessage} /> : null}
      <DeleteConfirmModal open={Boolean(deleteGroup)} title="删除分组" subject={deleteGroup?.id ?? ''} pending={removeMutation.isPending} error={removeMutation.error ? apiErrorMessage(removeMutation.error) : undefined} onClose={() => setDeleteGroup(undefined)} onConfirm={() => deleteGroup && removeMutation.mutate(deleteGroup)} />
    </div>
  );
}
