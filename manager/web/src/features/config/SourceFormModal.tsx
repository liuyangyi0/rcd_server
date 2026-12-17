import { useEffect, useMemo, useRef, useState } from 'react';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { Check, PlugZap } from 'lucide-react';
import type { Group, Source, SourceInput, SourceProbeResult } from '../../api/types';
import { api, ApiError, apiErrorMessage } from '../../api/client';
import { queryKeys } from '../../api/queries';
import { Modal } from '../../components/Modal';
import { InlineNotice } from '../../components/InlineNotice';
import { generateStableId, isValidStableId, normalizeOpcEndpointInput, validateOpcEndpoint } from '../../lib/format';
import { isEncryptedSecurity, probeStageLabel } from '../../lib/labels';

interface SourceFormModalProps {
  open: boolean;
  source?: Source;
  groups: Group[];
  existingSourceIds?: string[];
  defaultGroupId?: string;
  onClose: () => void;
  onSaved: (message: string) => void;
}

interface SourceMutationVariables {
  token: number;
  isEdit: boolean;
  sourceId?: string;
  input: SourceInput;
  nextEnabled: boolean;
  connectionChanged: boolean;
}

export function SourceFormModal({
  open,
  source,
  groups,
  existingSourceIds = [],
  defaultGroupId,
  onClose,
  onSaved,
}: SourceFormModalProps) {
  const client = useQueryClient();
  const [name, setName] = useState('');
  const [groupId, setGroupId] = useState('');
  const [endpoint, setEndpoint] = useState('');
  const [id, setId] = useState('');
  const [idManuallyEdited, setIdManuallyEdited] = useState(false);
  const [advancedOpen, setAdvancedOpen] = useState(false);
  const [encrypted, setEncrypted] = useState(false);
  const [username, setUsername] = useState('');
  const [password, setPassword] = useState('');
  const [clearPassword, setClearPassword] = useState(false);
  const [enabled, setEnabled] = useState(true);
  const [initialRevision, setInitialRevision] = useState<number | undefined>(() => (open ? source?.revision : undefined));
  const [refreshing, setRefreshing] = useState(false);
  const [refreshError, setRefreshError] = useState('');
  const openTokenRef = useRef(0);

  const probeSeq = useRef(0);
  const [probeOutcome, setProbeOutcome] = useState<{ seq: number; data?: SourceProbeResult; error?: unknown }>();

  const effectiveId = useMemo(() => {
    if (source) return source.id;
    if (idManuallyEdited && id.trim() !== '') return id.trim();
    return name.trim() ? generateStableId('source', name, existingSourceIds) : '';
  }, [existingSourceIds, id, idManuallyEdited, name, source]);

  const endpointCheck = useMemo(() => validateOpcEndpoint(endpoint), [endpoint]);
  const securityPolicy = encrypted ? 'Basic256Sha256' : 'None';
  const securityMode = encrypted ? 'SignAndEncrypt' : 'None';

  const probeMutation = useMutation({
    mutationFn: (_variables: { seq: number }) => api.probeSourceDraft({
      sourceId: source?.id,
      endpoint: endpointCheck.normalized,
      securityPolicy,
      securityMode,
      username: encrypted ? (username.trim() || undefined) : undefined,
      password: encrypted
        ? (clearPassword ? '' : (password || undefined))
        : undefined,
    }),
    onSuccess: (data, variables) => {
      if (variables.seq !== probeSeq.current) return;
      setProbeOutcome({ seq: variables.seq, data });
    },
    onError: (error, variables) => {
      if (variables.seq !== probeSeq.current) return;
      setProbeOutcome({ seq: variables.seq, error });
    },
  });

  const mutation = useMutation({
    mutationFn: (vars: SourceMutationVariables) => (
      vars.isEdit && vars.sourceId ? api.updateSource(vars.sourceId, vars.input) : api.createSource(vars.input)
    ),
    onSuccess: async (saved, vars) => {
      await Promise.all([
        client.invalidateQueries({ queryKey: queryKeys.allSources }),
        client.invalidateQueries({ queryKey: queryKeys.groups }),
        client.invalidateQueries({ queryKey: queryKeys.overview }),
      ]);
      const label = saved.name || saved.id;
      let message: string;
      if (!vars.isEdit) {
        message = `采集源“${label}”已添加，点表扫描将在后台自动执行`;
      } else if (!vars.nextEnabled) {
        message = `采集源“${label}”已停用`;
      } else if (vars.connectionChanged) {
        message = `采集源“${label}”已更新，将重新连接并扫描点表`;
      } else {
        message = `采集源“${label}”已更新`;
      }
      onSaved(message);
      if (vars.token === openTokenRef.current) {
        onClose();
      }
    },
    onError: (err) => {
      if (err instanceof ApiError && err.status === 409) {
        void client.invalidateQueries({ queryKey: queryKeys.allSources });
      }
    },
  });

  useEffect(() => {
    openTokenRef.current += 1;
    if (!open) {
      setPassword('');
      setClearPassword(false);
      setRefreshing(false);
      setRefreshError('');
      probeSeq.current += 1;
      setProbeOutcome(undefined);
      probeMutation.reset();
      return;
    }
    const initiallyEncrypted = source ? isEncryptedSecurity(source.securityPolicy, source.securityMode) : false;
    const initiallyEnabled = source?.enabled ?? true;
    setName(source?.name ?? '');
    setGroupId(source?.groupId ?? defaultGroupId ?? groups[0]?.id ?? '');
    setEndpoint(source?.endpoint ?? '');
    setId(source?.id ?? '');
    setIdManuallyEdited(false);
    setEncrypted(initiallyEncrypted);
    setUsername(source?.username ?? '');
    setPassword('');
    setClearPassword(false);
    setEnabled(initiallyEnabled);
    setAdvancedOpen(Boolean(source && (initiallyEncrypted || !initiallyEnabled)));
    setInitialRevision(source?.revision);
    setRefreshing(false);
    setRefreshError('');
    probeSeq.current += 1;
    setProbeOutcome(undefined);
    probeMutation.reset();
    mutation.reset();
    // Background query refreshes must not erase in-progress edits.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open, source?.id]);

  const invalidateProbe = () => {
    probeSeq.current += 1;
    setProbeOutcome(undefined);
    probeMutation.reset();
  };

  const validId = isValidStableId(effectiveId);
  const idHasError = !source && idManuallyEdited && id.trim() !== '' && !isValidStableId(id);

  useEffect(() => {
    if (idHasError) setAdvancedOpen(true);
  }, [idHasError]);

  const showEndpointError = endpoint.trim() !== '' && !endpointCheck.valid;
  const showNormalizedPreview = endpoint.trim() !== '' && endpointCheck.valid && endpointCheck.normalized !== endpoint.trim();
  const canProbe = endpointCheck.valid && !probeMutation.isPending && !mutation.isPending;
  const canSave = Boolean(name.trim()) && validId && endpointCheck.valid && Boolean(groupId) && !mutation.isPending && !refreshing;
  const probeDisabledReason = probeMutation.isPending
    ? '正在测试连接'
    : mutation.isPending
      ? '正在保存中'
      : !endpointCheck.valid
        ? (endpointCheck.error || '请输入有效的服务地址')
        : undefined;
  const saveDisabledReason = mutation.isPending
    ? '正在保存中'
    : refreshing
      ? '正在刷新最新版本'
      : !name.trim()
        ? '请输入采集源名称'
        : !groupId
          ? '请选择所属分组'
          : !endpointCheck.valid
            ? (endpointCheck.error || '请输入有效的服务地址')
            : !validId
              ? '采集源标识 (ID) 格式无效'
              : undefined;
  const isRevisionConflict = Boolean(source) && mutation.error instanceof ApiError && mutation.error.code === 'revision_conflict';
  const liveRevision = source?.revision;

  const passwordAutoClearReasons: string[] = [];
  if (source?.hasPassword && !clearPassword && !password) {
    if (endpointCheck.valid && endpointHostPortChanged(source.endpoint, endpointCheck.normalized)) {
      passwordAutoClearReasons.push('服务地址主机/端口已变更');
    }
    if (encrypted && (source.username ?? '').trim() !== username.trim()) {
      passwordAutoClearReasons.push('用户名已变更或清空');
    }
    if (isEncryptedSecurity(source.securityPolicy, source.securityMode) && !encrypted) {
      passwordAutoClearReasons.push('已关闭加密通信');
    }
  }
  const willAutoClearPassword = passwordAutoClearReasons.length > 0;

  const handleProbe = () => {
    if (!canProbe) return;
    const seq = probeSeq.current + 1;
    probeSeq.current = seq;
    setProbeOutcome(undefined);
    probeMutation.mutate({ seq });
  };

  const handleSave = () => {
    if (!canSave) return;
    setRefreshError('');
    const normalizedEndpoint = endpointCheck.normalized;
    const effectiveUsername = encrypted ? (username.trim() || undefined) : undefined;
    let effectivePassword: string | undefined;
    if (!encrypted) {
      effectivePassword = source?.hasPassword ? '' : undefined;
    } else if (clearPassword) {
      effectivePassword = '';
    } else if (password) {
      effectivePassword = password;
    }
    const nextEnabled = source ? enabled : true;
    const connectionChanged = Boolean(source) && (
      source!.endpoint !== normalizedEndpoint
      || source!.groupId !== groupId
      || source!.securityPolicy !== securityPolicy
      || source!.securityMode !== securityMode
      || (source!.username ?? '') !== (effectiveUsername ?? '')
      || effectivePassword !== undefined
      || (!source!.enabled && nextEnabled)
    );
    const input: SourceInput = {
      id: effectiveId,
      name: name.trim(),
      groupId,
      endpoint: normalizedEndpoint,
      username: effectiveUsername,
      password: effectivePassword,
      securityPolicy,
      securityMode,
      enabled: nextEnabled,
      revision: initialRevision,
    };
    mutation.mutate({
      token: openTokenRef.current,
      isEdit: Boolean(source),
      sourceId: source?.id,
      input,
      nextEnabled,
      connectionChanged,
    });
  };

  const handleRefreshRevision = async () => {
    if (!source) return;
    const token = openTokenRef.current;
    const targetId = source.id;
    setRefreshing(true);
    setRefreshError('');
    try {
      const freshSources = await client.fetchQuery({
        queryKey: queryKeys.sources(),
        queryFn: () => api.sources(),
        staleTime: 0,
      });
      if (token !== openTokenRef.current) return;
      const fresh = freshSources.find((item) => item.id === targetId);
      if (!fresh) {
        setRefreshError('该采集源已被删除或不存在，请关闭弹窗后刷新页面。');
        return;
      }
      setInitialRevision(fresh.revision);
      mutation.reset();
    } catch (err) {
      if (token !== openTokenRef.current) return;
      setRefreshError(apiErrorMessage(err));
    } finally {
      if (token === openTokenRef.current) {
        setRefreshing(false);
      }
    }
  };

  const currentProbe = probeOutcome && probeOutcome.seq === probeSeq.current ? probeOutcome : undefined;

  return (
    <Modal
      open={open}
      title={source ? '编辑采集源' : '添加采集源'}
      description={source ? `采集源标识：${source.id}` : '支持直接输入 IP 或 IP:端口，建议保存前先测试连接。'}
      onClose={mutation.isPending ? () => undefined : onClose}
      footer={
        <>
          <button
            className="button button-outline"
            type="button"
            disabled={!canProbe}
            title={probeDisabledReason}
            onClick={handleProbe}
          >
            <PlugZap size={15} aria-hidden="true" />
            {probeMutation.isPending ? '测试连接中…' : '测试连接'}
          </button>
          <span className="modal-footer-spacer" />
          <button className="button button-secondary" type="button" disabled={mutation.isPending} onClick={onClose}>取消</button>
          <button
            className="button button-primary"
            type="button"
            disabled={!canSave}
            title={saveDisabledReason}
            onClick={handleSave}
          >
            {mutation.isPending ? '保存中…' : '保存并应用'}
          </button>
        </>
      }
    >
      <div className="form-stack">
        <label className="field">
          <span>采集源名称</span>
          <input
            value={name}
            maxLength={80}
            placeholder="例如：主采集网关 A"
            onChange={(event) => setName(event.target.value)}
          />
        </label>

        <label className="field">
          <span>所属分组</span>
          <select value={groupId} onChange={(event) => setGroupId(event.target.value)}>
            {groups.map((group) => (
              <option key={group.id} value={group.id}>{group.name || group.id}</option>
            ))}
          </select>
        </label>

        <div className="field-group">
          <label className="field">
            <span>服务地址</span>
            <input
              value={endpoint}
              placeholder="例如：10.10.1.21 或 opc.tcp://10.10.1.21:4840/"
              onChange={(event) => {
                setEndpoint(event.target.value);
                invalidateProbe();
              }}
            />
          </label>
          {showNormalizedPreview ? (
            <p className="field-hint">保存与测试时将自动规范化为：<code>{endpointCheck.normalized}</code></p>
          ) : null}
          {showEndpointError ? (
            <p className="field-error">{endpointCheck.error}</p>
          ) : null}
        </div>

        {currentProbe?.error ? (
          <InlineNotice tone="error">
            <p><strong>连接测试失败：</strong>{apiErrorMessage(currentProbe.error)}</p>
          </InlineNotice>
        ) : currentProbe?.data ? (
          <div className={`inline-probe-card ${currentProbe.data.ok ? 'probe-pass' : 'probe-fail'}`} role="status">
            <div className="inline-probe-header">
              <strong>{currentProbe.data.ok ? '连接测试通过' : '连接测试失败'}</strong>
              <span>
                {currentProbe.data.ok
                  ? `发现 ${currentProbe.data.variableCount} 个点位、${currentProbe.data.methodCount} 个控制方法 · ${currentProbe.data.durationMs} ms`
                  : (currentProbe.data.error || '请检查地址、端口及加密设置')}
              </span>
            </div>
            {currentProbe.data.stages.length > 0 ? (
              <ul className="inline-probe-stages">
                {currentProbe.data.stages.map((stage) => (
                  <li key={stage.name} className={stage.ok ? 'stage-ok' : 'stage-bad'}>
                    <span>{stage.ok ? '✓' : '×'}</span>
                    <b>{probeStageLabel(stage.name)}</b>
                    <small>{stage.durationMs} ms{stage.message ? ` · ${stage.message}` : ''}</small>
                  </li>
                ))}
              </ul>
            ) : null}
          </div>
        ) : null}

        <details
          className="advanced-details"
          open={advancedOpen}
          onToggle={(event) => setAdvancedOpen((event.currentTarget as HTMLDetailsElement).open)}
        >
          <summary>高级设置</summary>
          <div className="advanced-details-body">
            <label className="field">
              <span>采集源标识 (ID)</span>
              <input
                value={source ? source.id : (idManuallyEdited ? id : effectiveId)}
                disabled={Boolean(source)}
                maxLength={64}
                placeholder="自动生成，如 source-1"
                onChange={(event) => {
                  setIdManuallyEdited(true);
                  setId(event.target.value);
                }}
              />
            </label>
            {idHasError ? (
              <p className="field-error">仅支持英文字母、数字、点(.)、下划线(_)和连字符(-)，长度 1-64 位</p>
            ) : (
              <p className="field-hint">内部唯一标识，创建后不可修改；留空将按名称自动生成。</p>
            )}

            <label className="confirm-check">
              <input
                type="checkbox"
                checked={encrypted}
                onChange={(event) => {
                  const next = event.target.checked;
                  setEncrypted(next);
                  if (!next) {
                    setPassword('');
                    setClearPassword(false);
                  }
                  invalidateProbe();
                }}
              />
              <span className="checkbox-visual">{encrypted ? <Check aria-hidden="true" size={14} /> : null}</span>
              <span>启用加密通信（Basic256Sha256 签名加密）</span>
            </label>

            {encrypted ? (
              <div className="form-grid">
                <label className="field">
                  <span>用户名（可选）</span>
                  <input
                    value={username}
                    autoComplete="off"
                    placeholder="匿名认证请留空"
                    onChange={(event) => {
                      setUsername(event.target.value);
                      invalidateProbe();
                    }}
                  />
                </label>
                <label className="field">
                  <span>{source ? '新密码（留空不修改）' : '密码（可选）'}</span>
                  <input
                    type="password"
                    value={password}
                    disabled={clearPassword}
                    autoComplete="new-password"
                    onChange={(event) => {
                      setPassword(event.target.value);
                      invalidateProbe();
                    }}
                  />
                </label>
                {source?.hasPassword ? (
                  <label className="confirm-check field-full">
                    <input
                      type="checkbox"
                      checked={clearPassword}
                      onChange={(event) => {
                        setClearPassword(event.target.checked);
                        if (event.target.checked) setPassword('');
                        invalidateProbe();
                      }}
                    />
                    <span className="checkbox-visual">{clearPassword ? <Check aria-hidden="true" size={14} /> : null}</span>
                    <span>清除已保存密码</span>
                  </label>
                ) : null}
              </div>
            ) : null}

            {source ? (
              <label className="confirm-check">
                <input type="checkbox" checked={enabled} onChange={(event) => setEnabled(event.target.checked)} />
                <span className="checkbox-visual">{enabled ? <Check aria-hidden="true" size={14} /> : null}</span>
                <span>启用该采集源</span>
              </label>
            ) : null}
          </div>
        </details>

        {willAutoClearPassword ? (
          <InlineNotice tone="warning">
            <p>检测到{passwordAutoClearReasons.join('、')}，为防止旧凭据泄漏，保存时将自动清除已保存的密码；如需继续使用密码认证，请重新输入新密码。</p>
          </InlineNotice>
        ) : null}

        {refreshError ? (
          <div className="form-error" role="alert">{refreshError}</div>
        ) : null}

        {mutation.error ? (
          <div className="form-error" role="alert">
            <span>{apiErrorMessage(mutation.error)}</span>
            {isRevisionConflict ? (
              <div className="form-error-actions">
                {liveRevision !== undefined && liveRevision !== initialRevision ? (
                  <span>当前最新版本：{liveRevision}（打开时为 {initialRevision}）</span>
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
      </div>
    </Modal>
  );
}

export function validOpcEndpoint(value: string): boolean {
  return validateOpcEndpoint(value).valid;
}

function parseEndpointHostPort(value: string): { host: string; port: string } | null {
  const normalized = normalizeOpcEndpointInput(value);
  const match = /^opc\.tcp:\/\/(\[[^\]]+\]|[^/?#:]+)(?::(\d+))?(?:\/[^\s?#]*)?$/i.exec(normalized);
  if (!match) return null;
  return { host: match[1].toLowerCase(), port: match[2] ?? '' };
}

function endpointHostPortChanged(previous: string, next: string): boolean {
  const prevParsed = parseEndpointHostPort(previous);
  const nextParsed = parseEndpointHostPort(next);
  if (!prevParsed || !nextParsed) return previous.trim().toLowerCase() !== next.trim().toLowerCase();
  return prevParsed.host !== nextParsed.host || prevParsed.port !== nextParsed.port;
}
