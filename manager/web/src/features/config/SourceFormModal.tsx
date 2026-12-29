import { useEffect, useId, useRef, useState } from 'react';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import type { DeviceGroupBinding, Group, Source, SourceProbeResult } from '../../api/types';
import { api, apiErrorMessage, type FleetStatusResponse } from '../../api/client';
import { queryKeys } from '../../api/queries';
import { Modal } from '../../components/Modal';
import { InlineNotice } from '../../components/InlineNotice';
import { isSourceFleetManaged } from '../operations/FleetStatus';
import { DraftProbePanel } from './DraftProbePanel';
import './SourcesLayout.css';

export const MAX_OPC_ENDPOINT_LENGTH = 512;
export const MAX_OPC_USERNAME_LENGTH = 256;
export const MAX_OPC_PASSWORD_LENGTH = 1024;

export type SecurityChoice = 'none' | 'none_credentials' | 'secure';
type FormSecurityChoice = SecurityChoice | 'legacy';
export type AuthMode = 'anonymous' | 'credentials';

export interface ParsedOpcEndpoint {
  valid: boolean;
  reason?: string;
  warning?: string;
  host?: string;
  port?: number;
  portOmitted?: boolean;
  isManagerPort?: boolean;
}

const OMITTED_PORT_WARNING = '未显式填写端口号，将使用 OPC UA 默认端口（通常为 4840）；连接下级采集程序（默认 4841）或通信程序（默认 4842）时建议显式填写 :端口号。';

interface Props {
  defaultGroupId?: string;
  open: boolean;
  source?: Source;
  groups: Group[];
  fleetManaged?: boolean;
  onClose: () => void;
  onSaved: (message: string) => void;
}

interface DraftProbeState {
  pending: boolean;
  data?: SourceProbeResult;
  error?: unknown;
}

