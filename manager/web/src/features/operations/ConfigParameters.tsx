import { useEffect, useImperativeHandle, useMemo, useRef, useState, type KeyboardEvent, type Ref } from 'react';
import { apiErrorMessage } from '../../api/client';
import { MAX_CONFIG_BYTES, operationsApi, type ConfigEdit, type ConfigField, type ConfigForm, type OperationsTarget } from '../../api/operations';
import './ConfigParameters.css';
import { communicationSwitchKind, parameterInactiveReason, parameterOption, parameterPresentation } from './configParameterPresentation';

export interface ConfigParametersHandle {
  prepare: () => Promise<string>;
  preview: () => Promise<string>;
  discard: () => void;
}

interface Props {
  name?: string;
  target: OperationsTarget;
  content: string;
  disabled: boolean;
  maxBytes?: number;
  onApplied: (content: string) => void;
  onDirtyChange: (dirty: boolean) => void;
  onBusyChange: (busy: boolean) => void;
  initialEdits?: Record<string, string>;
  onEditsChange?: (edits: Record<string, string>) => void;
  preparationRef?: Ref<ConfigParametersHandle>;
  onSaveShortcut?: () => void;
}

function groupDescription(groupName: string, fileName: string): string {
  if (groupName === '串口与通信' && fileName === 'config.toml') {
    return '全局串口默认参数（各串口实际设备路径与波特率在 rcd*.csv 中配置）。';
  }
  const map: Record<string, string> = {
    '通信角色与启停': '先打开串口总开关，再选择接收、发送或同时收发。以下是配置草稿，保存并重启后才生效。',
    '主备与网络': '本机主备部署角色、串口轮询角色与 OPC UA 广告地址（保存后重启生效）。',
    '控制命令': '控制命令的下发次数与最小间隔。',
    '采集轮询': '采集等待时间、重试次数和轮询节奏。',
    '串口与通信': '物理串口的设备路径、格式与通信参数。',
    '同步发送': '同步输入、发送时机和缺失字段补齐策略。',
    '日志': '日志等级、集中推送与本机缓存。',
    '计算': '下级计算方式及本机计算设置。',
    '其它设置': '其它运行与兼容参数。',
  };
  return map[groupName] ?? '';
}

