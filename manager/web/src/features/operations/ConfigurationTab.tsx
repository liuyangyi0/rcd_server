import { useCallback, useEffect, useId, useMemo, useRef, useState } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import { Link } from 'react-router-dom';
import { Download, FileDiff, RefreshCw, Save, ShieldCheck } from 'lucide-react';
import { ApiError, apiErrorMessage } from '../../api/client';
import { MAX_CONFIG_BYTES, operationKeys, operationsApi, useAcquisitionStatus, useOperationConfig, useOperationConfigs, useSaveOperationConfig, useValidateOperationConfig, type ConfigDocument, type ConfigFiles, type ConfigValidation, type OperationsTarget } from '../../api/operations';
import type { ConfigRestartIntent } from '../../api/process';
import { CodeDiffModal } from '../../components/CodeDiffModal';
import { CodeEditor } from '../../components/CodeEditor';
import { InlineNotice } from '../../components/InlineNotice';
import { EmptyState, ErrorState, LoadingState } from '../../components/PageState';
import { formatDateTime } from '../../lib/format';
import { byteSize, downloadText, operationBusy, operationFailure } from './shared';
import { ConfigParameters, type ConfigParametersHandle } from './ConfigParameters';
import { configurationEditRecord, forgetConfigurationDraft, readConfigurationDraft, rememberedConfigurationFile, rememberConfigurationDraft } from './configurationDrafts';
import './ConfigurationTab.css';
import './ConfigurationLayout.css';

interface Props {
  target: OperationsTarget;
  writable: boolean;
  readOnlyReason?: string;
  maxBytes: number;
  forms?: boolean;
  communicationProfiles?: boolean;
  acquisition?: boolean;
  preferCsv?: boolean;
  onPreferredCsvHandled?: () => void;
  onDirtyChange: (dirty: boolean) => void;
  onBusyChange: (busy: boolean) => void;
  onRestartRequested?: (intent: ConfigRestartIntent) => void;
}

function extractTargetFile(text: string): string | null {
  const match = text.trimStart().match(/^([A-Za-z0-9_.-]+\.(?:toml|csv|txt))\s*[:：]/i);
  return match?.[1] ?? null;
}

export function extractLineNumberForFile(text: string, targetFile: string): number | null {
  const prefixedFile = extractTargetFile(text);
  if (prefixedFile && prefixedFile.toLowerCase() !== targetFile.toLowerCase()) {
    return null;
  }
  const match = text.match(/第\s*(\d+)\s*行|\bline\s*:?\s*(\d+)\b/i);
  const raw = match?.[1] ?? match?.[2];
  if (!raw) return null;
  const parsed = Number.parseInt(raw, 10);
  return Number.isSafeInteger(parsed) && parsed > 0 ? parsed : null;
}

export function ConfigurationTab(props: Props) {
  const files = useOperationConfigs(props.target);
  const status = useAcquisitionStatus(props.target, false, props.acquisition ?? true);
  const managerMode = status.data?.calculation?.active_mode === 'manager';
  return <div className="operations-tab-content configuration-layout">
    {files.error ? files.data ? <InlineNotice tone="warning"><p role="alert"><strong>无法刷新配置文件列表</strong>。{apiErrorMessage(files.error)}<button className="table-link" type="button" onClick={() => void files.refetch()}>重试</button></p></InlineNotice> : <ErrorState error={files.error} title="无法刷新配置文件列表" onRetry={() => void files.refetch()} /> : null}
    {managerMode ? <InlineNotice><strong>此下级的 calc.toml 当前未生效，由管理端接管。</strong><p>本机文件保留为回滚副本并以只读方式显示；请到<Link to="/calculations?tab=config">计算中心</Link>编辑、校验和激活中央规则。</p></InlineNotice> : null}
    {!files.data && files.isPending ? <LoadingState label="正在读取配置文件列表…" /> : files.data ? <ConfigWorkspace {...props} managerMode={managerMode} files={files.data} refreshing={files.isFetching} refreshFiles={() => void files.refetch()} /> : null}
  </div>;
}

function findPreferredCsv(files: ConfigFiles): string | undefined {
  return files.items.find((file) => /^rcd.*\.csv$/i.test(file.name))?.name
    ?? files.items.find((file) => /\.csv$/i.test(file.name))?.name;
}

