import { useEffect, useId, useRef, useState } from 'react';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { api, apiErrorMessage } from '../../api/client';
import { queryKeys } from '../../api/queries';
import type { SourceProbeResult } from '../../api/types';
import { InlineNotice } from '../../components/InlineNotice';
import { Modal } from '../../components/Modal';
import { DraftProbePanel } from './DraftProbePanel';
import {
  MAX_OPC_ENDPOINT_LENGTH,
  MAX_OPC_PASSWORD_LENGTH,
  MAX_OPC_USERNAME_LENGTH,
  parseOpcEndpoint,
  validIdentifier,
  type AuthMode,
  type SecurityChoice,
} from './SourceFormModal';
import './SourcesLayout.css';

interface SetupWizardProps {
  open: boolean;
  onClose: () => void;
  onComplete: (message: string) => void;
}

interface DraftProbeState {
  pending: boolean;
  data?: SourceProbeResult;
  error?: unknown;
}

export function SetupWizard(props: SetupWizardProps) {
  return props.open ? <SetupWizardForm {...props} /> : null;
}

function SetupWizardForm({ onClose, onComplete }: SetupWizardProps) {
  const client = useQueryClient();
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

  const [groupId, setGroupId] = useState('');
  const [groupName, setGroupName] = useState('');
  const [sourceId, setSourceId] = useState('');
  const [sourceName, setSourceName] = useState('');
  const [endpoint, setEndpoint] = useState('');
  const [securityChoice, setSecurityChoice] = useState<SecurityChoice>('none');
  const [authMode, setAuthMode] = useState<AuthMode>('anonymous');
  const [username, setUsername] = useState('');
  const [password, setPassword] = useState('');
  const [groupCreated, setGroupCreated] = useState(false);
  const [probeState, setProbeState] = useState<DraftProbeState>({ pending: false });

  const securityPolicy = securityChoice === 'secure' ? 'Basic256Sha256' : 'None';
  const securityMode = securityChoice === 'secure' ? 'SignAndEncrypt' : 'None';
  const usingCredentials = securityChoice === 'none_credentials' || (securityChoice === 'secure' && authMode === 'credentials');
  const effectiveUsername = usingCredentials ? (username.trim() || undefined) : undefined;
  const effectivePassword = usingCredentials ? (password || undefined) : undefined;

  const clearProbe = () => {
    probeSeq.current += 1;
    setProbeState({ pending: false });
  };

  const resetFields = () => {
    probeSeq.current += 1;
    setGroupId('');
    setGroupName('');
    setSourceId('');
    setSourceName('');
    setEndpoint('');
    setSecurityChoice('none');
    setAuthMode('anonymous');
    setUsername('');
    setPassword('');
    setGroupCreated(false);
    setProbeState({ pending: false });
  };

  const validGroupId = validIdentifier(groupId);
  const validSourceId = validIdentifier(sourceId);
  const parsedEndpoint = parseOpcEndpoint(endpoint);
  const credentialsValid = !usingCredentials || Boolean(username.trim());
  const canProbe = parsedEndpoint.valid && credentialsValid && !probeState.pending;
  const canSubmit = (!groupCreated ? validGroupId : true) && validSourceId && parsedEndpoint.valid && credentialsValid;

  const mutation = useMutation({
    mutationFn: async () => {
      if (!groupCreated) {
        await api.createGroup({ id: groupId.trim(), name: groupName.trim() || groupId.trim() });
        if (mounted.current) setGroupCreated(true);
        // Invalidate groups immediately so a subsequent source failure does not leave caches stale.
        void client.invalidateQueries({ queryKey: queryKeys.groups });
        void client.invalidateQueries({ queryKey: queryKeys.overview });
      }
      return api.createSource({
        id: sourceId.trim(),
        name: sourceName.trim() || sourceId.trim(),
        groupId: groupId.trim(),
        endpoint: endpoint.trim(),
        securityPolicy,
        securityMode,
        username: effectiveUsername,
        password: effectivePassword,
        enabled: true,
      });
    },
    onSuccess: async (source) => {
      const createdGroupId = groupId.trim();
      await Promise.all([
        client.invalidateQueries({ queryKey: queryKeys.groups }),
        client.invalidateQueries({ queryKey: queryKeys.allSources }),
        client.invalidateQueries({ queryKey: queryKeys.overview }),
      ]);
      if (!mounted.current) return;
      resetFields();
      onComplete(`已创建分组 ${createdGroupId} 和来源 ${source.id}；目录就绪后请设置默认源`);
      onClose();
    },
  });

  const runProbe = async () => {
    if (!canProbe || mutation.isPending) return;
    const seq = ++probeSeq.current;
    setProbeState({ pending: true });
    try {
      const data = await api.probeSourceDraft({
        endpoint: endpoint.trim(),
        securityPolicy,
        securityMode,
        username: effectiveUsername,
        password: effectivePassword,
      });
      if (!mounted.current || probeSeq.current !== seq) return;
      setProbeState({ pending: false, data });
    } catch (error) {
      if (!mounted.current || probeSeq.current !== seq) return;
      setProbeState({ pending: false, error });
    }
  };

  const close = () => {
    if (mutation.isPending) return;
    resetFields();
    mutation.reset();
    onClose();
  };

  return (
    <Modal
      open
      title="首次配置向导"
      description="创建第一个分组和下级 OPC 来源。"
      onClose={close}
      width="large"
      tone={mutation.error ? 'danger' : parsedEndpoint.valid && parsedEndpoint.isManagerPort ? 'warning' : undefined}
      footer={
        <>
          <button type="button" className="button button-secondary" disabled={mutation.isPending} onClick={close}>取消</button>
          <button type="button" className="button button-outline" disabled={mutation.isPending || !canProbe} onClick={() => void runProbe()}>
            {probeState.pending ? '测试连接中…' : '测试连接'}
          </button>
          <button type="submit" form="setup-wizard-form" className="button button-primary" disabled={mutation.isPending || !canSubmit}>
            {mutation.isPending ? '正在创建…' : '创建并开始连接'}
          </button>
        </>
      }
    >
      <form
        id="setup-wizard-form"
        className="form-grid"
        onSubmit={(event) => {
          event.preventDefault();
          if (!mutation.isPending && canSubmit) mutation.mutate();
        }}
      >
        <div className="field-full form-section-title">1. 分组</div>
        <label className="field">
          <span>Group ID</span>
          <input required maxLength={64} disabled={groupCreated || mutation.isPending} value={groupId} onChange={(event) => setGroupId(event.target.value)} placeholder="例如 rcd-group-a" />
        </label>
        <label className="field">
          <span>分组名称</span>
          <input maxLength={80} disabled={groupCreated || mutation.isPending} value={groupName} onChange={(event) => setGroupName(event.target.value)} placeholder="一号线" />
        </label>
        {!groupCreated && !validGroupId && groupId ? <p className="field-error field-full">Group ID 仅允许字母、数字、点、下划线和连字符，且必须以字母或数字开头。</p> : null}
        {groupCreated ? <div className="field-full"><InlineNotice><p>分组已创建。若来源连接参数有误，可修正后直接重试，不会重复创建分组。</p></InlineNotice></div> : null}

        <div className="field-full form-section-title">2. 下级 OPC</div>
        <label className="field">
          <span>Source ID</span>
          <input required maxLength={64} disabled={mutation.isPending} value={sourceId} onChange={(event) => setSourceId(event.target.value)} placeholder="例如 rcd-a-01" />
        </label>
        <label className="field">
          <span>来源名称</span>
          <input maxLength={80} disabled={mutation.isPending} value={sourceName} onChange={(event) => setSourceName(event.target.value)} placeholder="默认与 Source ID 相同" />
        </label>
        {!validSourceId && sourceId ? <p className="field-error field-full">Source ID 仅允许字母、数字、点、下划线和连字符，且必须以字母或数字开头。</p> : null}

        <div className="field field-full">
          <label className="field-label" htmlFor={endpointInputId}>Endpoint</label>
          <input
            id={endpointInputId}
            aria-describedby={endpointHintId}
            required
            maxLength={MAX_OPC_ENDPOINT_LENGTH}
            disabled={mutation.isPending}
            value={endpoint}
            placeholder="opc.tcp://192.168.x.x:4841"
            onChange={(event) => { setEndpoint(event.target.value); clearProbe(); }}
          />
          <small id={endpointHintId} className="field-hint">采集程序 rcd_server 默认端口为 4841（可通过 RCD_OPCUA_PORT 覆盖），通信程序 communicate 默认端口为 4842。</small>
        </div>
        {!parsedEndpoint.valid && endpoint.trim() !== '' ? <p className="field-error field-full">{parsedEndpoint.reason || '请输入合法的 opc.tcp Endpoint。'}</p> : null}
        {parsedEndpoint.valid && parsedEndpoint.warning ? (
          <div className="field-full">
            <InlineNotice tone="warning">
              <p>{parsedEndpoint.warning}</p>
            </InlineNotice>
          </div>
        ) : null}
        {parsedEndpoint.valid && parsedEndpoint.isManagerPort ? (
          <div className="field-full">
            <InlineNotice tone="warning">
              <p>端口 4840 是管理端自身的 OPC UA 服务端口；连接下级采集程序（rcd_server）请确认端口（默认 4841，通信程序默认 4842），避免形成自环连接。</p>
            </InlineNotice>
          </div>
        ) : null}

        <label className="field">
          <span>安全模式</span>
          <select
            value={securityChoice}
            disabled={mutation.isPending}
            onChange={(event) => {
              const next = event.target.value as SecurityChoice;
              const prev = securityChoice;
              setSecurityChoice(next);
              if (next === 'none') {
                setAuthMode('anonymous');
                setUsername('');
                setPassword('');
              } else if (next === 'none_credentials') {
                setAuthMode('credentials');
              } else if (prev === 'none') {
                setAuthMode('anonymous');
                setUsername('');
                setPassword('');
              } else if (prev === 'none_credentials') {
                setAuthMode('credentials');
              }
              clearProbe();
            }}
          >
            <option value="none">无加密 (None · 匿名)</option>
            <option value="none_credentials">无加密 + 用户名 / 密码（兼容旧下级）</option>
            <option value="secure">加密签名 (Basic256Sha256 / SignAndEncrypt)</option>
          </select>
        </label>
        {securityChoice === 'none_credentials' ? (
          <div className="field-full">
            <InlineNotice tone="warning">
              <p>无加密 (None / None) 模式下用户名与密码将以明文传输，仅建议用于兼容旧版下级；支持加密的下级请优先选择“加密签名 (Basic256Sha256 / SignAndEncrypt)”。</p>
            </InlineNotice>
          </div>
        ) : null}
        {securityChoice === 'secure' ? (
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
                maxLength={MAX_OPC_USERNAME_LENGTH}
                disabled={mutation.isPending}
                autoComplete="off"
                placeholder="例如 user1"
                onChange={(event) => { setUsername(event.target.value); clearProbe(); }}
              />
            </label>
            <label className="field">
              <span>密码</span>
              <input
                type="password"
                maxLength={MAX_OPC_PASSWORD_LENGTH}
                disabled={mutation.isPending}
                autoComplete="new-password"
                value={password}
                onChange={(event) => { setPassword(event.target.value); clearProbe(); }}
              />
            </label>
            {!username.trim() ? <p className="field-error field-full">选择“用户名 / 密码”认证时必须填写用户名（或切换为“匿名”认证）。</p> : null}
          </>
        ) : null}

        <div className="field-full">
          <DraftProbePanel pending={probeState.pending} result={probeState.data} error={probeState.error} />
        </div>
        <div className="field-full">
          <div className="form-footnotes"><p>来源创建后会自动执行连接和目录发现。只有目录进入 Ready 后才能设置默认源。</p></div>
        </div>
        {mutation.error ? (
          <div className="field-full">
            <InlineNotice tone="error">
              <p>{apiErrorMessage(mutation.error)}{groupCreated ? '；分组已保留，请修正来源配置后重试。' : ''}</p>
            </InlineNotice>
          </div>
        ) : null}
      </form>
    </Modal>
  );
}