export function ConfigParameters({
  target,
  content,
  disabled,
  maxBytes = MAX_CONFIG_BYTES,
  onApplied,
  onDirtyChange,
  onBusyChange,
  initialEdits,
  onEditsChange,
  preparationRef,
  onSaveShortcut,
  name = 'config.toml',
}: Props) {
  const [form, setForm] = useState<ConfigForm>();
  const [edits, setEdits] = useState<Record<string, string>>(() => initialEdits ?? {});
  const [error, setError] = useState('');
  const [loading, setLoading] = useState(false);
  const [applying, setApplying] = useState(false);
  const [search, setSearch] = useState('');
  const [retry, setRetry] = useState(0);
  const [scope, setScope] = useState('常用参数');
  const preparing = useRef(false);
  const alive = useRef(true);
  useEffect(() => { alive.current = true; return () => { alive.current = false; }; }, []);
  const formScopeRef = useRef(`${target.id}\u0000${target.revision}\u0000${name}`);
  const lastPreparedRef = useRef<{ scopeKey: string; content: string; retry: number } | null>(null);
  const dirty = Object.keys(edits).length > 0;

  useEffect(() => {
    const scopeKey = `${target.id}\u0000${target.revision}\u0000${name}`;
    const targetOrFileChanged = formScopeRef.current !== scopeKey;
    formScopeRef.current = scopeKey;
    if (
      !targetOrFileChanged
      && lastPreparedRef.current
      && lastPreparedRef.current.scopeKey === scopeKey
      && lastPreparedRef.current.content === content
      && lastPreparedRef.current.retry === retry
    ) {
      lastPreparedRef.current = null;
      setLoading(false);
      setError('');
      return;
    }
    lastPreparedRef.current = null;
    const controller = new AbortController();
    setLoading(true); setError('');
    if (targetOrFileChanged) setForm(undefined);
    // Reading definitions is not a user transaction: debounce raw typing and
    // never lock or blur its textarea while the read-only preparation runs.
    const timer = window.setTimeout(() => {
      void operationsApi.prepare(target, name, content, [], controller.signal).then((value) => {
        if (!controller.signal.aborted) setForm(value);
      }).catch((reason: unknown) => {
        if (!controller.signal.aborted) {
          setForm(undefined);
          setError(apiErrorMessage(reason));
        }
      })
        .finally(() => { if (!controller.signal.aborted) setLoading(false); });
    }, 300);
    return () => { window.clearTimeout(timer); controller.abort(); };
  }, [target.id, target.revision, content, retry, name]);
  useEffect(() => { onDirtyChange(dirty); return () => onDirtyChange(false); }, [dirty, onDirtyChange]);
  useEffect(() => { onBusyChange(applying); return () => onBusyChange(false); }, [applying, onBusyChange]);
  useEffect(() => { onEditsChange?.(edits); }, [edits, onEditsChange]);

  const change = (field: ConfigField, value: string) => setEdits((old) => {
    const next = { ...old };
    if (value === String(field.value)) delete next[field.key]; else next[field.key] = value;
    if (field.key === 'communication_role' && value !== String(field.value)) {
      // Each new role starts with the defaults supplied by its communication program.
      for (const item of form?.fields ?? []) if (communicationSwitchKind(item)) delete next[item.key];
    }
    return next;
  });

  const buildChanges = (): ConfigEdit[] => {
    if (!form) throw new Error('参数暂不可提交，请等待读取完成或检查来源状态。');
    if (Object.keys(edits).some((key) => !form.fields.some((field) => field.key === key && !field.readonly))) {
      throw new Error('修改项已不在可编辑参数定义中，请下载或核对草稿后重新读取。');
    }
    return form.fields.filter((field) => Object.prototype.hasOwnProperty.call(edits, field.key)).map((field) => {
      const text = edits[field.key];
      let value: ConfigEdit['value'] = text;
      if (field.kind === 'integer') {
        if (!/^-?\d+$/.test(text) || !Number.isSafeInteger(Number(text))) throw new Error(`${field.label} 必须为安全范围内的整数`);
        value = Number(text);
      } else if (field.kind === 'boolean') {
        if (text !== 'true' && text !== 'false') throw new Error(`${field.label} 必须为启用或停用`);
        value = text === 'true';
      }
      return { path: field.path, value };
    });
  };

  const apply = async () => {
    if (!dirty) return content;
    if (!form || loading || preparing.current || disabled) {
      const reason = new Error('参数暂不可提交，请等待读取完成或检查来源状态。');
      setError(reason.message); throw reason;
    }
    preparing.current = true;
    setApplying(true); setError('');
    try {
      const changes = buildChanges();
      const prepared = await operationsApi.prepare(target, name, content, changes);
      if (!alive.current) throw new Error('参数页面已关闭，未提交校验或保存。');
      if (new TextEncoder().encode(prepared.content).byteLength > maxBytes) throw new Error('合并后的配置超过允许大小，参数修改已保留。');
      const scopeKey = `${target.id}\u0000${target.revision}\u0000${name}`;
      lastPreparedRef.current = { scopeKey, content: prepared.content, retry };
      setForm(prepared);
      setEdits({});
      onApplied(prepared.content);
      return prepared.content;
    } catch (reason) { if (alive.current) setError(apiErrorMessage(reason)); throw reason; }
    finally { preparing.current = false; if (alive.current) setApplying(false); }
  };

  const preview = async () => {
    if (!dirty) return content;
    if (!form || loading || preparing.current) {
      const reason = new Error('参数暂不可对比，请等待读取完成或检查来源状态。');
      setError(reason.message); throw reason;
    }
    preparing.current = true;
    setApplying(true); setError('');
    try {
      const changes = buildChanges();
      const prepared = await operationsApi.prepare(target, name, content, changes);
      if (!alive.current) throw new Error('参数页面已关闭，未生成对比。');
      if (new TextEncoder().encode(prepared.content).byteLength > maxBytes) throw new Error('合并后的配置超过允许大小，参数修改已保留。');
      return prepared.content;
    } catch (reason) { if (alive.current) setError(apiErrorMessage(reason)); throw reason; }
    finally { preparing.current = false; if (alive.current) setApplying(false); }
  };

  useImperativeHandle(preparationRef, () => ({
    prepare: apply,
    preview,
    discard: () => { setEdits({}); setError(''); },
  }));

  const handleKeyDown = (event: KeyboardEvent<HTMLElement>) => {
    if (onSaveShortcut && (event.ctrlKey || event.metaKey) && event.key.toLowerCase() === 's') {
      event.preventDefault();
      onSaveShortcut();
    }
  };

  const { fields, displayByKey, hasCommon, groups } = useMemo(() => {
    const priority = (field: ConfigField) => {
      if (field.key === 'communication_role') return 0;
      const kind = communicationSwitchKind(field);
      return kind ? { port: 1, receive: 2, transmit: 3 }[kind] : 10;
    };
    const fields = [...(form?.fields ?? [])].sort((a, b) => priority(a) - priority(b));
    const displayByKey = new Map(fields.map(field => [field.key, parameterPresentation(field)]));
    const displays = [...displayByKey.values()];
    return { fields, displayByKey, hasCommon: displays.some(d => d.common), groups: [...new Set(displays.map(d => d.group))] };
  }, [form]);
  const roleChanged = fields.some((field) => field.key === 'communication_role' && Object.prototype.hasOwnProperty.call(edits, field.key) && edits[field.key] !== String(field.value));
  const switches = fields.filter((field) => communicationSwitchKind(field));
  const disabledSwitches = switches.filter((field) => (edits[field.key] ?? String(field.value)) === 'false');
  const searchText = search.trim().toLowerCase();
  const byGroup = new Map<string, ConfigField[]>();
  let visibleCount = 0;
  for (const field of fields) {
    if (roleChanged && communicationSwitchKind(field)) continue;
    const display = displayByKey.get(field.key)!;
    const matches = searchText
      ? `${display.label} ${field.key} ${display.hint}`.toLowerCase().includes(searchText)
      : scope === '全部参数' || (scope === '常用参数' && (!hasCommon || display.common)) || scope === display.group;
    if (!matches) continue;
    if (!byGroup.has(display.group)) byGroup.set(display.group, []);
    byGroup.get(display.group)!.push(field);
    visibleCount++;
  }
  const visibleGroups = [...byGroup].map(([groupName, groupFields]) => ({ name: groupName, fields: groupFields }));
  return <section className="config-parameters" aria-label="配置参数表单" onKeyDown={handleKeyDown}>
    <div className="config-section-heading"><h3>修改参数</h3><span className="operations-muted">{Object.keys(edits).length ? `已修改 ${Object.keys(edits).length} 项，尚未保存（Ctrl+S 合并并校验）` : '在下方统一校验与保存'}</span></div>
    {roleChanged ? <div className="config-communication-warning" role="status"><strong>校验后查看新角色的收发配置</strong><p>点击“校验当前草稿”后，查看通信程序返回的点表和三个开关。核对后保存并重启生效。</p></div> : switches.length > 0 ? <div className="config-communication-state" role="status"><strong>草稿启停状态：</strong>{switches.map((field) => `${displayByKey.get(field.key)!.label}：${(edits[field.key] ?? String(field.value)) === 'true' ? '启用' : '停用'}`).join('；')}。{disabledSwitches.some((field) => communicationSwitchKind(field) === 'port') ? ' 串口总开关关闭，接收和发送都不会运行。' : disabledSwitches.length ? ' 停用的方向不会收发；接收和发送互不排斥。' : ' 接收与发送均允许，实际收发仍取决于线路和发送条件。'}保存并重启后生效。</div> : null}
    <div className="config-parameter-filters"><label className="field"><span>显示范围</span><select aria-label="参数显示范围" value={scope} onChange={(e) => setScope(e.target.value)}><option>常用参数</option><option>全部参数</option>{groups.map((group) => <option key={group}>{group}</option>)}</select></label>
    <label className="field"><span>查找参数</span><input type="search" value={search} placeholder="搜索全部参数，例如：发送保护、日志缓存" onChange={(e) => setSearch(e.target.value)} /></label></div>
    {form ? <p className="operations-muted config-parameter-count">显示 {visibleCount} / {fields.length} 项{search.trim() ? ' · 搜索范围为全部参数' : ''} · 默认值与只读项已标记</p> : null}
    {loading ? <p role="status">正在读取参数定义…</p> : null}
    {error ? <div role="alert" className="top-error">{error} 原文和参数修改均保留。{!form ? <button type="button" className="button button-small" onClick={() => setRetry((n) => n + 1)}>重新读取参数</button> : null}</div> : null}
    <div className="config-parameter-groups">{visibleGroups.map((group) => <fieldset className="config-parameter-group" key={group.name}><legend>{group.name}</legend><p className="config-parameter-group-note">{groupDescription(group.name, name)}</p><div className="config-parameter-grid">{group.fields.map((field) => {
      const display = displayByKey.get(field.key)!;
      const value = edits[field.key] ?? String(field.value);
      const options = field.kind === 'boolean' ? [true, false] : field.options;
      const inactiveReason = parameterInactiveReason(field, fields, edits);
      const fieldDisabled = disabled || loading || applying || field.readonly || Boolean(inactiveReason);
      return <label className={`field config-parameter${Object.prototype.hasOwnProperty.call(edits, field.key) ? ' is-edited' : ''}`} key={field.key}><span>{display.label}{field.inherited ? <small className="config-field-badge">默认值</small> : null}{field.readonly ? <small className="config-field-badge">只读</small> : null}</span>
        {options.length ? <select aria-label={display.label} value={value} disabled={fieldDisabled} onChange={(e) => change(field, e.target.value)}>
          {!options.some((option) => String(option) === value) ? <option value={value}>{value}（当前自定义值）</option> : null}
          {options.map((option) => <option key={String(option)} value={String(option)} disabled={field.disabled_options?.includes(option)}>{parameterOption(field, option)}{field.disabled_options?.includes(option) ? '（布局待确认，暂不可选）' : ''}</option>)}
        </select> : <input aria-label={display.label} type={field.kind === 'integer' ? 'number' : 'text'} step={field.kind === 'integer' ? 1 : undefined} value={value} disabled={fieldDisabled} onChange={(e) => change(field, e.target.value)} />}
        {display.hint && !display.hint.startsWith('保存后重启生效；完整校验') ? <small>{display.hint}</small> : null}{inactiveReason ? <small>{inactiveReason}</small> : null}<code title="对应配置字段">{field.key}</code></label>;
    })}</div></fieldset>)}</div>
    {!loading && form && !visibleCount ? <p>没有匹配的参数。数组、点表和其它配置可在下方原文编辑。</p> : null}
    {dirty ? <div className="config-parameter-draft" role="status"><span>参数尚未保存；校验时会合并到草稿。</span><button className="button button-small button-outline" type="button" disabled={disabled || applying || loading} onClick={() => { setEdits({}); setError(''); }}>撤销参数修改</button></div> : null}
  </section>;
}