function normalizeSecurityPair(policy?: string, mode?: string): { policy: string; mode: string } {
  const cleanPolicy = (policy ?? 'None').replace(/^http:\/\/opcfoundation\.org\/UA\/SecurityPolicy#/i, '').trim() || 'None';
  const cleanMode = (mode ?? 'None').trim() || 'None';
  return { policy: cleanPolicy, mode: cleanMode };
}

function isStandardSecurityPair(policy: string, mode: string): boolean {
  return (policy === 'None' && mode === 'None') || (policy === 'Basic256Sha256' && mode === 'SignAndEncrypt');
}

function deriveSecurityState(source?: Source): {
  securityChoice: FormSecurityChoice;
  authMode: AuthMode;
  username: string;
  clearPassword: boolean;
  isLegacySecurity: boolean;
  isLegacyNoneCredentials: boolean;
} {
  if (!source) {
    return {
      securityChoice: 'none',
      authMode: 'anonymous',
      username: '',
      clearPassword: false,
      isLegacySecurity: false,
      isLegacyNoneCredentials: false,
    };
  }
  const { policy, mode } = normalizeSecurityPair(source.securityPolicy, source.securityMode);
  const hasCredentials = Boolean(source.username?.trim() || source.hasPassword);
  if (!isStandardSecurityPair(policy, mode)) {
    return {
      securityChoice: 'legacy',
      authMode: hasCredentials ? 'credentials' : 'anonymous',
      username: hasCredentials ? (source.username ?? '') : '',
      clearPassword: false,
      isLegacySecurity: true,
      isLegacyNoneCredentials: false,
    };
  }
  if (policy === 'Basic256Sha256' && mode === 'SignAndEncrypt') {
    return {
      securityChoice: 'secure',
      authMode: hasCredentials ? 'credentials' : 'anonymous',
      username: hasCredentials ? (source.username ?? '') : '',
      clearPassword: false,
      isLegacySecurity: false,
      isLegacyNoneCredentials: false,
    };
  }
  if (hasCredentials) {
    return {
      securityChoice: 'none_credentials',
      authMode: 'credentials',
      username: source.username ?? '',
      clearPassword: false,
      isLegacySecurity: false,
      isLegacyNoneCredentials: true,
    };
  }
  return {
    securityChoice: 'none',
    authMode: 'anonymous',
    username: '',
    clearPassword: false,
    isLegacySecurity: false,
    isLegacyNoneCredentials: false,
  };
}

export function SourceFormModal(props: Props) {
  return props.open ? <SourceForm key={props.source?.id ?? 'new'} {...props} /> : null;
}

function SourceForm({ source, groups, defaultGroupId, fleetManaged, onClose, onSaved }: Props) {
  const client = useQueryClient();
  const nameInputId = useId();
  const endpointInputId = useId();
  const endpointHintId = useId();
  const mounted = useRef(false);
  const probeSeq = useRef(0);
  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
      probeSeq.current += 1;
    };
  }, []);

  const originalSecurity = normalizeSecurityPair(source?.securityPolicy, source?.securityMode);
  const initialSecurity = deriveSecurityState(source);
  const [id, setId] = useState(source?.id ?? '');
  const [name, setName] = useState(source?.name ?? '');
  const [groupId, setGroupId] = useState(source?.groupId ?? defaultGroupId ?? groups[0]?.id ?? '');
  const [groupBindings, setGroupBindings] = useState<DeviceGroupBinding[]>(source?.groupBindings ?? []);
  const [editRevision, setEditRevision] = useState<number | undefined>(source?.revision);
  const [endpoint, setEndpoint] = useState(source?.endpoint ?? '');
  const [securityChoice, setSecurityChoice] = useState<FormSecurityChoice>(initialSecurity.securityChoice);
  const [authMode, setAuthMode] = useState<AuthMode>(initialSecurity.authMode);
  const [username, setUsername] = useState(initialSecurity.username);
  const [password, setPassword] = useState('');
  const [clearPassword, setClearPassword] = useState(initialSecurity.clearPassword);
  const [enabled, setEnabled] = useState(source?.enabled ?? true);
  const [probeState, setProbeState] = useState<DraftProbeState>({ pending: false });

  const securityPolicy = securityChoice === 'legacy'
    ? originalSecurity.policy
    : securityChoice === 'secure'
      ? 'Basic256Sha256'
      : 'None';
  const securityMode = securityChoice === 'legacy'
    ? originalSecurity.mode
    : securityChoice === 'secure'
      ? 'SignAndEncrypt'
      : 'None';
  const showAuthModeSelect = securityChoice === 'secure' || securityChoice === 'legacy';
  const usingCredentials = securityChoice === 'none_credentials' || (showAuthModeSelect && authMode === 'credentials');
  const effectiveClearPassword = usingCredentials ? clearPassword : Boolean(source?.hasPassword);
  const effectiveUsername = usingCredentials ? (username.trim() || undefined) : undefined;
  const effectivePassword = effectiveClearPassword ? '' : (usingCredentials ? (password || undefined) : undefined);

  const clearProbe = () => {
    probeSeq.current += 1;
    setProbeState({ pending: false });
  };

  const mutation = useMutation({
    mutationFn: () => {
      const input = {
        id: id.trim(),
        name: name.trim() || id.trim(),
        groupId,
        endpoint: endpoint.trim(),
        username: effectiveUsername,
        password: effectivePassword,
        securityPolicy,
        securityMode,
        enabled,
        groupBindings,
        revision: editRevision,
      };
      return source ? api.updateSource(source.id, input) : api.createSource(input);
    },
    onSuccess: async (saved) => {
      await Promise.all([
        client.invalidateQueries({ queryKey: queryKeys.allSources }),
        client.invalidateQueries({ queryKey: queryKeys.groups }),
        client.invalidateQueries({ queryKey: queryKeys.overview }),
        client.invalidateQueries({ queryKey: queryKeys.allTopologies }),
        client.invalidateQueries({ queryKey: queryKeys.allPoints }),
      ]);
      // Closing this editor does not cancel its accepted request. A late
      // completion may refresh data, but must not close a newly opened editor.
      if (!mounted.current) return;
      onSaved(`来源 ${saved.id} 已${source ? '更新' : '创建'}，目录发现将在后台执行`);
      onClose();
    },
  });

  const resetFromSource = (target?: Source) => {
    const nextSecurity = deriveSecurityState(target);
    setId(target?.id ?? '');
    setName(target?.name ?? '');
    setGroupId(target?.groupId ?? defaultGroupId ?? groups[0]?.id ?? '');
    setGroupBindings(target?.groupBindings ?? []);
    setEditRevision(target?.revision);
    setEndpoint(target?.endpoint ?? '');
    setSecurityChoice(nextSecurity.securityChoice);
    setAuthMode(nextSecurity.authMode);
    setUsername(nextSecurity.username);
    setPassword('');
    setClearPassword(nextSecurity.clearPassword);
    setEnabled(target?.enabled ?? true);
    clearProbe();
    mutation.reset();
  };

  useEffect(() => {
    resetFromSource(source);
  }, [source?.id]); // Background query refreshes must not erase in-progress edits.

  useEffect(() => {
    if (!source && !groupId && groups.length > 0) {
      setGroupId(defaultGroupId ?? groups[0].id);
    }
  }, [source, groupId, defaultGroupId, groups]);

  const cachedFleet = client.getQueryData<FleetStatusResponse>(['fleet']);
  const sourceFleetFlag = source
    ? Boolean(
      (source as Source & { managedByFleet?: boolean; fleetManaged?: boolean }).managedByFleet
      || (source as Source & { managedByFleet?: boolean; fleetManaged?: boolean }).fleetManaged,
    )
    : false;
  const isFleetManaged = Boolean(
    source && (fleetManaged ?? (sourceFleetFlag || isSourceFleetManaged(cachedFleet, source.id))),
  );

  const validId = source ? validExistingIdentifier(id) : validIdentifier(id);
  const endpointUnchanged = Boolean(source && endpoint.trim() === source.endpoint.trim());
  const parsedEndpoint = parseOpcEndpoint(endpoint);
  const endpointValidForSave = endpointUnchanged || parsedEndpoint.valid;
  const endpointValidForProbe = Boolean(endpoint.trim()) && (endpointUnchanged || parsedEndpoint.valid);
  const sourceHadOrphanPassword = Boolean(source?.hasPassword && !source.username?.trim());
  const keepingUnchangedOrphanPassword = Boolean(sourceHadOrphanPassword && usingCredentials && !username.trim() && !password && !clearPassword);
  const clearingOrphanPassword = Boolean(sourceHadOrphanPassword && usingCredentials && !username.trim() && clearPassword);
  const credentialsValid = !usingCredentials || Boolean(username.trim()) || keepingUnchangedOrphanPassword || clearingOrphanPassword;
  const staleRevision = Boolean(source && editRevision !== undefined && source.revision !== editRevision);
  const canProbe = endpointValidForProbe && credentialsValid && !probeState.pending && !mutation.isPending;
  const canSave = validId && endpointValidForSave && credentialsValid && Boolean(groupId) && !staleRevision && !mutation.isPending;

  const defaultForGroups = source ? groups.filter((group) => group.defaultSourceId === source.id) : [];
  const riskyDefaultEdit = Boolean(
    source && defaultForGroups.length > 0 && (
      endpoint.trim() !== source.endpoint.trim()
      || groupId !== source.groupId
      || securityPolicy !== originalSecurity.policy
      || securityMode !== originalSecurity.mode
      || (source.enabled && !enabled)
    ),
  );

  const runProbe = async () => {
    if (!canProbe) return;
    const seq = ++probeSeq.current;
    setProbeState({ pending: true });
    try {
      const data = await api.probeSourceDraft({
        sourceId: source?.id,
        endpoint: endpoint.trim(),
        securityPolicy,
        securityMode,
        username: effectiveUsername,
        password: effectiveClearPassword ? undefined : (usingCredentials ? (password || undefined) : undefined),
        clearPassword: effectiveClearPassword,
      });
      if (!mounted.current || probeSeq.current !== seq) return;
      setProbeState({ pending: false, data });
    } catch (error) {
      if (!mounted.current || probeSeq.current !== seq) return;
      setProbeState({ pending: false, error });
    }
  };

  return (
    <Modal
      open
      title={source ? '编辑下级 OPC' : '添加下级 OPC'}
      description="保存后先校验配置，再热应用连接与目录发现。"
      tone={staleRevision || riskyDefaultEdit ? 'warning' : undefined}
      onClose={onClose}
      footer={
        <>
          <button className="button button-secondary" type="button" onClick={onClose}>{mutation.isPending ? '关闭（请求继续执行）' : '取消'}</button>
          <button className="button button-outline" type="button" disabled={!canProbe} onClick={() => void runProbe()}>{probeState.pending ? '测试连接中…' : '测试连接'}</button>
          <button className="button button-primary" type="button" disabled={!canSave} onClick={() => mutation.mutate()}>{mutation.isPending ? '保存中…' : '保存并应用'}</button>
        </>
      }
    >
      {staleRevision && source ? (
        <div className="form-error stale-revision-notice" role="alert">
          <span>来源配置已被其他操作更新至版本 {source.revision}（当前编辑基线为版本 {editRevision}），保存已锁定以避免覆盖。</span>
          <button className="button button-small button-outline" type="button" disabled={mutation.isPending} onClick={() => resetFromSource(source)}>载入最新</button>
        </div>
      ) : null}
      {isFleetManaged ? (
        <InlineNotice tone="info">
          <p>此来源的名称与 Endpoint 由发布平台统一台账管理，已锁定不可在此修改；默认归属组、安全认证及启停状态仍可调整。</p>
        </InlineNotice>
      ) : null}
      <div className="form-grid">
        <div className="field-full form-section-title">1. 身份与归属</div>
        <label className="field">
          <span>Source ID</span>
          <input value={id} disabled={Boolean(source) || mutation.isPending} maxLength={64} placeholder="例如 rcd-a-01" onChange={(event) => setId(event.target.value)} />
        </label>
        <div className="field">
          <div className="field-label-row">
            <label className="field-label" htmlFor={nameInputId}>显示名称</label>
            {isFleetManaged ? <span className="pill-badge pill-neutral" aria-hidden="true">台账锁定</span> : null}
          </div>
          <input id={nameInputId} value={name} disabled={isFleetManaged || mutation.isPending} maxLength={80} placeholder="默认与 Source ID 相同" onChange={(event) => setName(event.target.value)} />
        </div>
        <label className="field">
          <span>默认归属组（未映射点）</span>
          <select value={groupId} disabled={mutation.isPending} onChange={(event) => setGroupId(event.target.value)}>
            {groups.map((group) => <option key={group.id} value={group.id}>{group.name || group.id}</option>)}
          </select>
        </label>
        <div className="field-full form-section-title">2. OPC UA 端点与安全</div>
        <div className="field field-full">
          <div className="field-label-row">
            <label className="field-label" htmlFor={endpointInputId}>OPC UA Endpoint</label>
            {isFleetManaged ? <span className="pill-badge pill-neutral" aria-hidden="true">台账锁定</span> : null}
          </div>
          <input
            id={endpointInputId}
            aria-describedby={endpointHintId}
            value={endpoint}
            disabled={isFleetManaged || mutation.isPending}
            maxLength={MAX_OPC_ENDPOINT_LENGTH}
            placeholder="opc.tcp://192.168.x.x:4841"
            onChange={(event) => { setEndpoint(event.target.value); clearProbe(); }}
          />
          <small id={endpointHintId} className="field-hint">采集程序 rcd_server 默认端口为 4841（可通过 RCD_OPCUA_PORT 覆盖），通信程序 communicate 默认端口为 4842。</small>
        </div>
        <label className="field">
          <span>安全模式</span>
          <select
            value={securityChoice}
            disabled={mutation.isPending}
            onChange={(event) => {
              const next = event.target.value as FormSecurityChoice;
              const prev = securityChoice;
              setSecurityChoice(next);
              if (next === 'none') {
                setAuthMode('anonymous');
                setUsername('');
                setPassword('');
                setClearPassword(Boolean(source?.hasPassword));
              } else if (next === 'none_credentials') {
                setAuthMode('credentials');
                if (prev === 'none') {
                  setUsername(source?.username ?? '');
                  setClearPassword(false);
                }
              } else if (next === 'legacy') {
                const restored = deriveSecurityState(source);
                setAuthMode(restored.authMode);
                setUsername(restored.username);
                setPassword('');
                setClearPassword(false);
              } else if (next === 'secure') {
                if (prev === 'none') {
                  setAuthMode('anonymous');
                  setUsername('');
                  setPassword('');
                  setClearPassword(Boolean(source?.hasPassword));
                } else if (prev === 'none_credentials') {
                  setAuthMode('credentials');
                }
              }
              clearProbe();
            }}
          >
            {initialSecurity.isLegacySecurity ? (
              <option value="legacy">保留原配置 ({originalSecurity.policy} / {originalSecurity.mode})</option>
            ) : null}
            <option value="none">无加密 (None · 匿名)</option>
            <option value="none_credentials">无加密 + 用户名 / 密码（兼容旧下级）</option>
            <option value="secure">加密签名 (Basic256Sha256 / SignAndEncrypt)</option>
          </select>
        </label>
        {showAuthModeSelect ? (
          <label className="field">
            <span>身份认证</span>
            <select
              value={authMode}
              disabled={mutation.isPending}
              onChange={(event) => {
                const next = event.target.value as AuthMode;
                setAuthMode(next);
                if (next === 'anonymous') {
                  setUsername('');
                  setPassword('');
                  setClearPassword(Boolean(source?.hasPassword));
                } else {
                  setClearPassword(false);
                }
                clearProbe();
              }}
            >
              <option value="anonymous">匿名</option>
              <option value="credentials">用户名 / 密码</option>
            </select>
          </label>
        ) : null}
        {usingCredentials ? (
          <>
            <label className="field">
              <span>用户名</span>
              <input
                value={username}
                disabled={mutation.isPending}
                maxLength={MAX_OPC_USERNAME_LENGTH}
                autoComplete="off"
                placeholder="例如 user1"
                onChange={(event) => { setUsername(event.target.value); clearProbe(); }}
              />
            </label>
            <label className="field">
              <span>{source?.hasPassword && !clearPassword ? '新密码（留空不修改）' : '密码'}</span>
              <input
                type="password"
                value={password}
                disabled={clearPassword || mutation.isPending}
                maxLength={MAX_OPC_PASSWORD_LENGTH}
                autoComplete="new-password"
                onChange={(event) => { setPassword(event.target.value); clearProbe(); }}
              />
            </label>
            {source?.hasPassword ? (
              <label className="confirm-check field-full">
                <input
                  type="checkbox"
                  checked={clearPassword}
                  disabled={mutation.isPending}
                  onChange={(event) => {
                    const checked = event.target.checked;
                    setClearPassword(checked);
                    if (checked) setPassword('');
                    clearProbe();
                  }}
                />
                <span className="checkbox-visual" />
                <span>清除已保存的下级密码</span>
              </label>
            ) : null}
          </>
        ) : null}
        <label className="confirm-check field-full">
          <input type="checkbox" checked={enabled} disabled={mutation.isPending} onChange={(event) => setEnabled(event.target.checked)} />
          <span className="checkbox-visual" />
          <span>启用该下级连接</span>
        </label>
      </div>
      {!source && !validId && id ? <p className="field-error">Source ID 仅允许字母、数字、点、下划线和连字符，且必须以字母或数字开头。</p> : null}
      {source && !validId ? <p className="field-error">Source ID 仅允许 1–64 位字母、数字、点、下划线和连字符。</p> : null}
      {!endpointUnchanged && !parsedEndpoint.valid && endpoint.trim() !== '' ? <p className="field-error">{parsedEndpoint.reason || '请输入合法的 opc.tcp Endpoint。'}</p> : null}
      {endpointUnchanged && !parsedEndpoint.valid ? (
        <InlineNotice tone="warning">
          <p>当前来源保留了历史 Endpoint 格式（{parsedEndpoint.reason || '非标准格式'}）；不修改 Endpoint 时可直接保存其他字段。</p>
        </InlineNotice>
      ) : null}
      {parsedEndpoint.valid && parsedEndpoint.warning ? (
        <InlineNotice tone="warning">
          <p>{parsedEndpoint.warning}</p>
        </InlineNotice>
      ) : null}
      {securityChoice === 'legacy' ? (
        <InlineNotice tone="warning">
          <p>当前来源使用历史安全配置（{originalSecurity.policy} / {originalSecurity.mode}）；保持“保留原配置”可直接保存其他字段而不改动安全策略与凭据，也可编辑凭据、勾选清除密码，或主动切换为“无加密”或“加密签名 (Basic256Sha256 / SignAndEncrypt)”。</p>
        </InlineNotice>
      ) : null}
      {securityChoice === 'none_credentials' ? (
        <InlineNotice tone="warning">
          <p>
            {initialSecurity.isLegacyNoneCredentials
              ? '当前来源在“无加密 (None / None)”下保留了历史用户名或密码凭据；直接保存其他字段不会清除凭据。可按需编辑凭据、勾选清除密码，或主动切换为“无加密 (None · 匿名)”/“加密签名 (Basic256Sha256 / SignAndEncrypt)”。'
              : '无加密 (None / None) 模式下用户名与密码将以明文传输，仅建议用于兼容旧版下级；支持加密的下级请优先选择“加密签名 (Basic256Sha256 / SignAndEncrypt)”。'}
          </p>
        </InlineNotice>
      ) : null}
      {keepingUnchangedOrphanPassword ? (
        <InlineNotice tone="warning">
          <p>当前来源保留了未关联用户名的历史已保存密码；不修改凭据时可直接保存其他字段，也可补充用户名、勾选“清除已保存的下级密码”或切换为匿名认证。</p>
        </InlineNotice>
      ) : null}
      {!credentialsValid ? <p className="field-error">选择“用户名 / 密码”认证时必须填写用户名（或切换为“匿名”认证）。</p> : null}
      {parsedEndpoint.valid && parsedEndpoint.isManagerPort ? (
        <InlineNotice tone="warning">
          <p>端口 4840 是管理端自身的 OPC UA 服务端口；连接下级采集程序（rcd_server）请确认端口（默认 4841，通信程序默认 4842），避免形成自环连接。</p>
        </InlineNotice>
      ) : null}
      {riskyDefaultEdit ? (
        <InlineNotice tone="warning">
          <p>此来源当前是逻辑组 {defaultForGroups.map((group) => group.name || group.id).join('、')} 的默认来源。修改 Endpoint、安全模式、默认归属组或停用来源会重置目录并被后端拒绝；请先在逻辑组管理中切换默认来源后再保存（可先点击“测试连接”验证新参数）。</p>
        </InlineNotice>
      ) : null}
      <DraftProbePanel pending={probeState.pending} result={probeState.data} error={probeState.error} />
      {source ? <InlineNotice tone="warning"><p>修改默认归属或设备映射前，须结束在线 OPC Session 并等待相关命令完成；普通 Session 选源不需要断开连接。</p></InlineNotice> : null}
      <div className="form-footnotes">
        <p>一个下级可以提供多个逻辑设备组。保存并完成发现后，在“串口 / 设备映射”中为各设备分组；这里的默认归属组接收未映射点、跨设备计算与共享命令节点，不会覆盖已有设备映射。</p>
        <p>凭据由后端使用本机密钥加密保存（Windows DPAPI / Linux 本机密钥文件），API 不会回传明文密码。</p>
      </div>
      {mutation.error ? <div className="form-error" role="alert">{apiErrorMessage(mutation.error)}</div> : null}
    </Modal>
  );
}