function ConfigWorkspace({
  target,
  writable,
  readOnlyReason,
  managerMode,
  maxBytes,
  forms,
  communicationProfiles,
  preferCsv,
  onPreferredCsvHandled,
  onDirtyChange,
  onBusyChange,
  onRestartRequested,
  files,
  refreshing,
  refreshFiles,
}: Props & { managerMode: boolean; files: ConfigFiles; refreshing: boolean; refreshFiles: () => void }) {
  const client = useQueryClient();
  // Pick once after the list arrives. Background list additions/reordering must
  // not change the edited filename and silently unmount a dirty editor.
  const [selected, setSelected] = useState(() =>
    rememberedConfigurationFile(client, target)
    || (preferCsv ? findPreferredCsv(files) : undefined)
    || (communicationProfiles ? files.items.find((file) => file.name === 'configuration-set.toml')?.name : undefined)
    || files.items[0]?.name
    || '',
  );
  const [dirty, setDirty] = useState(false);
  const [busy, setBusy] = useState(false);
  const name = selected;
  const reportDirty = useCallback((value: boolean) => { setDirty(value); onDirtyChange(value); }, [onDirtyChange]);
  const reportBusy = useCallback((value: boolean) => { setBusy(value); onBusyChange(value); }, [onBusyChange]);

  useEffect(() => {
    if (!preferCsv) return;
    if (!dirty && !busy && !rememberedConfigurationFile(client, target)) {
      const csvName = findPreferredCsv(files);
      if (csvName) setSelected(csvName);
    }
    onPreferredCsvHandled?.();
  }, [preferCsv, dirty, busy, client, target, files, onPreferredCsvHandled]);

  return <>
    <div className="operations-toolbar configuration-file-toolbar">
      <label className="field operations-file-picker"><span>配置文件</span><select aria-label="配置文件" value={name} disabled={dirty || busy || !files.items.length} onChange={(event) => setSelected(event.target.value)}>{!selected ? <option value="">请选择配置文件</option> : null}{selected && !files.items.some((file) => file.name === selected) ? <option value={selected}>{selected}（已不在文件列表）</option> : null}{files.items.map((file) => <option key={file.name} value={file.name}>{file.name} · {file.kind} · {byteSize(file.size_bytes)}{file.restart_required ? ' · 待重启' : ''}</option>)}</select></label>
      <button className="button button-secondary button-small" type="button" disabled={refreshing} onClick={refreshFiles}><RefreshCw size={15} aria-hidden="true" />刷新文件列表</button>
    </div>
    {dirty ? <p className="operations-muted configuration-draft-note">草稿已保留；保存或明确放弃后可切换文件和标签页。</p> : null}
    {!name ? <EmptyState title={files.items.length ? '请选择配置文件' : '没有可管理的配置文件'} description="只编辑下级公布的配置文件；不会自动创建或猜测文件路径。" /> : <ConfigFilePane key={name} target={target} name={name} forms={forms} communicationProfiles={communicationProfiles} writable={writable && !(managerMode && name === 'calc.toml')} readOnlyReason={managerMode && name === 'calc.toml' ? '只读回滚副本：当前下级为 manager 模式，请在计算中心维护活动规则。' : readOnlyReason} maxBytes={maxBytes} onDirtyChange={reportDirty} onBusyChange={reportBusy} onRestartRequested={onRestartRequested} />}
  </>;
}

function ConfigFilePane({ target, name, writable, readOnlyReason, maxBytes, forms, communicationProfiles, onDirtyChange, onBusyChange, onRestartRequested }: Props & { name: string }) {
  const client = useQueryClient();
  const query = useOperationConfig(target, name);
  const document = query.data ?? readConfigurationDraft(client, target, name)?.baseline;
  return <>
    {query.error ? document ? <InlineNotice tone="warning"><p role="alert"><strong>文件刷新失败，草稿保持不变</strong>。{apiErrorMessage(query.error)}<button className="table-link" type="button" onClick={() => void query.refetch()}>重试</button></p></InlineNotice> : <ErrorState error={query.error} title="无法读取配置文件" onRetry={() => void query.refetch()} /> : null}
    {document ? <ConfigEditor target={target} document={document} forms={forms} communicationProfiles={communicationProfiles} writable={writable && !query.error && Boolean(query.data)} readOnlyReason={query.error || !query.data ? '尚未成功读取当前文件，请先重新读取；草稿保留，可下载核对。' : readOnlyReason} maxBytes={maxBytes} refreshing={query.isFetching} refresh={async () => (await query.refetch({ throwOnError: true })).data} onDirtyChange={onDirtyChange} onBusyChange={onBusyChange} onRestartRequested={onRestartRequested} /> : query.isPending ? <LoadingState label="正在读取配置内容…" /> : null}
  </>;
}

interface EditorProps extends Props { document: ConfigDocument; refreshing: boolean; refresh: () => Promise<ConfigDocument | undefined> }

