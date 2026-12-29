import { useEffect, useMemo, useRef, useState, type ReactNode } from 'react';
import { useQueries } from '@tanstack/react-query';
import { Link, useSearchParams } from 'react-router-dom';
import { operationKeys, operationsApi, type OperationsTarget } from '../api/operations';
import { useSources } from '../api/queries';
import { useCommunicationFrames, useCommunicationPoints, useCommunicationStatus, type CommunicationFrame, type CommunicationPort } from '../api/communication';
import { apiErrorMessage } from '../api/client';
import { PageHeader } from '../components/PageHeader';
import { EmptyState, ErrorState, LoadingState } from '../components/PageState';
import { Pagination } from '../components/Pagination';
import { StatusBadge } from '../components/StatusBadge';
import { copyText } from '../lib/clipboard';
import { formatDateTime } from '../lib/format';
import './CommunicationPage.css';

import PortOverview from '../features/communication/PortOverview';
import PointTable from '../features/communication/PointTable';
import {
  frameStateTone,
  inputCoverage,
  inputMode,
  inputPolicy,
  label,
  pendingFills,
  receiveStateTone,
  transmissionSummary,
} from '../features/communication/status';

const tabs = [['overview', '通信概览'], ['rx', '接收点位'], ['tx', '发送输入'], ['frames', '原始收发报文']] as const;
const isCommunicationSource = (features: readonly string[] = []) => features.includes('communication_diagnostics') || features.includes('communication_profiles');
type FrameWindow = { generation: string; sequence: string; evicted: number };
type FrameSelection = { frame: CommunicationFrame; generation: string; capturedAt: string };
type SummaryTone = 'neutral' | 'warning' | 'bad';

function portSummaryTone(port: CommunicationPort, stale: boolean): SummaryTone {
  if (stale) return 'warning';
  if (port.receive_state === 'OpenFailed' || port.receive_state === 'Disconnected') return 'bad';
  if (port.receive_state === 'Waiting' || port.receive_state === 'Reconnecting') return 'warning';
  return 'neutral';
}