export function validIdentifier(value: string): boolean {
  return /^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$/.test(value.trim());
}

export function validExistingIdentifier(value: string): boolean {
  return /^[A-Za-z0-9_.-]{1,64}$/.test(value.trim());
}

function isUnspecifiedIPv6(host: string): boolean {
  const normalized = host.toLowerCase();
  if (normalized === '::') return true;
  if (normalized.split('::').length > 2) return false;
  let head = normalized;
  if (normalized.includes('.')) {
    const lastColon = normalized.lastIndexOf(':');
    if (lastColon < 0) return false;
    const ipv4Part = normalized.slice(lastColon + 1);
    if (!/^0+\.0+\.0+\.0+$/.test(ipv4Part)) return false;
    head = normalized.slice(0, lastColon);
  }
  const groups = head.split(':').filter((part) => part.length > 0);
  return groups.every((part) => /^0{1,4}$/.test(part));
}

export function parseOpcEndpoint(value: string): ParsedOpcEndpoint {
  const trimmed = value.trim();
  if (!trimmed) {
    return { valid: false, reason: '请输入 OPC UA Endpoint 地址，例如 opc.tcp://192.168.10.46:4841。' };
  }
  if (new TextEncoder().encode(trimmed).byteLength > MAX_OPC_ENDPOINT_LENGTH) {
    return { valid: false, reason: `Endpoint 长度不能超过 ${MAX_OPC_ENDPOINT_LENGTH} 字节。` };
  }
  if (/[\s?#]/.test(trimmed)) {
    return { valid: false, reason: 'Endpoint 不能包含空格、查询参数（?）或锚点（#）。' };
  }
  if (!/^opc\.tcp:\/\//i.test(trimmed)) {
    return { valid: false, reason: '请输入合法的 opc.tcp Endpoint（必须以 opc.tcp:// 开头）。' };
  }
  const rest = trimmed.slice('opc.tcp://'.length);
  const slashIndex = rest.indexOf('/');
  const authority = slashIndex === -1 ? rest : rest.slice(0, slashIndex);
  if (!authority) {
    return { valid: false, reason: '请输入合法的 opc.tcp Endpoint（缺少主机地址）。' };
  }
  if (authority.includes('@')) {
    return { valid: false, reason: 'Endpoint 不能包含 user:pass@ 凭据前缀，请在下方认证设置中填写用户名和密码。' };
  }

  let host = '';
  let portText = '';
  let hasExplicitPort = false;
  if (authority.startsWith('[')) {
    const closeBracket = authority.indexOf(']');
    if (closeBracket === -1) {
      return { valid: false, reason: 'IPv6 Endpoint 缺少右括号 ]。' };
    }
    host = authority.slice(1, closeBracket);
    const tail = authority.slice(closeBracket + 1);
    const zoneIndex = host.indexOf('%');
    const ipv6Part = zoneIndex === -1 ? host : host.slice(0, zoneIndex);
    const zonePart = zoneIndex === -1 ? undefined : host.slice(zoneIndex + 1);
    if (!ipv6Part || !ipv6Part.includes(':') || !/^[0-9a-fA-F:.]+$/.test(ipv6Part)) {
      return { valid: false, reason: '请输入合法的 IPv6 地址。' };
    }
    if (zonePart !== undefined && (!zonePart || !/^[A-Za-z0-9._~%-]+$/.test(zonePart))) {
      return { valid: false, reason: '请输入合法的 IPv6 区域标识（%zone）。' };
    }
    if (isUnspecifiedIPv6(ipv6Part)) {
      return { valid: false, reason: 'Endpoint 主机地址不能使用未指定地址（0.0.0.0 或 [::]）。' };
    }
    if (tail) {
      if (!tail.startsWith(':')) {
        return { valid: false, reason: 'Endpoint 端口格式无效。' };
      }
      hasExplicitPort = true;
      portText = tail.slice(1);
    }
  } else {
    if (authority.includes('[') || authority.includes(']')) {
      return { valid: false, reason: 'Endpoint 主机地址格式无效。' };
    }
    const colonIndex = authority.indexOf(':');
    if (colonIndex !== -1) {
      if (authority.indexOf(':', colonIndex + 1) !== -1) {
        return { valid: false, reason: 'Endpoint 主机或端口格式无效（IPv6 地址请使用 [::1]:4841 格式）。' };
      }
      hasExplicitPort = true;
      host = authority.slice(0, colonIndex);
      portText = authority.slice(colonIndex + 1);
    } else {
      host = authority;
    }
    if (!host || host.includes('..') || !/^[A-Za-z0-9_](?:[A-Za-z0-9_.-]*[A-Za-z0-9_])?\.?$/.test(host)) {
      return { valid: false, reason: '请输入合法的 Endpoint 主机名或 IP 地址。' };
    }
    const hostWithoutDot = host.endsWith('.') ? host.slice(0, -1) : host;
    if (/^0+\.0+\.0+\.0+$/.test(hostWithoutDot)) {
      return { valid: false, reason: 'Endpoint 主机地址不能使用未指定地址（0.0.0.0 或 [::]）。' };
    }
  }

  if (!hasExplicitPort) {
    return { valid: true, host, portOmitted: true, warning: OMITTED_PORT_WARNING };
  }

  if (!/^\d{1,5}$/.test(portText)) {
    return { valid: false, reason: '端口号必须为 1–65535 之间的整数。' };
  }
  const port = Number.parseInt(portText, 10);
  if (!Number.isInteger(port) || port < 1 || port > 65535) {
    return { valid: false, reason: '端口号必须为 1–65535 之间的整数。' };
  }
  return { valid: true, host, port, isManagerPort: port === 4840 };
}

export function validOpcEndpoint(value: string): boolean {
  return parseOpcEndpoint(value).valid;
}