function ConfigEditor({ target, document, writable, readOnlyReason, maxBytes, forms, communicationProfiles, refreshing, refresh, onDirtyChange, onBusyChange, onRestartRequested }: EditorProps) {
  const client = useQueryClient();
  const saveReasonId = useId();
  // The editable baseline and its CAS revision are one snapshot. New query
  // data is comparison-only until the operator explicitly reloads or saves.
  const [recovered, setRecovered] = useState(() => readConfigurationDraft(client, target, document.name));
  const [baseline, setBaseline] = useState(recovered?.baseline ?? document);
  const [draft, setDraft] = useState(recovered?.content ?? document.content);
  const [validated, setValidated] = useState<{ content: string; result: ConfigValidation }>();
  const [typed, setTyped] = useState(false);
  const [backupId, setBackupId] = useState('');
  const [loadedBackup, setLoadedBackup] = useState(recovered?.loadedBackup ?? '');
  const [loadingBackup, setLoadingBackup] = useState(false);
  const [reloading, setReloading] = useState(false);
  const [discarding, setDiscarding] = useState(false);
  const [localError, setLocalError] = useState('');
  const [message, setMessage] = useState('');
  const [shortcutHint, setShortcutHint] = useState('');
  const [parameterFormDirty, setParameterDirty] = useState(false);
  const [parameterEdits, setParameterEdits] = useState<Record<string, string>>(() => recovered?.parameterEdits ?? {});
  const [parameterBusy, setParameterBusy] = useState(false);
  const [importing, setImporting] = useState(false);
  const [validationStage, setValidationStage] = useState<'prepare' | 'validate' | ''>('');
  const [replacement, setReplacement] = useState<{ content: string; backup: string }>();
  const [highlightTarget, setHighlightTarget] = useState<{ line: number; seq: number } | null>(null);
  const [diffOpen, setDiffOpen] = useState(false);
  const [diffPreview, setDiffPreview] = useState<string | null>(null);
  const [diffPreparing, setDiffPreparing] = useState(false);
  const parameters = useRef<ConfigParametersHandle>(null);
  const rawDetailsRef = useRef<HTMLDetailsElement>(null);
  const validationRef = useRef<HTMLDivElement>(null);
  const saveButtonRef = useRef<HTMLButtonElement>(null);
  const validationInFlight = useRef(false);
  const alive = useRef(true);
  const validate = useValidateOperationConfig(target, baseline.name);
  const save = useSaveOperationConfig(target, baseline.name);
  // Form capability may disappear on reconnect. Its unmount cleanup must not
  // erase the parent's pending edits or unlock a save that would omit them.
  const parameterDirty = parameterFormDirty || Object.keys(parameterEdits).length > 0;
  const hasRawDiff = draft !== baseline.content;
  const dirty = hasRawDiff || parameterDirty;
  const busy = save.isPending || validate.isPending || loadingBackup || reloading || parameterBusy || importing || diffPreparing || Boolean(validationStage);
  const limit = Math.max(1, Math.min(MAX_CONFIG_BYTES, maxBytes || MAX_CONFIG_BYTES));
  const stale = document.revision !== baseline.revision;
  const targetChanged = baseline.source_id !== target.id || baseline.source_revision !== target.revision || document.source_id !== target.id || document.source_revision !== target.revision;
  const validation = validated?.content === draft ? validated.result : undefined;
  const parameterForm = forms && (baseline.name === 'config.toml' || communicationProfiles && baseline.name === 'configuration-set.toml');
  const canSave = dirty && !parameterDirty && validation?.valid && !busy && !refreshing && !stale && !targetChanged && writable;
  const canOpenDiff = dirty && !busy && (!parameterDirty || Boolean(parameterForm));
  const validationErrorLines = useMemo(() => {
    if (!validation) return [];
    const lines = new Set<number>();
    for (const item of validation.errors) {
      const line = extractLineNumberForFile(item, baseline.name);
      if (line !== null) lines.add(line);
    }
    return [...lines];
  }, [validation, baseline.name]);
  const saveDisabledReason = targetChanged ? '来源配置版本已变化，请下载草稿后关闭抽屉并重新打开。'
    : !writable ? readOnlyReason || '当前来源为只读状态，请核对来源连接、运维能力及进程状态。'
    : stale ? '下级文件版本已变化，请保留草稿并核对最新文件后重新编辑。'
    : busy ? '正在处理配置请求，请等待完成。'
    : refreshing ? '正在刷新文件版本，请等待核对完成。'
    : !dirty ? '当前没有未保存更改。'
    : parameterDirty ? '参数修改尚未合并，请点击“校验当前草稿”。'
    : !validation ? typed && !localError ? '停止输入后自动校验，也可以手动校验。' : '当前草稿尚未校验，请先校验。'
    : !validation.valid ? '当前草稿校验未通过，请修正错误后重新校验。' : '';
  const workflowStep = validationStage ? 'validate' : validation?.valid && !parameterDirty ? 'save' : dirty ? 'validate' : 'edit';
  const editorStatus = validationStage === 'prepare' ? '正在合并参数修改…' : validationStage === 'validate' ? '正在校验配置…'
    : validation ? validation.valid ? canSave ? validation.warnings.length ? '可以保存，有点表或配置提示' : '校验通过，可以保存' : '草稿已校验，保存仍受限制'
      : '配置有错误，暂不能保存' : dirty ? '修改完成后，请先校验' : '可修改参数，也可直接检查配置';

  useEffect(() => { alive.current = true; return () => { alive.current = false; }; }, []);
  useEffect(() => { onDirtyChange(dirty); return () => onDirtyChange(false); }, [dirty, onDirtyChange]);
  useEffect(() => { onBusyChange(busy); return () => onBusyChange(false); }, [busy, onBusyChange]);
  useEffect(() => {
    if (draft !== baseline.content || Object.keys(parameterEdits).length) {
      rememberConfigurationDraft(client, target, { baseline, content: draft, loadedBackup, parameterEdits });
    } else forgetConfigurationDraft(client, target, baseline.name);
  }, [client, target.id, target.revision, baseline, draft, loadedBackup, parameterEdits]);

  // Only text explicitly edited here is eligible. Loading a file, recovering a
  // draft and changing a role must never silently submit a validation request.
  const autoCheck = typed && dirty && !parameterDirty && !validation && !busy && !discarding &&
    !replacement && !stale && !targetChanged && writable && !localError && !refreshing;
  useEffect(() => {
    if (!autoCheck) return;
    const controller = new AbortController();
    const timer = window.setTimeout(async () => {
      try {
        const result = await operationsApi.validate(target.id, baseline.name, draft, target.revision, controller.signal);
        if (!controller.signal.aborted) setValidated({ content: draft, result });
      } catch (error) {
        if (!controller.signal.aborted) setLocalError(`自动校验未完成，请手动校验。${apiErrorMessage(error)}`);
      }
    }, 900);
    return () => { window.clearTimeout(timer); controller.abort(); };
  }, [autoCheck, target.id, target.revision, baseline.name, draft]);

  const edit = (content: string, fromKeyboard = false) => {
    if (new TextEncoder().encode(content).byteLength > limit) { setLocalError(`内容超过 ${byteSize(limit)}，未载入超限内容，原草稿已保留。`); return; }
    setTyped(fromKeyboard);
    setDraft(content);
    setValidated(undefined);
    setHighlightTarget(null);
    setDiffPreview(null);
    setLocalError('');
    setMessage('');
    setShortcutHint('');
    setDiscarding(false);
    setReplacement(undefined);
    save.reset();
    validate.reset();
  };
  const replaceDraft = (content: string, backup = '') => {
    if (dirty) { setReplacement({ content, backup }); return; }
    edit(content); setLoadedBackup(backup);
  };
  const jumpToLine = (line: number) => {
    if (rawDetailsRef.current) {
      rawDetailsRef.current.open = true;
      rawDetailsRef.current.scrollIntoView?.({ block: 'nearest' });
    }
    setHighlightTarget((previous) => ({ line, seq: (previous?.seq ?? 0) + 1 }));
  };
  const openDiff = async () => {
    if (!canOpenDiff) return;
    if (!parameterDirty) {
      setDiffPreview(null);
      setDiffOpen(true);
      return;
    }
    if (!parameters.current) {
      setLocalError('参数表单尚未就绪，无法合并预览未提交的参数改动。');
      return;
    }
    setDiffPreparing(true);
    setLocalError('');
    try {
      const merged = await parameters.current.preview();
      if (!alive.current) return;
      setDiffPreview(merged);
      setDiffOpen(true);
    } catch (error) {
      if (alive.current) setLocalError(`生成改动对比失败，未打开过期 Diff。${apiErrorMessage(error)}`);
    } finally {
      if (alive.current) setDiffPreparing(false);
    }
  };
  const runValidation = async () => {
    if (busy || validationInFlight.current || !writable || targetChanged) return;
    validationInFlight.current = true;
    setTyped(false);
    setValidated(undefined);
    setLocalError('');
    setShortcutHint('');
    try {
      let content = draft;
      if (parameterDirty) {
        if (!parameters.current) { setLocalError('参数表单尚未就绪，修改已保留。'); return; }
        setValidationStage('prepare');
        content = await parameters.current.prepare();
      }
      if (!alive.current) return;
      setValidationStage('validate');
      const result = await validate.mutateAsync(content);
      if (alive.current) setValidated({ content, result });
    } catch (error) { if (alive.current) setLocalError(`校验未完成，未保存配置。${apiErrorMessage(error)}`); }
    finally { validationInFlight.current = false; if (alive.current) setValidationStage(''); }
  };
  const saveDraft = async (restart = false) => {
    if (!canSave) return;
    setShortcutHint('');
    try {
      const result = await save.mutateAsync({ revision: baseline.revision, content: draft });
      // Saving-and-restarting can unmount this editor before its clean-state
      // effect runs. Retire the accepted draft synchronously, but never erase
      // a newer draft created after navigation while this request was pending.
      const remembered = readConfigurationDraft(client, target, baseline.name);
      if (remembered?.baseline.revision === baseline.revision && remembered.content === draft
        && !Object.keys(remembered.parameterEdits).length) {
        forgetConfigurationDraft(client, target, baseline.name);
      }
      if (!alive.current) return;
      setTyped(false); setRecovered(undefined); setBaseline(result); setDraft(result.content); setLoadedBackup(''); setValidated(undefined); setHighlightTarget(null); setDiffOpen(false); setDiffPreview(null); setDiscarding(false);
      setMessage(communicationProfiles
        ? '配置已保存到通信程序文件；需要确认重启后生效，本操作未重启程序。'
        : '配置已保存到下级文件；需要手动重启下级后生效，本操作未重启程序。');
      if (restart && onRestartRequested) onRestartRequested({ name: result.name, revision: result.revision });
    } catch { /* retain both draft and its original revision on every failure */ }
  };
  const handleSaveShortcut = () => {
    if (!writable || busy || targetChanged || stale || refreshing || !dirty) return;
    if (parameterDirty || !validation) {
      void runValidation();
      return;
    }
    if (canSave && validation.warnings.length === 0) {
      void saveDraft(false);
      return;
    }
    if (canSave && validation.warnings.length > 0) {
      setShortcutHint('校验结果包含提示项，未通过 Ctrl+S 自动保存；请核对提示后手动点击“保存到下级”。');
      validationRef.current?.scrollIntoView?.({ block: 'nearest' });
      saveButtonRef.current?.focus();
      return;
    }
    validationRef.current?.scrollIntoView?.({ block: 'nearest' });
  };
  const loadBackup = async () => {
    if (!backupId || busy || parameterDirty) return;
    setLoadingBackup(true); setLocalError(''); setMessage(''); setShortcutHint('');
    try {
      const backup = await client.fetchQuery({ queryKey: operationKeys.config(target, baseline.name, backupId), queryFn: ({ signal }) => operationsApi.config(target.id, baseline.name, backupId, signal, target.revision), retry: false, staleTime: 0, gcTime: 0 });
      if (!alive.current) return;
      if (backup.source_id !== target.id || backup.source_revision !== target.revision || backup.name !== baseline.name) throw new Error('备份不属于当前来源版本或配置文件');
      if (new TextEncoder().encode(backup.content).byteLength > limit) throw new Error('备份超过允许的配置大小，未覆盖草稿');
      // Never replace the current file's revision with the backup hash. Loading
      // a backup is only an edit; the normal validate/save path performs CAS.
      replaceDraft(backup.content, backup.viewing_backup_id || backupId);
    } catch (error) { if (alive.current) setLocalError(`备份载入失败，草稿已保留。${apiErrorMessage(error)}`); }
    finally { if (alive.current) setLoadingBackup(false); }
  };
  const reloadCurrent = async () => {
    setReloading(true); setLocalError(''); setShortcutHint('');
    try {
      const latest = await refresh();
      if (!alive.current || !latest) return;
      if (latest.source_id !== target.id || latest.source_revision !== target.revision || latest.name !== baseline.name) throw new Error('文件不属于当前来源版本，未放弃草稿。');
      parameters.current?.discard(); setParameterEdits({}); setParameterDirty(false);
      setTyped(false); setRecovered(undefined); setBaseline(latest); setDraft(latest.content); setLoadedBackup(''); setValidated(undefined); setHighlightTarget(null); setDiffOpen(false); setDiffPreview(null); setDiscarding(false); setMessage('已明确放弃原草稿，并载入下级当前文件。'); save.reset(); validate.reset();
    } catch (error) { if (alive.current) setLocalError(`重新读取失败，草稿未丢弃。${apiErrorMessage(error)}`); }
    finally { if (alive.current) setReloading(false); }
  };

  const renderValidationMessage = (item: string, index: number) => {
    const line = extractLineNumberForFile(item, baseline.name);
    if (line === null) return <p key={`${index}-${item}`}>{item}</p>;
    return (
      <p key={`${index}-${item}`} className="validation-item-row">
        <button type="button" className="validation-line-jump" title={`定位到 ${baseline.name} 第 ${line} 行`} onClick={() => jumpToLine(line)}>
          <span>{item}</span>
          <span className="validation-jump-badge">定位第 {line} 行</span>
        </button>
      </p>
    );
  };

  return <section className="operations-editor configuration-editor" aria-label={`配置编辑 ${baseline.name}`}>
    {recovered ? <InlineNotice>已恢复本次网页登录期间离开页面前的未保存草稿和原版本；未自动保存或重新校验。刷新整个网页或退出登录不会保留此内存副本。</InlineNotice> : null}
    <div className="configuration-editor-heading">
      <strong>{baseline.name}</strong>
      <div className="configuration-editor-heading-actions">
        <button
          className="button button-small button-outline"
          type="button"
          disabled={!canOpenDiff}
          title={
            !dirty
              ? '当前配置与编辑基线一致'
              : parameterDirty && !parameterForm
                ? '参数表单暂不可用，无法合并未提交参数进行对比'
                : parameterDirty
                  ? '合并当前参数表单修改后对比改动'
                  : '对比当前草稿与编辑基线的改动'
          }
          onClick={() => void openDiff()}
        >
          <FileDiff size={15} aria-hidden="true" />
          {diffPreparing ? '正在生成对比…' : '对比改动 (Diff)'}
        </button>
        <span className={`configuration-file-state${dirty ? ' is-dirty' : document.restart_required ? ' is-pending' : ''}`}>{dirty ? '有未保存更改' : document.restart_required ? '已保存，等待重启应用' : '未修改'}</span>
      </div>
    </div>
    <ol className="configuration-steps" aria-label="配置更新步骤">
      <li aria-current={workflowStep === 'edit' ? 'step' : undefined}><span>1</span><div><strong>编辑</strong></div></li>
      <li aria-current={workflowStep === 'validate' ? 'step' : undefined}><span>2</span><div><strong>校验</strong></div></li>
      <li aria-current={workflowStep === 'save' ? 'step' : undefined}><span>3</span><div><strong>保存 / 申请重启</strong></div></li>
    </ol>
    {localError ? <div className="top-error" role="alert">{localError}</div> : null}
    {validate.error ? <div className="top-error" role="alert">校验请求失败，未保存配置。{apiErrorMessage(validate.error)}</div> : null}
    {save.error ? <div className="top-error" role="alert">{save.error instanceof ApiError && save.error.status === 409 && !operationBusy(save.error) ? '保存冲突：草稿及原版本已保留。已刷新下级文件，请核对最新版本后重新编辑。' : `${operationFailure(save.error)} 草稿已保留。`}</div> : null}
    {message ? <div className="success-banner" role="status">{message}</div> : null}
    {shortcutHint ? <InlineNotice tone="warning"><p role="status">{shortcutHint}</p></InlineNotice> : null}
    {stale ? <InlineNotice tone="warning">下级文件已被其他操作修改。草稿与原版本已保留；请下载草稿、核对最新文件，再明确放弃旧基线并重新编辑。</InlineNotice> : null}
    {targetChanged ? <InlineNotice tone="warning">来源配置版本已变化，不能向旧目标保存。请下载草稿后关闭抽屉并重新打开。</InlineNotice> : null}
    {loadedBackup ? <InlineNotice>已将备份 {loadedBackup} 载入草稿，尚未保存或应用。请校验并显式保存。</InlineNotice> : null}
    {replacement ? <div className="operations-confirm-inline" role="alert"><p>当前有未保存更改。确认用{replacement.backup ? '所选备份' : '本地文件'}替换草稿？此步骤不会保存到下级。</p><div className="operations-editor-actions"><button className="button button-small button-secondary" type="button" disabled={busy || !writable || targetChanged} onClick={() => { edit(replacement.content); setLoadedBackup(replacement.backup); }}>确认替换草稿</button><button className="button button-small button-outline" type="button" onClick={() => setReplacement(undefined)}>取消载入</button></div></div> : null}
    {!parameterForm && parameterDirty ? <InlineNotice tone="warning">参数表单能力已不可用，未合并的参数修改仍保留，保存继续锁定。可下载完整 JSON 编辑记录；能力恢复后可继续合并和校验。</InlineNotice> : null}
    {parameterForm ? <ConfigParameters name={baseline.name} preparationRef={parameters} maxBytes={limit} target={target} content={draft} disabled={!writable || save.isPending || validate.isPending || loadingBackup || reloading || importing || stale || targetChanged} onApplied={edit} onDirtyChange={setParameterDirty} onBusyChange={setParameterBusy} initialEdits={parameterEdits} onEditsChange={setParameterEdits} onSaveShortcut={handleSaveShortcut} /> : baseline.name === 'config.toml' ? <InlineNotice>此下级暂未提供参数表单。仍可在下方编辑配置原文；升级支持 configuration_forms 的下级后可使用中文参数设置。</InlineNotice> : null}
    <details ref={rawDetailsRef} open={!parameterForm} className="config-raw-editor">
      <summary>配置原文（高级编辑；点表 CSV 也在此编辑）</summary>
      <div className="field operations-code-field">
        <div className="configuration-raw-header">
          <span>配置内容 · {baseline.name}{dirty ? ' · 未保存' : ''}</span>
          <span className="operations-muted">Ctrl+S 触发校验或无提示时保存</span>
        </div>
        <CodeEditor
          value={draft}
          onChange={(nextContent) => edit(nextContent, true)}
          disabled={!writable || busy || parameterDirty}
          ariaLabel={`配置内容 ${baseline.name}`}
          minHeight={320}
          highlightLine={highlightTarget?.line ?? null}
          highlightTrigger={highlightTarget?.seq}
          errorLines={validationErrorLines}
          onSaveShortcut={handleSaveShortcut}
        />
      </div>
      <p className="operations-muted">UTF-8 文本，最多 {byteSize(limit)}。未保存的参数修改请先校验或撤销，再编辑原文。</p>
    </details>
    {validation ? <div ref={validationRef} className={`operations-validation ${validation.valid ? validation.warnings.length ? 'is-warning' : 'is-valid' : 'is-invalid'}`} role={validation.valid ? 'status' : 'alert'}><strong>{validation.valid ? validation.warnings.length ? '配置可以保存，以下提示不阻止保存' : '当前草稿校验通过' : '当前草稿校验未通过'}</strong>{!validation.valid ? <p>以下错误阻止保存，请修正后重新校验。</p> : null}{validation.errors.map(renderValidationMessage)}{validation.warnings.length ? <details open><summary>点表及其它提示（{validation.warnings.length} 项，不阻止保存）</summary>{validation.warnings.map(renderValidationMessage)}</details> : null}</div> : null}
    <div className="configuration-secondary-heading"><h3>文件工具</h3><span>按需展开，不直接写入下级</span></div>
    <details className="config-secondary-tools"><summary>导入、下载与备份（可选）</summary><p className="operations-muted">载入只替换浏览器草稿；写入下级前仍须校验和保存。</p>
    <div className="configuration-tools-grid"><section className="configuration-tool"><h4>导入本地文件</h4>
    <label className="field"><span>从本地文件载入草稿（不自动保存）</span><input type="file" aria-label="从本地文件载入草稿" accept=".toml,.csv,.txt" disabled={!writable || busy || parameterDirty} onChange={async (event) => {
      const input = event.currentTarget; const file = input.files?.[0]; if (!file) return;
      setImporting(true);
      try {
        if (file.size > limit) throw new Error(`文件超过 ${byteSize(limit)}`);
        const content = new TextDecoder('utf-8', { fatal: true }).decode(await file.arrayBuffer());
        if (content.includes('\0')) throw new Error('配置不能包含 NUL');
        if (alive.current) replaceDraft(content);
      } catch (error) { if (alive.current) setLocalError(`载入失败，草稿已保留。${apiErrorMessage(error)}`); }
      finally { input.value = ''; if (alive.current) setImporting(false); }
    }} /></label></section>
    <section className="configuration-tool"><h4>下载与保留副本</h4><div className="operations-editor-actions"><button className="button button-outline" type="button" disabled={parameterDirty} onClick={() => downloadText(`${target.id}-${baseline.name}.draft`, draft)}><Download size={15} aria-hidden="true" />下载草稿</button><button className="button button-outline" type="button" onClick={() => downloadText(`${baseline.source_id}-${baseline.name}.edit-record.json`, configurationEditRecord({ baseline, content: draft, loadedBackup, parameterEdits }), 'application/json;charset=utf-8')}><Download size={15} aria-hidden="true" />下载完整编辑记录（JSON）</button><button className="button button-outline" type="button" onClick={() => downloadText(`${target.id}-${document.name}`, document.content)}><Download size={15} aria-hidden="true" />下载已读取配置</button></div>
    <p className="operations-muted">完整编辑记录包含来源、原版本及未合并参数，离线和冲突时也可下载。JSON 不能作为 TOML 或 CSV 下发。</p></section>
    <section className="configuration-tool configuration-backup-tool"><h4>恢复自动备份</h4><div className="operations-backups"><label className="field"><span>自动备份版本</span><select aria-label="自动备份版本" value={backupId} onChange={(event) => setBackupId(event.target.value)} disabled={busy || parameterDirty}><option value="">{document.backups.length ? '选择备份，只载入草稿' : '暂无自动备份'}</option>{document.backups.map((backup) => <option value={backup.id} key={backup.id}>{formatDateTime(backup.created_at)} · {backup.id} · {byteSize(backup.size_bytes)}</option>)}</select></label><button className="button button-small button-outline" type="button" disabled={!backupId || busy || parameterDirty || !writable} onClick={() => void loadBackup()}>{loadingBackup ? '正在读取备份…' : '载入备份为草稿'}</button></div>
    {document.backups_truncated ? <p className="operations-muted">仅列出最近 200 份自动备份，旧备份未删除。</p> : null}</section></div>
    </details>
    <details className="config-version-tools"><summary>文件版本与放弃更改</summary><dl className="operations-file-meta"><div><dt>编辑基线版本</dt><dd><code>{baseline.revision}</code></dd></div><div><dt>运行中版本</dt><dd><code>{document.active_revision || '未提供'}</code></dd></div><div><dt>文件应用状态</dt><dd>{document.restart_required ? '已保存，待重启' : '文件版本与运行版本一致'}</dd></div></dl><div className="operations-editor-actions"><button className="button button-small button-secondary" type="button" disabled={busy || refreshing} onClick={() => void refresh().catch((error: unknown) => setLocalError(apiErrorMessage(error)))}><RefreshCw size={15} aria-hidden="true" />刷新文件版本（保留草稿）</button><button className="button button-small button-outline" type="button" disabled={busy || refreshing} onClick={() => setDiscarding(true)}>放弃草稿并载入最新</button></div></details>
    {discarding ? <div className="operations-confirm-inline" role="alert"><p>确认放弃当前草稿及参数修改？只有成功读取最新文件后才会替换编辑内容。</p><div className="operations-editor-actions"><button className="button button-danger button-small" type="button" disabled={busy} onClick={() => void reloadCurrent()}>确认放弃并载入最新</button><button className="button button-secondary button-small" type="button" disabled={busy} onClick={() => setDiscarding(false)}>取消放弃</button></div></div> : null}
    {communicationProfiles && onRestartRequested ? <details className="configuration-restart-help"><summary>重启影响与停用检查</summary><p>重启后按已保存的串口、接收和发送开关运行。若要完全停用，请确认串口、接收任务、发送三项均为停用。未保存的草稿不会生效。</p></details> : null}
    <div className="config-primary-actions configuration-actionbar" role="region" aria-label="配置校验与保存">
      <div className="configuration-action-status"><strong>{editorStatus}</strong>{saveDisabledReason ? <small id={saveReasonId} role="status">保存暂不可用：{saveDisabledReason}</small> : <small>校验通过后可保存；保存本身不会重启。</small>}</div>
      <div className="operations-editor-actions"><button className="button button-secondary" type="button" disabled={busy || !writable || targetChanged} onClick={() => void runValidation()}><ShieldCheck size={16} aria-hidden="true" />{validationStage ? '正在校验…' : '校验当前草稿'}</button><button ref={saveButtonRef} className="button button-primary" type="button" disabled={!canSave} aria-describedby={saveDisabledReason ? saveReasonId : undefined} onClick={() => void saveDraft()}><Save size={16} aria-hidden="true" />{save.isPending ? '正在保存…' : '保存到下级'}</button>
        {communicationProfiles && onRestartRequested ? <button className="button button-outline" type="button" disabled={!canSave} aria-describedby={saveDisabledReason ? saveReasonId : undefined} onClick={() => void saveDraft(true)}>保存并申请重启通信程序</button> : null}
        {document.restart_required && onRestartRequested ? <button className="button button-secondary" type="button" disabled={dirty || busy || refreshing || stale || targetChanged || !writable} onClick={() => onRestartRequested({ name: document.name, revision: document.revision })}>前往进程页应用已保存配置</button> : null}
      </div>
      {document.restart_required && onRestartRequested ? <p className="configuration-apply-note">重启将应用此下级全部已保存配置，并影响全部站点与客户端；请在进程页核对目标。</p> : null}
    </div>
    <CodeDiffModal
      open={diffOpen}
      title={`配置改动对比 · ${baseline.name}`}
      fileName={baseline.name}
      before={baseline.content}
      after={diffPreview ?? draft}
      onClose={() => { setDiffOpen(false); setDiffPreview(null); }}
    />
  </section>;
}
