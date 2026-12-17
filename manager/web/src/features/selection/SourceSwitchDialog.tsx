import { useEffect, useMemo, useRef, useState } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import { Check, Info } from 'lucide-react';
import type { Group, Source, UaSession } from '../../api/types';
import { api, ApiError, apiErrorMessage } from '../../api/client';
import { queryKeys, useSelectSessionSource, useSetDefaultSource, useSwitchGroupSource } from '../../api/queries';
import { Modal } from '../../components/Modal';
import { InlineNotice } from '../../components/InlineNotice';
import { StatusBadge } from '../../components/StatusBadge';
import { formatNumber, shortSessionId } from '../../lib/format';
import { catalogStateLabel } from '../../lib/labels';
import { sourceHealth, sourceHealthLabel, sourceSelectable } from '../../lib/status';

export type SwitchScope = 'all_and_default' | 'single_session' | 'default_only';

interface SourceSwitchDialogProps {
  open: boolean;
  group: Group;
  sources: Source[];
  sessions: UaSession[];
  initialScope?: SwitchScope;
  initialSessionId?: string;
  onClose: () => void;
  onSuccess?: (message: string) => void;
}

export function SourceSwitchDialog({
  open,
  group,
  sources,
  sessions,
  initialScope = 'all_and_default',
  initialSessionId,
  onClose,
  onSuccess,
}: SourceSwitchDialogProps) {
  const queryClient = useQueryClient();
  const [scope, setScope] = useState<SwitchScope>(initialScope);
  const [sessionId, setSessionId] = useState('');
  const [sourceId, setSourceId] = useState('');
  const [riskConfirmed, setRiskConfirmed] = useState(false);
  const [initialGroupRevision, setInitialGroupRevision] = useState(group.selectionRevision);
  const [initialSessionRevision, setInitialSessionRevision] = useState(1);
  const [refreshing, setRefreshing] = useState(false);
  const [refreshError, setRefreshError] = useState('');
  const wasOpen = useRef(false);
  const openTokenRef = useRef(0);

  const sourceById = useMemo(() => new Map(sources.map((item) => [item.id, item])), [sources]);
  const sourceName = (id: string) => (id ? (sourceById.get(id)?.name || id) : '未选源');
  const hasSelectable = useMemo(() => sources.some((source) => sourceSelectable(source)), [sources]);

  const switchGroupMutation = useSwitchGroupSource();
  const sessionMutation = useSelectSessionSource();
  const defaultMutation = useSetDefaultSource();

  const session = useMemo(() => sessions.find((item) => item.id === sessionId), [sessionId, sessions]);
  const currentSourceId = scope === 'single_session'
    ? (session ? (session.selectedSources[group.id] ?? group.defaultSourceId) : '')
    : group.defaultSourceId;

  const liveRevision = scope === 'single_session'
    ? (session?.routeRevisions[group.id] ?? initialSessionRevision)
    : group.selectionRevision;
  const activeInitialRevision = scope === 'single_session' ? initialSessionRevision : initialGroupRevision;

  const mutationError = switchGroupMutation.error ?? sessionMutation.error ?? defaultMutation.error;
  const isRevisionConflict = mutationError instanceof ApiError && mutationError.code === 'revision_conflict';
  const pending = switchGroupMutation.isPending || sessionMutation.isPending || defaultMutation.isPending || refreshing;

  const resetMutations = () => {
    switchGroupMutation.reset();
    sessionMutation.reset();
    defaultMutation.reset();
    setRefreshError('');
  };

  const preferredSourceId = (currentId: string) =>
    sources.find((source) => source.id !== currentId && sourceSelectable(source) && sourceHealth(source) === 'good')?.id
    ?? sources.find((source) => source.id !== currentId && sourceSelectable(source))?.id
    ?? (sources.find((source) => source.id === currentId && sourceSelectable(source))?.id ?? '');

  useEffect(() => {
    if (open && !wasOpen.current) {
      openTokenRef.current += 1;
      const nextScope = initialScope;
      const nextSessionId = initialSessionId ?? sessions[0]?.id ?? '';
      const selectedSession = sessions.find((item) => item.id === nextSessionId);
      const currentId = nextScope === 'single_session'
        ? (selectedSession ? (selectedSession.selectedSources[group.id] ?? group.defaultSourceId) : '')
        : group.defaultSourceId;

      setScope(nextScope);
      setSessionId(nextSessionId);
      setInitialGroupRevision(group.selectionRevision);
      setInitialSessionRevision(selectedSession?.routeRevisions[group.id] ?? 1);
      setSourceId(preferredSourceId(currentId));
      setRiskConfirmed(false);
      setRefreshing(false);
      resetMutations();
    } else if (!open && wasOpen.current) {
      openTokenRef.current += 1;
      setRefreshing(false);
      setRefreshError('');
    }
    wasOpen.current = open;
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [group.defaultSourceId, group.id, group.selectionRevision, initialScope, initialSessionId, open, sessions]);

  const selectedSource = sources.find((source) => source.id === sourceId);
  const selectedHealth = sourceHealth(selectedSource);
  const selectedUnavailable = Boolean(selectedSource && !sourceSelectable(selectedSource));
  const needsRiskConfirm = Boolean(selectedSource && (selectedSource.badPoints > 0 || selectedHealth !== 'good'));
  const sessionUnavailable = scope === 'single_session' && !session;

  const allSessionsAlreadyOnTarget = useMemo(
    () => sessions.every((item) => (item.selectedSources[group.id] ?? group.defaultSourceId) === sourceId),
    [group.defaultSourceId, group.id, sessions, sourceId],
  );

  const unchanged = Boolean(sourceId) && (
    scope === 'all_and_default'
      ? (sourceId === group.defaultSourceId && allSessionsAlreadyOnTarget)
      : sourceId === currentSourceId
  );

  const canSubmit = !pending
    && !sessionUnavailable
    && Boolean(sourceId)
    && !selectedUnavailable
    && !unchanged
    && (!needsRiskConfirm || riskConfirmed);

  const handleScopeChange = (nextScope: SwitchScope) => {
    setScope(nextScope);
    setRiskConfirmed(false);
    resetMutations();
    if (nextScope === 'single_session') {
      const nextSession = sessions.find((item) => item.id === sessionId) ?? sessions[0];
      if (nextSession) {
        setSessionId(nextSession.id);
        setInitialSessionRevision(nextSession.routeRevisions[group.id] ?? 1);
      }
    }
  };

  const handleSessionChange = (nextSessionId: string) => {
    setSessionId(nextSessionId);
    const nextSession = sessions.find((item) => item.id === nextSessionId);
    setInitialSessionRevision(nextSession?.routeRevisions[group.id] ?? 1);
    setRiskConfirmed(false);
    resetMutations();
  };

  const handleSubmit = async () => {
    if (!canSubmit) return;
    const token = openTokenRef.current;
    const targetGroupId = group.id;
    const targetGroupLabel = group.name || group.id;
    const targetSourceId = sourceId;
    const targetName = selectedSource?.name || sourceId;
    const targetSession = session;
    setRefreshError('');
    try {
      if (scope === 'all_and_default') {
        const result = await switchGroupMutation.mutateAsync({
          groupId: targetGroupId,
          input: {
            sourceId: targetSourceId,
            updateDefault: true,
            applyAllSessions: true,
            revision: initialGroupRevision,
          },
        });
        onSuccess?.(`分组“${targetGroupLabel}”已切换至 ${targetName}（更新默认源，同步切换 ${result.switchedSessions} 台在线上位机）`);
      } else if (scope === 'single_session') {
        if (!targetSession) return;
        await sessionMutation.mutateAsync({
          sessionId: targetSession.id,
          groupId: targetGroupId,
          input: { sourceId: targetSourceId, revision: initialSessionRevision },
        });
        onSuccess?.(`上位机 ${targetSession.clientName || shortSessionId(targetSession.id)} 已切换至 ${targetName}`);
      } else {
        await defaultMutation.mutateAsync({
          groupId: targetGroupId,
          input: { sourceId: targetSourceId, revision: initialGroupRevision },
        });
        onSuccess?.(`分组“${targetGroupLabel}”的默认源已设为 ${targetName}`);
      }
      if (token === openTokenRef.current) {
        onClose();
      }
    } catch (err) {
      if (err instanceof ApiError && err.status === 409) {
        void Promise.all([
          queryClient.invalidateQueries({ queryKey: queryKeys.groups }),
          queryClient.invalidateQueries({ queryKey: queryKeys.sessions }),
        ]);
      }
    }
  };

  const handleClearDefault = async () => {
    if (pending || !group.defaultSourceId) return;
    const token = openTokenRef.current;
    const targetGroupId = group.id;
    const targetGroupLabel = group.name || group.id;
    resetMutations();
    try {
      await defaultMutation.mutateAsync({
        groupId: targetGroupId,
        input: { sourceId: '', revision: initialGroupRevision },
      });
      onSuccess?.(`分组“${targetGroupLabel}”的默认源已清除`);
      if (token === openTokenRef.current) {
        onClose();
      }
    } catch (err) {
      if (err instanceof ApiError && err.status === 409) {
        void queryClient.invalidateQueries({ queryKey: queryKeys.groups });
      }
    }
  };

  const handleRefreshRevision = async () => {
    const token = openTokenRef.current;
    const targetGroupId = group.id;
    const targetSessionId = sessionId;
    setRefreshing(true);
    setRefreshError('');
    try {
      const [freshGroups, freshSessions] = await Promise.all([
        queryClient.fetchQuery({ queryKey: queryKeys.groups, queryFn: api.groups, staleTime: 0 }),
        queryClient.fetchQuery({ queryKey: queryKeys.sessions, queryFn: api.sessions, staleTime: 0 }),
      ]);
      if (token !== openTokenRef.current) return;
      const freshGroup = freshGroups.find((item) => item.id === targetGroupId);
      if (!freshGroup) {
        setRefreshError('该分组已被删除或不存在，请关闭弹窗后刷新页面。');
        return;
      }
      if (scope === 'single_session') {
        const freshSession = freshSessions.find((item) => item.id === targetSessionId);
        if (!freshSession) {
          setRefreshError('原目标上位机连接已断开，无法刷新版本。');
          return;
        }
        if (freshSession.routeRevisions[targetGroupId] !== undefined) {
          setInitialSessionRevision(freshSession.routeRevisions[targetGroupId]);
        }
      } else {
        const freshSession = freshSessions.find((item) => item.id === targetSessionId);
        if (freshSession && freshSession.routeRevisions[targetGroupId] !== undefined) {
          setInitialSessionRevision(freshSession.routeRevisions[targetGroupId]);
        }
      }
      setInitialGroupRevision(freshGroup.selectionRevision);
      setRiskConfirmed(false);
      resetMutations();
    } catch (err) {
      if (token !== openTokenRef.current) return;
      setRefreshError(apiErrorMessage(err));
    } finally {
      if (token === openTokenRef.current) {
        setRefreshing(false);
      }
    }
  };

  const scopeNotice = scope === 'all_and_default'
    ? '切换后，所有在线上位机将立即从目标采集源读取最新数据，且后续新接入的上位机也会默认使用该采集源。执行中的控制命令固定在原采集源直至完成或超时。'
    : scope === 'single_session'
      ? '仅改变所选上位机的当前选源，不会修改分组默认源或其他在线上位机。'
      : '仅影响之后新接入的上位机连接，不会改变当前已在线上位机的选源。';

  return (
    <Modal
      open={open}
      title={`切换采集源 · ${group.name || group.id}`}
      description={`分组标识：${group.id}${group.defaultSourceId ? ` · 当前默认源：${sourceName(group.defaultSourceId)}` : ' · 当前未设置默认源'}`}
      onClose={pending ? () => undefined : onClose}
      footer={
        <>
          {group.defaultSourceId && scope !== 'single_session' ? (
            <button
              className="button button-subtle-danger"
              type="button"
              disabled={pending}
              onClick={() => void handleClearDefault()}
            >
              清除分组默认源
            </button>
          ) : null}
          <span className="modal-footer-spacer" />
          <button className="button button-secondary" type="button" disabled={pending} onClick={onClose}>取消</button>
          <button className="button button-primary" type="button" disabled={!canSubmit} onClick={() => void handleSubmit()}>
            {pending ? '切换中…' : scope === 'default_only' ? '保存默认源' : '确认切换'}
          </button>
        </>
      }
    >
      <fieldset className="scope-selector" disabled={pending}>
        <legend>切换范围</legend>
        <label className={`scope-option${scope === 'all_and_default' ? ' is-selected' : ''}`}>
          <input
            type="radio"
            name="switch-scope"
            value="all_and_default"
            checked={scope === 'all_and_default'}
            onChange={() => handleScopeChange('all_and_default')}
          />
          <span className="radio-visual">{scope === 'all_and_default' ? <span /> : null}</span>
          <span>
            <strong>同步切换全部在线上位机 + 更新分组默认源</strong>
            <small>推荐 · 当前在线上位机 {sessions.length} 台</small>
          </span>
        </label>

        <label className={`scope-option${scope === 'single_session' ? ' is-selected' : ''}`}>
          <input
            type="radio"
            name="switch-scope"
            value="single_session"
            checked={scope === 'single_session'}
            onChange={() => handleScopeChange('single_session')}
          />
          <span className="radio-visual">{scope === 'single_session' ? <span /> : null}</span>
          <span>
            <strong>仅切换指定单个上位机</strong>
            <small>用于单台上位机对比测试或临时切源</small>
          </span>
        </label>

        <label className={`scope-option${scope === 'default_only' ? ' is-selected' : ''}`}>
          <input
            type="radio"
            name="switch-scope"
            value="default_only"
            checked={scope === 'default_only'}
            onChange={() => handleScopeChange('default_only')}
          />
          <span className="radio-visual">{scope === 'default_only' ? <span /> : null}</span>
          <span>
            <strong>仅修改分组默认源</strong>
            <small>不影响当前已在线上位机的选源</small>
          </span>
        </label>
      </fieldset>

      {scope === 'single_session' ? (
        <div className="selection-section">
          {sessions.length > 0 && session ? (
            <label className="field">
              <span>目标上位机连接</span>
              <select value={sessionId} disabled={pending} onChange={(event) => handleSessionChange(event.target.value)}>
                {sessions.map((item) => {
                  const cur = item.selectedSources[group.id] ?? group.defaultSourceId;
                  return (
                    <option key={item.id} value={item.id}>
                      {item.clientName} ({item.remoteAddress}) · 当前：{sourceName(cur)}
                    </option>
                  );
                })}
              </select>
            </label>
          ) : (
            <InlineNotice tone="warning">
              <p>{sessionId ? '原目标上位机连接已断开，本次单上位机切源已禁用。' : '当前没有在线上位机连接，请选择其他切换范围。'}</p>
            </InlineNotice>
          )}
        </div>
      ) : null}

      <fieldset className="source-options" disabled={pending || sessionUnavailable}>
        <legend>目标采集源</legend>
        {sources.length === 0 ? (
          <div className="source-empty">该分组尚未添加采集源</div>
        ) : (
          sources.map((source) => {
            const health = sourceHealth(source);
            const selected = source.id === sourceId;
            const selectable = sourceSelectable(source);
            const disabledReason = !source.enabled ? '已停用' : catalogStateLabel(source.catalogState);
            return (
              <label key={source.id} className={`source-option${selected ? ' is-selected' : ''}${selectable ? '' : ' is-disabled'}`}>
                <input
                  type="radio"
                  name="target-source"
                  value={source.id}
                  checked={selected}
                  disabled={!selectable}
                  onChange={() => {
                    setSourceId(source.id);
                    setRiskConfirmed(false);
                  }}
                />
                <span className="radio-visual">{selected ? <span /> : null}</span>
                <span className="source-option-content">
                  <span className="source-option-main">
                    <strong>{source.name || source.id}</strong>
                    {source.name && source.name !== source.id ? <code className="source-id-chip">{source.id}</code> : null}
                    <StatusBadge state={health} label={sourceHealthLabel(source)} compact />
                    <span className={health === 'bad' ? 'text-bad' : health === 'warning' ? 'text-warning' : 'text-good'}>
                      {selectable
                        ? (source.qualityKnown
                          ? `正常 ${formatNumber(source.goodPoints)} / 异常 ${formatNumber(source.badPoints)}`
                          : `${formatNumber(source.totalPoints)} 点`)
                        : `不可选 · ${disabledReason}`}
                    </span>
                  </span>
                  <span className="source-option-endpoint">
                    {source.endpoint}
                    {source.lastError ? ` · ${source.lastError}` : ''}
                  </span>
                </span>
              </label>
            );
          })
        )}
      </fieldset>

      {!hasSelectable && sources.length > 0 ? (
        <InlineNotice tone="warning">
          <p>
            {group.defaultSourceId && scope !== 'single_session'
              ? '组内所有采集源当前均已停用、正在扫描或存在点表冲突，暂无法切换至新源。如需解除占用以便删除或调整采集源，请点击下方“清除分组默认源”。'
              : group.defaultSourceId
                ? '组内当前没有可选采集源。如需清除分组默认源，请先切换为“仅修改分组默认源”或“同步切换全部在线上位机 + 更新分组默认源”。'
                : '组内所有采集源当前均已停用、正在扫描或存在点表冲突，暂无法切换。'}
          </p>
        </InlineNotice>
      ) : null}

      <InlineNotice tone={scope === 'default_only' ? 'warning' : 'info'}>
        <p>{scopeNotice}</p>
      </InlineNotice>

      {needsRiskConfirm && selectedSource ? (
        <div className="risk-confirm-box">
          <InlineNotice tone="warning">
            <p>
              目标采集源“{selectedSource.name || selectedSource.id}”当前处于
              <strong>{sourceHealthLabel(selectedSource)}</strong>
              {selectedSource.badPoints > 0 ? `（含 ${formatNumber(selectedSource.badPoints)} 个质量异常点位）` : ''}
              ，切换后上位机将直接收到该源的当前数据与质量状态。
            </p>
          </InlineNotice>
          <label className="confirm-check">
            <input type="checkbox" checked={riskConfirmed} onChange={(event) => setRiskConfirmed(event.target.checked)} />
            <span className="checkbox-visual">{riskConfirmed ? <Check aria-hidden="true" size={14} /> : null}</span>
            <span>已知晓目标采集源存在异常或点位降级，仍确认切换</span>
          </label>
        </div>
      ) : null}

      {unchanged ? (
        <div className="modal-inline-message">
          <Info aria-hidden="true" size={16} />
          当前目标范围已经指向该采集源，无需重复切换。
        </div>
      ) : null}

      {refreshError ? (
        <div className="form-error" role="alert">{refreshError}</div>
      ) : null}

      {mutationError ? (
        <div className="form-error" role="alert">
          <span>{apiErrorMessage(mutationError)}</span>
          {isRevisionConflict && !sessionUnavailable ? (
            <div className="form-error-actions">
              {liveRevision !== activeInitialRevision ? (
                <span>当前最新版本：{liveRevision}（打开时为 {activeInitialRevision}）</span>
              ) : null}
              <button
                className="button button-small button-secondary"
                type="button"
                disabled={refreshing}
                onClick={() => void handleRefreshRevision()}
              >
                {refreshing ? '刷新中…' : '刷新最新版本'}
              </button>
            </div>
          ) : null}
        </div>
      ) : null}
    </Modal>
  );
}
