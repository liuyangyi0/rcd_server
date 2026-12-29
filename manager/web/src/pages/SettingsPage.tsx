import { useRef, useState } from 'react';
import { Activity, Download, PackageOpen, RefreshCw, ShieldAlert, Upload } from 'lucide-react';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { Link, useSearchParams } from 'react-router-dom';
import { api, apiErrorMessage, downloadFromApi } from '../api/client';
import type { ConfigurationDocument, ConfigurationImportResult } from '../api/types';
import { queryKeys, useGroups, useOverview, useSessions, useSystemInfo } from '../api/queries';
import { EmptyState, ErrorState, LoadingState } from '../components/PageState';
import { PageHeader } from '../components/PageHeader';
import { InlineNotice } from '../components/InlineNotice';
import { CopyTextButton } from '../components/CopyTextButton';
import { formatDateTime, shortClientName, shortSessionId } from '../lib/format';
import { SoftwareVersions } from '../features/operations/SoftwareVersions';
import { FleetStatus } from '../features/operations/FleetStatus';
import './SettingsPage.css';

type SettingsTab = 'runtime' | 'security' | 'diagnostics';

function parseSettingsTab(value: string | null): SettingsTab {
  return value === 'security' || value === 'diagnostics' ? value : 'runtime';
}

function formatLoss(count?: number) {
  if (count == null) return '未提供';
  return Number.isSafeInteger(count) ? `${count} 条` : `超过 ${Number.MAX_SAFE_INTEGER} 条`;
}

function formatBytes(value: number): string {
  if (value < 0) return '不可用';
  if (value === 0) return '0 B';
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB'];
  const index = Math.min(units.length - 1, Math.floor(Math.log(value) / Math.log(1024)));
  return `${(value / 1024 ** index).toFixed(index === 0 ? 0 : 1)} ${units[index]}`;
}