export default function CommunicationPage() {
  const sources = useSources();
  const [params, setParams] = useSearchParams();
  const all = sources.data ?? [];
  const capabilities = useQueries({ queries: all.map((source) => ({ queryKey: operationKeys.capabilities({ id: source.id, revision: source.revision }), queryFn: ({ signal }: { signal: AbortSignal }) => operationsApi.capabilities(source.id, signal, source.revision), retry: false, staleTime: 30_000, refetchOnWindowFocus: false, enabled: source.enabled })) });
  const supported = all.filter((source, index) => source.enabled && isCommunicationSource(capabilities[index]?.data?.features));
  const selected = all.find((s) => s.id === params.get('source'));
  useEffect(() => { if (!params.get('source') && supported[0]) setParams({ source: supported[0].id }, { replace: true }); }, [params, supported[0]?.id, setParams]);
  const cap = selected ? capabilities[all.indexOf(selected)] : undefined;
  const pendingCapabilities = capabilities.some((q, i) => all[i]?.enabled && q.isPending);
  const failedCapabilities = capabilities.filter((q, i) => all[i]?.enabled && q.isError && !q.data);
  const workspaceReady = !sources.isPending && (!sources.isError || Boolean(sources.data)) && selected?.enabled && !cap?.isPending && (!cap?.isError || Boolean(cap?.data)) && cap?.data?.features.includes('communication_diagnostics');
  const sourceControls = (
    <div className="communication-control-row communication-source-controls">
      <label className="field inline-field">
        <span>通信来源</span>
        <select aria-label="通信来源" value={selected?.id ?? ''} onChange={(e) => setParams({ source: e.target.value })}>
          <option value="">选择通信来源</option>
          {all.filter((s, i) => s.id === selected?.id || isCommunicationSource(capabilities[i]?.data?.features) || capabilities[i]?.isError).map((s) => (
            <option key={s.id} value={s.id}>
              {s.name} · {s.id}{sources.isError ? '（来源状态未确认）' : s.connectionState !== 'Connected' ? '（OPC未连接）' : ''}{capabilities[all.indexOf(s)]?.isError ? '（能力读取失败）' : ''}
            </option>
          ))}
        </select>
      </label>
    </div>
  );
  const sourceWarning = sources.isError && sources.data ? (
    <p className="communication-warning" role="status">
      来源列表刷新失败，继续使用上次成功的来源列表；当前连接状态未确认。{sources.dataUpdatedAt ? ` 上次读取：${formatDateTime(new Date(sources.dataUpdatedAt).toISOString())}。` : ''} <span>{apiErrorMessage(sources.error)}</span>{' '}
      <button className="button button-small button-secondary" type="button" onClick={() => void sources.refetch()}>重试来源列表</button>
    </p>
  ) : null;
  return (
    <div className="page communication-page">
      <PageHeader
        title="串口通信"
        code="SERIAL-DIAG"
        description="按物理来源查看收发状态，切换来源不会改变 OPC 客户端选源。"
        actions={(
          <>
            <Link className="button button-small button-secondary" to="/help?topic=communication">使用说明</Link>
            {selected && selected.enabled ? (
              <Link className="button button-small button-primary" to={`/sources?operations=${encodeURIComponent(selected.id)}`}>配置与安全启停</Link>
            ) : null}
          </>
        )}
      />
      {!workspaceReady ? <section className="communication-controls" aria-label="通信查看控制">{sourceControls}</section> : null}
      {!workspaceReady ? sourceWarning : null}
      {sources.isPending ? <LoadingState /> : sources.isError && !sources.data ? <ErrorState error={sources.error} onRetry={() => void sources.refetch()} /> : !selected ? (
        params.get('source') ? <EmptyState title={sources.isError ? '暂无法确认指定通信来源' : '指定的通信来源不存在'} description={sources.isError ? '当前仅有旧来源列表，请重试来源列表后再核对目标。' : '来源可能已删除或链接已失效，请重新选择通信来源。'} action={supported[0] ? <button className="button button-secondary" type="button" onClick={() => setParams({ source: supported[0].id }, { replace: true })}>选择可用通信来源</button> : undefined} /> :
        supported.length ? <LoadingState label="正在打开通信来源…" /> :
        pendingCapabilities ? <LoadingState label="正在确认来源能力…" /> :
        failedCapabilities.length ? <ErrorState title="无法确认通信来源能力" error={failedCapabilities[0].error} onRetry={() => { for (const query of failedCapabilities) void query.refetch(); }} /> :
        <EmptyState title={sources.isError ? '上次来源列表中没有可用的通信来源' : '没有可用的通信来源'} description={sources.isError ? '当前刷新失败，无法确认最新来源；请重试来源列表。' : '在下级OPC登记通信程序；采集程序不提供此页的诊断能力。离线来源无法首次读取诊断。'} />
      ) : !selected.enabled ? <EmptyState title="该来源的OPC连接已禁用" description="诊断读取不会自动启用来源或串口。" /> : cap?.isPending ? <LoadingState /> : cap?.isError && !cap.data ? <ErrorState error={cap.error} onRetry={() => void cap.refetch()} /> : !cap?.data?.features.includes('communication_diagnostics') ? <EmptyState title="该来源尚未提供通信诊断" description="需要通信程序声明communication_diagnostics能力；仅更新网页不会产生原始报文。" action={<Link to={`/sources?operations=${encodeURIComponent(selected.id)}`}>打开来源配置与进程</Link>} /> : <Workspace key={`${selected.id}:${selected.revision}`} target={{ id: selected.id, revision: selected.revision }} connected={!sources.isError && selected.connectionState === 'Connected'} sourceControls={sourceControls} sourceWarning={sourceWarning} />}
    </div>
  );
}