export default function SettingsPage() {
  const client = useQueryClient();
  const [searchParams, setSearchParams] = useSearchParams();
  const tab = parseSettingsTab(searchParams.get('tab'));
  const overview = useOverview();
  const groups = useGroups();
  const sessions = useSessions();
  const system = useSystemInfo();
  const fileInput = useRef<HTMLInputElement>(null);
  const [importDocument, setImportDocument] = useState<ConfigurationDocument>();
  const [importFileName, setImportFileName] = useState('');
  const [importMessage, setImportMessage] = useState('');
  const [downloading, setDownloading] = useState<'configuration' | 'diagnostics' | ''>('');
  const [downloadError, setDownloadError] = useState('');

  const selectTab = (next: SettingsTab) => {
    setDownloadError('');
    const updated = new URLSearchParams(searchParams);
    if (next === 'runtime') updated.delete('tab');
    else updated.set('tab', next);
    setSearchParams(updated);
  };

  const importMutation = useMutation({
    mutationFn: ({ document, dryRun }: { document: ConfigurationDocument; dryRun: boolean }) => api.importConfiguration(document, dryRun),
    onSuccess: async (result, variables) => {
      setImportMessage(importSummary(result, variables.dryRun));
      if (!variables.dryRun) {
        await Promise.all([
          client.invalidateQueries({ queryKey: queryKeys.groups }),
          client.invalidateQueries({ queryKey: queryKeys.allSources }),
          client.invalidateQueries({ queryKey: queryKeys.overview }),
          client.invalidateQueries({ queryKey: queryKeys.allManagementAudit }),
        ]);
      }
    },
  });

  const loading = overview.isLoading || sessions.isLoading || groups.isLoading || system.isLoading;
  const error = overview.error ?? sessions.error ?? groups.error ?? system.error;
  const info = system.data;
  const metrics = info?.metrics;
  const historyLost = (metrics?.droppedAudits ?? 0) > 0 || (metrics?.droppedStatusEvents ?? 0) > 0;
  const groupCount = groups.data?.length ?? 0;
  const canImport = groupCount === 0;
  const webPort = window.location.port || (window.location.protocol === 'https:' ? '443' : '80');
  const opcEndpoint = info?.opcEndpoint || overview.data?.opcEndpoint || '';
  const cert = info?.certificate;
  const certHasMetadata = Boolean(cert && (cert.notAfter || cert.subject));
  const certHasState = Boolean(cert && (cert.error || certHasMetadata));
  const certInvalid = Boolean(certHasState && cert && (cert.error || !cert.validNow || cert.daysRemaining <= 0));
  const certPulseTone = !certHasState ? undefined : certInvalid ? 'bad' : cert?.expiryWarning ? 'warning' : undefined;
  const certPulseText = !certHasState
    ? '未提供'
    : cert?.error
      ? '读取失败'
      : certInvalid
        ? '已过期 / 未生效'
        : cert?.expiryWarning
          ? `临期 · ${cert.daysRemaining} 天`
          : `有效 · ${cert?.daysRemaining ?? 0} 天`;
  const versionText = overview.data?.version
    ? `${overview.data.version}${overview.data.gitSha && overview.data.gitSha !== '—' ? ` (${overview.data.gitSha})` : ''}`
    : '—';
  const diskFreeText = info ? formatBytes(info.storage.diskFreeBytes) : '—';
  const sessionRatioText = `${(sessions.data ?? []).length} / ${info?.maxSessions ?? '—'}`;

  const triggerDownload = async (kind: 'configuration' | 'diagnostics', path: string, fallbackName: string) => {
    setDownloadError('');
    setDownloading(kind);
    try {
      await downloadFromApi(path, fallbackName);
    } catch (reason) {
      setDownloadError(apiErrorMessage(reason));
    } finally {
      setDownloading('');
    }
  };

  const chooseConfiguration = async (file?: File) => {
    setImportMessage('');
    importMutation.reset();
    if (!file) return;
    try {
      const parsed = JSON.parse(await file.text()) as ConfigurationDocument;
      setImportDocument(parsed);
      setImportFileName(file.name);
      importMutation.mutate({ document: parsed, dryRun: true });
    } catch (fileError) {
      setImportDocument(undefined);
      setImportFileName(file.name);
      setImportMessage(`无法读取配置文件：${fileError instanceof Error ? fileError.message : 'JSON 格式错误'}`);
    }
  };

  return (
    <div className="page settings-page">
      <PageHeader
        title="系统维护"
        code="MAINTENANCE"
        description="按运行与会话、安全与配置、版本与集群查看管理端状态、证书、备份及诊断。"
        actions={
          <button
            className="button button-secondary btn-compact"
            type="button"
            onClick={() => void Promise.all([overview.refetch(), groups.refetch(), sessions.refetch(), system.refetch()])}
          >
            <RefreshCw aria-hidden="true" size={14} />刷新
          </button>
        }
      />

      {loading ? <LoadingState /> : error ? (
        <ErrorState error={error} onRetry={() => void Promise.all([overview.refetch(), groups.refetch(), sessions.refetch(), system.refetch()])} />
      ) : (
        <>
          {historyLost ? (
            <div role="alert" className="settings-history-warning">
              <InlineNotice tone="warning">
                <strong>历史记录不完整</strong>
                <p>本进程累计缺失管理审计 {formatLoss(metrics?.droppedAudits)}，来源事件 {formatLoss(metrics?.droppedStatusEvents)}。请核对存储状态和原操作记录，不能因缺少记录就重复提交操作。</p>
              </InlineNotice>
            </div>
          ) : null}

          <section className="settings-pulse-strip" aria-label="系统运行摘要">
            <div className="settings-pulse-cell">
              <span>管理端版本</span>
              <strong title={versionText}>{versionText}</strong>
            </div>
            <div className="settings-pulse-cell" data-tone={certPulseTone}>
              <span>证书状态</span>
              <strong title={certPulseText}>{certPulseText}</strong>
            </div>
            <div className="settings-pulse-cell">
              <span>磁盘剩余</span>
              <strong title={diskFreeText}>{diskFreeText}</strong>
            </div>
            <div className="settings-pulse-cell">
              <span>在线 Session</span>
              <strong title={sessionRatioText}>{sessionRatioText}</strong>
            </div>
          </section>

          <div className="tabs-bar" role="tablist" aria-label="系统维护分类">
            {([
              ['runtime', '运行与会话'],
              ['security', '安全与配置'],
              ['diagnostics', '版本与集群'],
            ] as const).map(([id, label]) => (
              <button
                key={id}
                type="button"
                role="tab"
                aria-selected={tab === id}
                className={`tab-pill${tab === id ? ' active' : ''}`}
                onClick={() => selectTab(id)}
              >
                {label}
              </button>
            ))}
          </div>

          {tab === 'runtime' ? (
            <div className="settings-layout">
              <section className="work-panel settings-card">
                <div className="panel-heading">
                  <h2>服务接口</h2>
                  <span className="panel-code" aria-hidden="true">ENDPOINT</span>
                </div>
                <dl className="settings-kv">
                  <div>
                    <dt>OPC UA Endpoint</dt>
                    <dd className="settings-inline-value">
                      <span className="mono">{opcEndpoint || '—'}</span>
                      {opcEndpoint ? <CopyTextButton value={opcEndpoint} label="复制 OPC Endpoint" /> : null}
                    </dd>
                  </div>
                  <div><dt>Web 管理地址</dt><dd className="mono">{window.location.origin}</dd></div>
                  <div><dt>Web 监听</dt><dd className="mono">{info?.httpListen || '—'}</dd></div>
                  <div><dt>应用 URI</dt><dd className="mono">urn:RcdManager:rcd_manager</dd></div>
                  <div><dt>业务命名空间</dt><dd className="mono">ns=2 · urn:SerialServer</dd></div>
                  <div><dt>管理命名空间</dt><dd className="mono">ns=3 · urn:RcdManager:management</dd></div>
                  <div><dt>版本</dt><dd className="mono">{versionText}</dd></div>
                </dl>
              </section>

              <section className="work-panel settings-card">
                <div className="panel-heading">
                  <h2>证书（只读）</h2>
                  <span className="panel-code" aria-hidden="true">TLS CERT</span>
                </div>
                {cert?.error ? (
                  <div className="settings-card-notice">
                    <InlineNotice tone="error"><p>无法读取服务证书：{cert.error}</p></InlineNotice>
                  </div>
                ) : null}
                {!cert?.error && cert && certHasMetadata && (!cert.validNow || cert.daysRemaining <= 0) ? (
                  <div className="settings-card-notice">
                    <InlineNotice tone="error"><p>服务证书已过期或尚未生效，请安排维护窗口更换。</p></InlineNotice>
                  </div>
                ) : !certInvalid && certHasState && cert?.expiryWarning ? (
                  <div className="settings-card-notice">
                    <InlineNotice tone="warning"><p>证书将在 {cert.daysRemaining} 天后到期，请安排维护窗口更换。</p></InlineNotice>
                  </div>
                ) : null}
                <dl className="settings-kv">
                  <div><dt>Subject</dt><dd>{cert?.subject || '—'}</dd></div>
                  <div><dt>有效期</dt><dd className="settings-tabular">{formatDateTime(cert?.notBefore)} 至 {formatDateTime(cert?.notAfter)}</dd></div>
                  <div>
                    <dt>剩余天数</dt>
                    <dd className={!certHasState ? undefined : certInvalid ? 'text-bad mono' : cert?.expiryWarning ? 'text-warning mono' : 'text-good mono'}>
                      {certHasState ? (cert?.daysRemaining ?? '—') : '—'}
                    </dd>
                  </div>
                  <div>
                    <dt>SHA-256 指纹</dt>
                    <dd className="settings-inline-value">
                      <code className="fingerprint mono">{cert?.sha256 || '—'}</code>
                      {cert?.sha256 ? <CopyTextButton value={cert.sha256} label="复制指纹" /> : null}
                    </dd>
                  </div>
                  <div><dt>Application URI</dt><dd className="mono">{cert?.applicationUris.join(', ') || '—'}</dd></div>
                </dl>
              </section>

              <section className="table-panel settings-wide settings-sessions-panel">
                <div className="panel-heading">
                  <div className="panel-heading-inline">
                    <h2>在线上级 Session</h2>
                    <span className="count-badge">{(sessions.data ?? []).length}</span>
                  </div>
                </div>
                {(sessions.data ?? []).length === 0 ? (
                  <EmptyState title="暂无在线 Session" description="上级 OPC 客户端激活 Session 后会显示在这里。" />
                ) : (
                  <div className="table-scroll table-scroll-frame settings-session-scroll">
                    <table className="data-table responsive-table">
                      <thead>
                        <tr>
                          <th>Session ID</th>
                          <th>客户端</th>
                          <th>远端地址</th>
                          <th>激活时间</th>
                          <th>最后活动</th>
                          <th>已选路由</th>
                          <th className="align-right">快捷查看</th>
                        </tr>
                      </thead>
                      <tbody>
                        {(sessions.data ?? []).map((session) => (
                          <tr key={session.id}>
                            <td data-label="Session ID">
                              <span className="settings-session-id">
                                <strong className="mono" title={session.id}>{shortSessionId(session.id)}</strong>
                                <CopyTextButton value={session.id} label="复制 Session ID" />
                              </span>
                            </td>
                            <td data-label="客户端" title={session.clientName}>{shortClientName(session.clientName)}</td>
                            <td data-label="远端地址" className="mono">{session.remoteAddress}</td>
                            <td data-label="激活时间" className="mono">{formatDateTime(session.connectedAt)}</td>
                            <td data-label="最后活动" className="mono">{formatDateTime(session.lastSeenAt)}</td>
                            <td data-label="已选路由" className="mono">{Object.keys(session.selectedSources).length} / {groupCount}</td>
                            <td data-label="快捷查看" className="align-right">
                              <Link className="table-action-link" to={`/points?view=session&session=${encodeURIComponent(session.id)}`}>查看该会话点位</Link>
                            </td>
                          </tr>
                        ))}
                      </tbody>
                    </table>
                  </div>
                )}
              </section>

              <section className="work-panel settings-card">
                <div className="panel-heading">
                  <h2>运行健康与参数</h2>
                  <span className="panel-code" aria-hidden="true">RUNTIME</span>
                </div>
                <dl className="settings-kv">
                  <div><dt>采样 / 发布</dt><dd className="mono">{info?.samplingIntervalMs ?? '—'} / {info?.publishingIntervalMs ?? '—'} ms</dd></div>
                  <div><dt>命令 / Pending 超时</dt><dd className="mono">{info?.commandTimeoutMs ?? '—'} / {info?.pendingTimeoutMs ?? '—'} ms</dd></div>
                  <div><dt>容量限制</dt><dd className="settings-tabular">{info?.maxSources ?? '—'} 个来源 / {info?.maxSessions ?? '—'} 个 Session</dd></div>
                  <div><dt>Goroutine</dt><dd className="mono">{info?.metrics.goroutines ?? '—'}</dd></div>
                  <div><dt>已分配内存</dt><dd className="mono">{info ? formatBytes(info.metrics.allocatedBytes) : '—'}</dd></div>
                  <div><dt>刷新队列</dt><dd className="mono">{info?.metrics.refreshQueueDepth ?? '—'}</dd></div>
                  <div><dt>待持久化（目录 / 命令 / 审计 / 状态 / 告警）</dt><dd className="mono">{info ? `${info.metrics.dirtyCatalogs} / ${info.metrics.dirtyCommands} / ${info.metrics.dirtyAudits} / ${info.metrics.dirtyStatusEvents} / ${info.metrics.dirtyStatusAlarms}` : '—'}</dd></div>
                  <div><dt>积压内存（管理审计 / 来源事件）</dt><dd className="mono">{metrics?.auditBacklogBytes == null ? '—' : formatBytes(metrics.auditBacklogBytes)} / {metrics?.statusEventBacklogBytes == null ? '—' : formatBytes(metrics.statusEventBacklogBytes)}</dd></div>
                  <div><dt>累计缺失（管理审计 / 来源事件）</dt><dd className={historyLost ? 'text-warning settings-tabular' : 'settings-tabular'}>{formatLoss(metrics?.droppedAudits)} / {formatLoss(metrics?.droppedStatusEvents)}</dd></div>
                  <div><dt>SSE 客户端 / 丢弃事件</dt><dd className="mono">{info?.metrics.eventSubscribers ?? '—'} / {info?.metrics.droppedEventNotifications ?? '—'}</dd></div>
                </dl>
              </section>

              <section className="work-panel settings-card">
                <div className="panel-heading">
                  <h2>存储与保留</h2>
                  <span className="panel-code" aria-hidden="true">STORAGE</span>
                </div>
                <dl className="settings-kv">
                  <div>
                    <dt>数据目录</dt>
                    <dd className="settings-path-dd">
                      <span className="settings-path-text mono">{info?.dataDirectory || '—'}</span>
                      <span className="settings-size-chip mono">{info ? formatBytes(info.storage.dataDirectoryBytes) : '—'}</span>
                    </dd>
                  </div>
                  <div>
                    <dt>SQLite</dt>
                    <dd className="settings-path-dd">
                      <span className="settings-path-text mono">{info?.databasePath || '—'}</span>
                      <span className="settings-size-chip mono">{info ? formatBytes(info.storage.databaseBytes) : '—'}</span>
                    </dd>
                  </div>
                  <div>
                    <dt>日志目录</dt>
                    <dd className="settings-path-dd">
                      <span className="settings-path-text mono">{info?.logDirectory || '—'}</span>
                      <span className="settings-size-chip mono">{info ? formatBytes(info.storage.logBytes) : '—'}</span>
                    </dd>
                  </div>
                  <div><dt>磁盘剩余</dt><dd className="mono">{diskFreeText}</dd></div>
                  <div><dt>审计保留</dt><dd className="settings-tabular">{info?.storage.auditRetentionDays ?? '—'} 天，最多 {info?.storage.maxAuditRows.toLocaleString('zh-CN') ?? '—'} 条/表</dd></div>
                </dl>
              </section>
            </div>
          ) : tab === 'security' ? (
            <div className="settings-security-stack">
              <div className="settings-security-grid">
                <section className="work-panel settings-card">
                  <div className="panel-heading">
                    <h2>登录认证与操作者标识</h2>
                    <span className="panel-code" aria-hidden="true">AUTH</span>
                  </div>
                  <div className="settings-card-intro">
                    <p className="section-description">Web 管理登录与 OPC 认证为独立安全边界；管理审计自动记录已登录账号与客户端 IP。修改密码或退出登录请使用页面右上角账号入口。</p>
                  </div>
                  <dl className="settings-kv">
                    <div><dt>Web 管理接口</dt><dd>必须登录，同源写入校验</dd></div>
                    <div><dt>改密 / 退出入口</dt><dd>顶栏右上角账号菜单</dd></div>
                    <div><dt>审计记录</dt><dd>自动归因当前登录账号与来源 IP</dd></div>
                  </dl>
                </section>

                <section className="work-panel settings-card">
                  <div className="panel-heading">
                    <h2>配置导出与恢复</h2>
                    <span className="panel-code" aria-hidden="true">BACKUP</span>
                  </div>
                  <div className="settings-backup-bar">
                    <div className="settings-backup-copy">
                      <strong>只读配置导出</strong>
                      <p className="section-description">配置备份不包含密码，可随时导出留档。</p>
                    </div>
                    <button
                      className="button button-outline btn-compact"
                      type="button"
                      disabled={Boolean(downloading)}
                      onClick={() => void triggerDownload('configuration', '/configuration', 'rcd-manager-configuration.json')}
                    >
                      <Download aria-hidden="true" size={14} />{downloading === 'configuration' ? '正在导出…' : '导出配置 JSON'}
                    </button>
                  </div>
                  {downloadError ? (
                    <div className="settings-backup-error">
                      <InlineNotice tone="error"><p>{downloadError}</p></InlineNotice>
                    </div>
                  ) : null}

                  <div className="settings-danger-zone">
                    <div className="settings-danger-head">
                      <span className="settings-danger-code" aria-hidden="true">RECOVERY</span>
                      <span className={`pill-badge ${canImport ? 'pill-good' : 'pill-warning'}`}>
                        {canImport ? '空实例 · 可执行恢复' : `已有 ${groupCount} 个分组 · 仅允许预检`}
                      </span>
                    </div>
                    <p className="section-description">为避免覆盖在线路由，非空实例仅允许预检，实际恢复请在空配置管理器上执行。</p>
                    <div className="settings-danger-actions">
                      <button className="button button-secondary btn-compact" type="button" onClick={() => fileInput.current?.click()}>
                        <Upload aria-hidden="true" size={14} />选择配置并预检
                      </button>
                      <input
                        ref={fileInput}
                        className="visually-hidden"
                        type="file"
                        accept="application/json,.json"
                        onChange={(event) => {
                          const file = event.target.files?.[0];
                          event.currentTarget.value = '';
                          void chooseConfiguration(file);
                        }}
                      />
                      {importDocument ? (
                        <button
                          className="button button-danger btn-compact"
                          type="button"
                          disabled={!canImport || importMutation.isPending || !importMutation.data?.dryRun}
                          onClick={() => importMutation.mutate({ document: importDocument, dryRun: false })}
                        >
                          <Upload aria-hidden="true" size={14} />导入到空管理器
                        </button>
                      ) : null}
                    </div>
                    {importFileName ? <p className="selected-file">已选择：<span className="mono">{importFileName}</span></p> : null}
                    {importMutation.isPending ? <p className="settings-feedback">正在校验配置文件…</p> : null}
                    {importMutation.error ? <InlineNotice tone="error"><p>{apiErrorMessage(importMutation.error)}</p></InlineNotice> : null}
                    {importMessage ? <InlineNotice tone={importMessage.startsWith('无法') ? 'error' : 'info'}><p>{importMessage}</p></InlineNotice> : null}
                    {!canImport && importDocument ? (
                      <p className="field-error">当前已有分组。为避免覆盖在线路由，只允许预检；实际恢复请在空配置管理器上执行。</p>
                    ) : null}
                  </div>
                </section>
              </div>

              <section className="work-panel settings-caution-panel">
                <div className="panel-heading">
                  <h2>安全边界（保持当前配置）</h2>
                  <span className="panel-code" aria-hidden="true">BOUNDARY</span>
                </div>
                <div className="settings-boundary-grid">
                  <div className="settings-boundary-notices">
                    <InlineNotice tone="warning">
                      <p><strong>Web 管理接口需要登录。</strong> 当前 HTTP 不加密传输，OPC 选源与旧命令接口仍允许匿名控制，下级日志推送独立接入。未启用发送方验证时，来源 ID 无法证明发送方身份。请限制接入网段。</p>
                    </InlineNotice>
                    <div className="security-callout">
                      <ShieldAlert aria-hidden="true" size={20} />
                      <div>
                        <strong>部署前检查</strong>
                        <p>通过 Windows 防火墙或 VLAN 仅允许上级 OPC、运维终端和指定管理网段访问 <span className="mono">4840/{webPort}</span> 端口。</p>
                      </div>
                    </div>
                  </div>
                  <dl className="settings-kv settings-boundary-kv">
                    <div><dt className="mono">None/None</dt><dd className="mono">Anonymous</dd></div>
                    <div><dt className="mono">Basic256Sha256</dt><dd className="mono">SignAndEncrypt · Anonymous / Username</dd></div>
                    <div><dt>跨域写入</dt><dd>拒绝；仅允许同源浏览器请求</dd></div>
                  </dl>
                </div>
              </section>
            </div>
          ) : (
            <div className="settings-stack">
              <SoftwareVersions />
              <FleetStatus />
              <section className="work-panel settings-diag-panel">
                <div className="panel-heading">
                  <h2>指标与诊断入口</h2>
                  <span className="panel-code" aria-hidden="true">DIAGNOSTICS</span>
                </div>
                <div className="settings-diag-body">
                  <p className="section-description">诊断包不包含数据库或密码，只含运行摘要、近期审计和日志尾部；指标接口提供实时 Prometheus 采样。</p>
                  <div className="settings-diag-row">
                    <div className="settings-diag-primary">
                      <button
                        className="button button-primary btn-compact"
                        type="button"
                        disabled={Boolean(downloading)}
                        onClick={() => void triggerDownload('diagnostics', '/diagnostics', 'rcd-manager-diagnostics.zip')}
                      >
                        <PackageOpen aria-hidden="true" size={14} />{downloading === 'diagnostics' ? '正在下载…' : '下载诊断包'}
                      </button>
                      <a className="button button-outline btn-compact" href="/metrics" target="_blank" rel="noreferrer">
                        <Activity aria-hidden="true" size={14} />打开 Prometheus 指标
                      </a>
                    </div>
                    <div className="settings-diag-links">
                      <Link className="button button-secondary btn-compact" to="/operations">告警与审计</Link>
                      <Link className="button button-secondary btn-compact" to="/lower-logs">下级日志</Link>
                      <Link className="button button-secondary btn-compact" to="/communication">串口通信</Link>
                      <Link className="button button-secondary btn-compact" to="/device-versions">设备版本</Link>
                    </div>
                  </div>
                  {downloadError ? <InlineNotice tone="error"><p>{downloadError}</p></InlineNotice> : null}
                </div>
              </section>
            </div>
          )}
        </>
      )}
    </div>
  );
}

function importSummary(result: ConfigurationImportResult, dryRun: boolean): string {
  const prefix = dryRun ? '预检通过' : '配置导入完成';
  const counts = dryRun && result.updatedGroups > 0
    ? `文件包含 ${result.updatedGroups} 个分组、${result.updatedSources} 个来源；当前实例仅允许预检。`
    : `${result.createdGroups} 个分组、${result.createdSources} 个来源。`;
  return `${prefix}：${counts}${result.warnings.length ? ` 提示：${result.warnings.join('；')}` : ''}`;
}