function Workspace({ target, connected, sourceControls, sourceWarning }: { target: OperationsTarget; connected: boolean; sourceControls: ReactNode; sourceWarning: ReactNode }) {
  const [tab, setTab] = useState<string>('overview');
  const [poll, setPoll] = useState(true);
  const [portId, setPortId] = useState('');
  const [page, setPage] = useState(1);
  const [size, setSize] = useState(25);
  const [query, setQuery] = useState(''); const [draft, setDraft] = useState('');
  const [direction, setDirection] = useState('');
  const [anchor, setAnchor] = useState<FrameWindow>();
  const [frameSelection, setFrameSelection] = useState<FrameSelection>();
  const [message, setMessage] = useState('');
  const [notice, setNotice] = useState('');
  const previousGeneration = useRef<string | undefined>(undefined);
  const status = useCommunicationStatus(target, true, poll);
  const ports = status.data?.ports ?? [];
  useEffect(() => {
    if (ports.some((p) => p.port_id === portId)) return;
    const fallback = ports[0]?.port_id ?? '';
    if (fallback === portId) return;
    if (portId) setNotice('原选串口已不在当前运行配置中，已清除其报文窗口和详情，请核对当前串口。');
    setDraft(''); setQuery(''); setDirection(''); setPortId(fallback); setPage(1); setAnchor(undefined); setFrameSelection(undefined); setMessage('');
  }, [ports, portId]);
  const port = ports.find((p) => p.port_id === portId);
  // A status refresh can observe a restart after a concurrent point read has returned.
  // Partition the point cache so that generation changes always trigger a new read.
  const points = useCommunicationPoints(target, { port_id: portId, direction: tab === 'tx' ? 'tx' : 'rx', q: query, offset: (page - 1) * size, limit: size, generation: status.data?.generation }, Boolean(port) && (tab === 'rx' || tab === 'tx'), poll);
  const frameSize = Math.min(size, 50);
  const frames = useCommunicationFrames(target, { port_id: portId, direction, offset: (page - 1) * frameSize, limit: frameSize, generation: anchor?.generation ?? status.data?.generation, before_sequence: anchor?.sequence }, Boolean(port) && tab === 'frames', poll && page === 1 && !anchor);
  useEffect(() => {
    const generation = status.data?.generation;
    if (!generation) return;
    if (previousGeneration.current && previousGeneration.current !== generation) setNotice('通信进程已重启，已清除旧报文窗口和详情。计数从新进程重新开始。');
    previousGeneration.current = generation;
    setAnchor(undefined); setFrameSelection(undefined); setPage(1); setMessage('');
  }, [status.data?.generation]);
  useEffect(() => {
    const snapshot = frames.data;
    if (!snapshot) return;
    setFrameSelection((current) => {
      if (!current || current.generation !== snapshot.generation) return current;
      const frame = snapshot.items.find((item) => item.id === current.frame.id);
      return frame ? { frame, generation: snapshot.generation, capturedAt: snapshot.captured_at } : current;
    });
  }, [frames.data]);
  const reset = () => { setPage(1); setAnchor(undefined); setFrameSelection(undefined); setMessage(''); };
  function resetView() {
    setDraft(''); setQuery(''); setDirection('');
    reset();
  }
  const refresh = () => { void status.refetch(); if (!port) return; if (tab === 'rx' || tab === 'tx') void points.refetch(); else if (tab === 'frames') void frames.refetch(); };
  const pinFrames = () => { if (!anchor && frames.data && frames.data.snapshot_sequence !== '0') setAnchor({ generation: frames.data.generation, sequence: frames.data.snapshot_sequence, evicted: frames.data.evicted }); };
  const returnToLatest = () => { reset(); setPoll(true); if (page === 1 && !anchor) void frames.refetch(); };
  const selectedFrame = frameSelection?.frame;
  const selectedFrameInWindow = frameSelection?.generation === frames.data?.generation && frames.data?.items.some((frame) => frame.id === selectedFrame?.id);
  const tx = port?.transmit;
  const stale = !connected || status.isError;
  const summary = useMemo<Array<{ title: string; value: string | number; caption: string; tone: SummaryTone; mono?: boolean }>>(() => {
    if (!port) return [];
    const txUncertain = Boolean(tx && (tx.tx_result_unknown || tx.transmit_state === 'uncertain'));
    const txInputWarn = Boolean(
      tx && (tx.stale_inputs > 0 || (tx.missing_input_policy === 'require_complete' && tx.missing_inputs > 0)),
    );
    return [
      {
        title: '串口状态',
        value: label(port.receive_state),
        caption: port.baud_rate + ' baud · ' + port.data_bits + ' 位数据',
        tone: portSummaryTone(port, stale),
      },
      {
        title: '解析成功帧',
        value: port.traffic.decoded_frames,
        caption: '收到 ' + port.traffic.received_bytes + ' 字节 · 异常 ' + port.traffic.decode_errors + ' 帧',
        tone: stale || port.traffic.decode_errors > 0 ? 'warning' : 'neutral',
        mono: true,
      },
      {
        title: '完整写出',
        value: tx ? tx.complete_writes + ' 包' : '—',
        caption: tx ? formatDateTime(port.traffic.last_transmit_at) : '未配置发送',
        tone: txUncertain ? 'bad' : stale ? 'warning' : 'neutral',
      },
      {
        title: '客户端已写入',
        value: tx ? tx.received_inputs + ' / ' + tx.required_inputs : '—',
        caption: !tx ? '未配置发送' : stale || !poll ? '上次快照' : !tx.transmit_enabled || !port.enabled ? '发送已停用' : tx.send_on_change ? '变化触发 + 周期发送' : '周期发送',
        tone: txUncertain ? 'bad' : stale || txInputWarn ? 'warning' : 'neutral',
        mono: true,
      },
    ];
  }, [port, stale, tx, poll]);

  const download = (frame: CommunicationFrame) => {
    const raw = `来源=${target.id}\n来源配置修订=${target.revision}\n进程代次=${frameSelection?.generation ?? ''}\n物理串口=${frame.port_id}\n详情快照=${frameSelection?.capturedAt ?? ''}\n方向=${frame.direction}\n阶段=${label(frame.state)}\n时间=${frame.observed_at}\n结束时间=${frame.finished_at ?? ''}\n原始长度=${frame.wire_length}\n截断=${frame.truncated}\n错误=${frame.error}\n\n原始报文HEX\n${frame.wire_hex}\n\n解压载荷HEX\n${frame.payload_hex}\n`;
    const url = URL.createObjectURL(new Blob([raw], { type: 'text/plain;charset=utf-8' })); const a = document.createElement('a'); a.href = url; a.download = `serial-frame-${frame.id}.txt`; a.click(); setTimeout(() => URL.revokeObjectURL(url), 1000);
  };

  return (
    <>
      <section className="communication-controls" aria-label="通信查看控制">
        {sourceControls}
        <div className="communication-control-row communication-runtime-controls">
          <label className="field inline-field">
            <span>物理串口</span>
            <select aria-label="物理串口" value={portId} disabled={!ports.length} onChange={(e) => { setPortId(e.target.value); resetView(); }}>
              {ports.map((p) => <option key={p.port_id} value={p.port_id}>{p.port_id} · {p.device}</option>)}
            </select>
          </label>
          {port ? (
            <StatusBadge
              state={stale ? 'unknown' : receiveStateTone(port.receive_state)}
              label={stale ? `快照：${label(port.receive_state)}` : label(port.receive_state)}
              compact
            />
          ) : null}
          <div className="communication-refresh-actions">
            <label className="communication-poll">
              <input type="checkbox" checked={poll} onChange={(e) => { setPoll(e.target.checked); if (e.target.checked) reset(); else if (tab === 'frames') pinFrames(); }} />
              自动刷新（2秒）
            </label>
            <button className="button button-small button-secondary" type="button" onClick={refresh}>刷新状态</button>
          </div>
        </div>
      </section>
      {sourceWarning}
      {notice ? <p className="communication-warning" role="status">{notice}</p> : null}
      {stale ? (
        <div className="communication-warning" role="status">
          当前来源连接或状态更新不可用。{status.data ? '已有数据是上次成功快照，请核对时间；不代表当前正常。' : '尚未取得状态快照，无法判断串口是否正常。'}
          {status.isError && status.data ? (
            <> <span>{apiErrorMessage(status.error)}</span> <button className="button button-small button-secondary" type="button" onClick={() => void status.refetch()}>重试状态</button></>
          ) : null}
        </div>
      ) : null}
      {status.isError && !status.data ? <ErrorState error={status.error} onRetry={() => void status.refetch()} /> : null}
      {!status.data ? status.isPending ? <LoadingState /> : null : (
        <>
          <div className="communication-tabs-row">
            <div className="tabs-bar" role="tablist" aria-label="串口通信功能">
              {tabs.map(([id, text]) => (
                <button
                  key={id}
                  type="button"
                  role="tab"
                  aria-selected={tab === id}
                  className={`tab-pill${tab === id ? ' active' : ''}`}
                  onClick={() => { if (id !== tab) { setTab(id); resetView(); } }}
                >
                  {text}
                </button>
              ))}
            </div>
            <div className="communication-tabs-meta">
              <span className="communication-snapshot">
                状态快照：{formatDateTime(status.data?.captured_at)}{!poll ? ' · 自动刷新已暂停' : ''}
              </span>
              <span className="communication-readonly-tag">按物理来源查看 · 只读诊断</span>
            </div>
          </div>

          {!port ? <EmptyState title="没有运行中的串口配置" /> : tab === 'overview' ? (
            <>
              <div className="communication-summary" role="group" aria-label="通信数据摘要">
                {summary.map((item) => (
                  <div key={item.title} data-tone={item.tone}>
                    <span>{item.title}</span>
                    <strong className={item.mono ? 'mono' : undefined}>{item.value}</strong>
                    <span>{item.caption}</span>
                  </div>
                ))}
              </div>
              <PortOverview port={port} status={status.data} stale={stale || !poll} />
            </>
          ) : tab === 'rx' || tab === 'tx' ? (
            <section className="table-panel communication-data-panel">
              {tab === 'tx' ? (
                <p className="communication-note">
                  <strong>{stale || !poll ? '写入状态待确认' : inputMode(port)}</strong>
                  {tx ? <> · {inputCoverage(port)}
                    {tx.missing_input_policy === 'fill_normal' && `，${stale || !poll ? '快照' : '当前'}待发补齐${pendingFills(port)}`}。
                    {stale || !poll ? '上次快照' : transmissionSummary(port)}。{inputPolicy(port)}
                    表内显示输入值，上一包请查通信概览。
                  </> : null}
                </p>
              ) : <p className="communication-note">连接管理端请复制下划线名称。下方小字为下级原始 NodeId。</p>}
              <form className="toolbar" onSubmit={(e) => { e.preventDefault(); setQuery(draft); setPage(1); }}>
                <label className="field communication-search-field">
                  <span className="sr-only">搜索变量或说明</span>
                  <input aria-label="搜索通信点位" placeholder="支持下划线名称和下级原名" value={draft} onChange={(e) => setDraft(e.target.value)} />
                </label>
                <button className="button button-small button-secondary" type="submit">搜索</button>
                {query ? <button className="button button-small button-secondary" type="button" onClick={() => { setDraft(''); setQuery(''); setPage(1); }}>清除搜索</button> : null}
                <span className="communication-snapshot">点位快照：{formatDateTime(points.data?.captured_at)}{!poll ? ' · 自动刷新已暂停' : ''}</span>
              </form>
              {points.isError && !points.data ? <ErrorState error={points.error} onRetry={() => void points.refetch()} /> : null}
              {points.isError && points.data ? <p className="communication-warning" role="status">点位刷新失败，下面保留上次快照：{formatDateTime(points.data.captured_at)} · <span>{apiErrorMessage(points.error)}</span> <button className="button button-small button-secondary" type="button" onClick={() => void points.refetch()}>重试点位</button></p> : null}
              {points.isPending ? <LoadingState /> : !points.data ? null : !points.data.items.length ? <EmptyState title={points.data.total ? '当前页已超出点位范围' : '没有匹配的点位'} description={points.data.total ? '请使用分页操作返回有效页。' : undefined} /> : <PointTable port={port} items={points.data.items} stale={stale || !poll || points.isError} />}
              {points.data ? <Pagination page={page} pageSize={size} total={points.data.total} onPageChange={setPage} onPageSizeChange={(n) => { setSize(Math.min(n, 200)); setPage(1); }} /> : null}
            </section>
          ) : (
            <section className="table-panel communication-data-panel">
              <div className="toolbar">
                <label className="field inline-field communication-direction-field">
                  <span>报文方向</span>
                  <select aria-label="报文方向" value={direction} onChange={(e) => { setDirection(e.target.value); reset(); }}>
                    <option value="">全部方向</option>
                    <option value="rx">接收 RX</option>
                    <option value="tx">发送 TX</option>
                  </select>
                </label>
                <span className="communication-cache-note">运行期近期缓存：最多{frames.data?.capacity ?? 128}条；已滚动移除{frames.data?.evicted ?? '—'}条。进程重启后清空，不是完整审计。</span>
                {anchor || !poll ? <button className="button button-small button-secondary" type="button" onClick={returnToLatest}>返回最新报文</button> : null}
              </div>
              <p className="communication-note communication-window-status">报文快照：{formatDateTime(frames.data?.captured_at)} · {anchor ? `固定编号上限 #${anchor.sequence}，报文自动刷新已暂停；状态页仍按总开关刷新。` : poll ? '实时窗口，每2秒刷新。' : '自动刷新已暂停。'}{anchor ? ' 固定编号上限不会保存历史副本，缓存仍可能滚动移除。' : ''}</p>
              {anchor && frames.data && frames.data.evicted > anchor.evicted ? <p className="communication-warning" role="status">浏览期间缓存已有报文被移除，页数和条目可能缩减；可返回最新报文重新定位。</p> : null}
              {frames.isError && !frames.data ? <ErrorState error={frames.error} onRetry={refresh} /> : null}
              {frames.isError && frames.data ? <p className="communication-warning" role="status">报文刷新失败，下面保留上次窗口：{formatDateTime(frames.data.captured_at)} · <span>{apiErrorMessage(frames.error)}</span> <button className="button button-small button-secondary" type="button" onClick={refresh}>重试报文</button></p> : null}
              <div className={`communication-frames-workspace${selectedFrame ? ' is-split' : ''}`}>
                <div className="communication-frames-list">
                  {frames.isPending ? <LoadingState /> : !frames.data ? null : !frames.data.items.length ? (
                    <EmptyState title={frames.data.total || anchor ? '当前页已没有缓存报文' : '还没有收发报文'} description={frames.data.total || anchor ? '报文可能已被滚动移除，请返回有效页或返回最新报文。' : port.enabled ? '等待真实线路数据；此页面不会发送测试报文。' : '当前串口停用，没有报文是正常情况。'} />
                  ) : (
                    <div className="table-scroll table-scroll-frame communication-table-scroll" tabIndex={0} aria-label="原始收发报文表格">
                      <table className="data-table communication-frames-table">
                        <thead>
                          <tr>
                            <th>时间 / 编号</th>
                            <th>方向</th>
                            <th>字节数</th>
                            <th>阶段</th>
                            <th>错误</th>
                            <th>操作</th>
                          </tr>
                        </thead>
                        <tbody>
                          {frames.data.items.map((f) => {
                            const isSelected = selectedFrame?.id === f.id;
                            const frameTone = frameStateTone(f.state);
                            const hasError = Boolean(f.error) || frameTone === 'bad';
                            const rowClass = [
                              hasError ? 'comm-row-bad' : frameTone === 'warning' ? 'comm-row-warning' : '',
                              isSelected ? 'selected-row' : '',
                            ].filter(Boolean).join(' ') || undefined;
                            return (
                              <tr key={f.id} className={rowClass}>
                                <td data-label="时间 / 编号" className="mono">{formatDateTime(f.observed_at)}<small className="mono">#{f.id}</small></td>
                                <td data-label="方向"><span className={`pill-badge ${f.direction === 'rx' ? 'pill-blue' : 'pill-neutral'}`}>{f.direction === 'rx' ? '接收 RX' : '发送 TX'}</span></td>
                                <td data-label="字节数"><span className="mono">{f.wire_length}</span>{f.truncated ? <small>（记录截断）</small> : null}</td>
                                <td data-label="阶段"><StatusBadge state={frameTone} label={label(f.state)} compact /></td>
                                <td data-label="错误">{f.error ? <span className="text-bad">{f.error}</span> : '—'}</td>
                                <td data-label="操作"><button className="button button-secondary btn-compact" type="button" onClick={() => { setFrameSelection({ frame: f, generation: frames.data!.generation, capturedAt: frames.data!.captured_at }); setMessage(''); }}>查看报文</button></td>
                              </tr>
                            );
                          })}
                        </tbody>
                      </table>
                    </div>
                  )}
                  {frames.data ? <Pagination page={page} pageSize={frameSize} total={frames.data.total} onPageChange={(n) => { pinFrames(); setPage(n); }} /> : null}
                </div>
                {selectedFrame ? (
                  <div className="communication-frame" role="region" aria-label={`报文 #${selectedFrame.id} 详情`}>
                    <header className="communication-frame-header">
                      <div>
                        <h2>#{selectedFrame.id} · {label(selectedFrame.state)}</h2>
                        <p className="communication-snapshot">详情快照：{formatDateTime(frameSelection?.capturedAt)}{!selectedFrameInWindow ? '；当前窗口已不含此报文，保留已读取详情，不代表最新发送状态。' : ''}</p>
                      </div>
                      <div className="communication-frame-actions" role="group" aria-label="报文操作">
                        <button className="button button-secondary btn-compact" type="button" onClick={() => download(selectedFrame)}>下载报文</button>
                        <button className="button button-secondary btn-compact" type="button" onClick={() => { void copyText(selectedFrame.wire_hex).then(() => setMessage('已复制原始报文')).catch(() => setMessage('复制失败，请选中报文手动复制')); }}>复制原始报文</button>
                        <button className="button button-secondary btn-compact" type="button" onClick={() => setFrameSelection(undefined)}>收起详情</button>
                      </div>
                    </header>
                    <p className="communication-copy-status" role="status">{message}</p>
                    <dl className="communication-frame-metadata" aria-label="报文元数据">
                      <div><dt>物理串口</dt><dd className="mono">{selectedFrame.port_id}</dd></div>
                      <div><dt>方向</dt><dd>{selectedFrame.direction === 'rx' ? '接收 RX' : '发送 TX'}</dd></div>
                      <div><dt>观察时间</dt><dd className="mono">{formatDateTime(selectedFrame.observed_at)}</dd></div>
                      <div><dt>结束时间</dt><dd className="mono">{formatDateTime(selectedFrame.finished_at)}</dd></div>
                      <div className="communication-detail-wide"><dt>报文长度</dt><dd>线上 {selectedFrame.wire_length} 字节；解压载荷 {selectedFrame.payload_length} 字节{selectedFrame.block_id != null ? `；机组标识 ${selectedFrame.block_id}` : ''}</dd></div>
                    </dl>
                    <p className={`communication-frame-note${selectedFrame.error || selectedFrame.truncated ? ' is-warning' : ''}`}>
                      {selectedFrame.error || '无已记录错误'}{selectedFrame.truncated ? '；缓存内容已截断，不能当作完整原帧重放。' : ''}
                    </p>
                    <div className="communication-hex-grid">
                      <section className="communication-hex-panel" aria-labelledby="communication-wire-heading"><h3 id="communication-wire-heading">线上原始字节（HEX）</h3><pre tabIndex={0}>{selectedFrame.wire_hex || '—'}</pre></section>
                      <section className="communication-hex-panel" aria-labelledby="communication-payload-heading"><h3 id="communication-payload-heading">解压载荷（HEX）</h3><pre tabIndex={0}>{selectedFrame.payload_hex || '尚无有效解压载荷'}</pre></section>
                    </div>
                    <p className="communication-frame-explanation">RX片段不是完整报文；TX写入中、排空中及结果未知都不能当作发送成功。此页没有重发按钮。</p>
                  </div>
                ) : null}
              </div>
            </section>
          )}
        </>
      )}
    </>
  );
}
