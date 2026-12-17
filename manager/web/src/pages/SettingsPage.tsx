import { useState } from 'react';
import { Activity, Check, Copy, Download, PackageOpen, RefreshCw } from 'lucide-react';
import { useHealth, useOverview, useSystemInfo } from '../api/queries';
import { ErrorState, LoadingState } from '../components/PageState';
import { PageHeader } from '../components/PageHeader';
import { InlineNotice } from '../components/InlineNotice';
import { StatusBadge } from '../components/StatusBadge';
import { formatBytes, formatDateTime, formatDuration } from '../lib/format';
import { healthCheckLabel } from '../lib/labels';

const EXPECTED_CHECK_KEYS = [
  'database',
  'catalog_persistence',
  'upstream_catalog',
  'command_persistence',
  'management_audit_persistence',
  'status_history_persistence',
] as const;

export default function SettingsPage() {
  const overview = useOverview();
  const health = useHealth();
  const system = useSystemInfo();
  const [copied, setCopied] = useState(false);

  const loading = overview.isLoading || system.isLoading;
  const error = overview.error ?? system.error;
  const info = system.data;
  const cert = info?.certificate;
  const certUnavailable = !cert || Boolean(cert.error);
  const certInvalid = !certUnavailable && (!cert.validNow || cert.daysRemaining <= 0);
  const certExpiryWarning = !certUnavailable && !certInvalid && cert.expiryWarning;

  const opcEndpoint = info?.opcEndpoint || overview.data?.opcEndpoint || '—';
  const startedAt = info?.startedAt || overview.data?.startedAt;
  const versionText = info?.version || overview.data?.version || '—';
  const gitSha = overview.data?.gitSha && overview.data.gitSha !== '—' ? overview.data.gitSha.slice(0, 7) : '';

  const checkEntries = (() => {
    const raw = health.data?.checks ?? {};
    const keys = [...new Set([...EXPECTED_CHECK_KEYS, ...Object.keys(raw)])];
    return keys
      .filter((key) => key in raw)
      .map((key) => ({ key, value: raw[key], ok: raw[key].trim().toLowerCase() === 'ok' }));
  })();

  const handleCopyEndpoint = async () => {
    if (!opcEndpoint || opcEndpoint === '—') return;
    try {
      await navigator.clipboard.writeText(opcEndpoint);
      setCopied(true);
      window.setTimeout(() => setCopied(false), 1800);
    } catch {
      // Clipboard API unavailable.
    }
  };

  return (
    <div className="page settings-page">
      <PageHeader
        title="系统维护"
        description="查看管理服务健康检查、证书状态、存储空间，导出配置或下载排障诊断包。"
        actions={
          <button
            className="button button-secondary"
            type="button"
            onClick={() => void Promise.all([overview.refetch(), health.refetch(), system.refetch()])}
          >
            <RefreshCw aria-hidden="true" size={15} />
            刷新
          </button>
        }
      />

      {loading ? (
        <LoadingState />
      ) : error ? (
        <ErrorState error={error} onRetry={() => void Promise.all([overview.refetch(), health.refetch(), system.refetch()])} />
      ) : (
        <>
          <div className="settings-layout">
            {/* Card 1: Service & System Health */}
            <section className="settings-section">
              <h2>服务与系统健康</h2>

              <dl className="settings-list">
                <div>
                  <dt>OPC UA 通告地址</dt>
                  <dd className="copyable-dd">
                    <code>{opcEndpoint}</code>
                    {opcEndpoint !== '—' ? (
                      <button type="button" className="button button-small button-secondary" onClick={() => void handleCopyEndpoint()}>
                        {copied ? <><Check size={13} />已复制</> : <><Copy size={13} />复制</>}
                      </button>
                    ) : null}
                  </dd>
                </div>
                {info?.opcListen ? (
                  <div>
                    <dt>OPC UA 实际监听</dt>
                    <dd><code>{info.opcListen}</code></dd>
                  </div>
                ) : null}
                <div>
                  <dt>Web 管理监听</dt>
                  <dd><code>{info?.httpListen || '—'}</code></dd>
                </div>
                <div>
                  <dt>服务版本</dt>
                  <dd>{versionText}{gitSha ? ` (${gitSha})` : ''}</dd>
                </div>
                <div>
                  <dt>启动与运行时长</dt>
                  <dd>
                    {startedAt ? formatDateTime(startedAt) : '—'}
                    {overview.data ? <span className="sub-cell">已连续运行 {formatDuration(overview.data.uptimeSeconds)}</span> : null}
                  </dd>
                </div>
                <div>
                  <dt>服务证书状态</dt>
                  <dd>
                    {cert?.error ? (
                      <InlineNotice tone="error"><p>无法读取服务证书：{cert.error}</p></InlineNotice>
                    ) : !cert ? (
                      <span className="text-muted">—</span>
                    ) : certInvalid ? (
                      <InlineNotice tone="error"><p>证书已过期或尚未生效（剩余 {cert.daysRemaining} 天），请尽快更换服务证书。</p></InlineNotice>
                    ) : certExpiryWarning ? (
                      <InlineNotice tone="warning"><p>证书将在 {cert.daysRemaining} 天后到期（{formatDateTime(cert.notAfter)}），请安排维护窗口更换。</p></InlineNotice>
                    ) : (
                      <span className="text-good">
                        有效 · 剩余 {cert.daysRemaining} 天
                        <span className="sub-cell">到期时间：{formatDateTime(cert.notAfter)}</span>
                      </span>
                    )}
                  </dd>
                </div>
                <div>
                  <dt>存储与磁盘空间</dt>
                  <dd>
                    磁盘剩余 <strong>{info ? formatBytes(info.storage.diskFreeBytes) : '—'}</strong>
                    {info ? (
                      <span className="sub-cell">
                        数据库 {formatBytes(info.storage.databaseBytes)} · 日志 {formatBytes(info.storage.logBytes)} · 数据目录总计 {formatBytes(info.storage.dataDirectoryBytes)}
                      </span>
                    ) : null}
                  </dd>
                </div>
              </dl>

              <div className="health-checks-block">
                <h3>系统健康检查</h3>
                {health.isError ? (
                  <InlineNotice tone="error"><p>无法访问系统健康检查接口。</p></InlineNotice>
                ) : checkEntries.length === 0 ? (
                  <p className="text-muted">暂无子系统检查项。</p>
                ) : (
                  <ul className="health-check-list">
                    {checkEntries.map((item) => (
                      <li key={item.key} className={item.ok ? undefined : 'health-check-failed'}>
                        <div className="health-check-row">
                          <span>{healthCheckLabel(item.key)}</span>
                          <StatusBadge
                            state={item.ok ? 'good' : 'bad'}
                            label={item.ok ? '正常' : '异常'}
                            compact
                          />
                        </div>
                        {!item.ok && item.value ? (
                          <p className="health-check-detail">{item.value}</p>
                        ) : null}
                      </li>
                    ))}
                  </ul>
                )}
              </div>
            </section>

            {/* Card 2: Export & Diagnostics */}
            <section className="settings-section settings-export-card">
              <h2>配置导出与诊断包</h2>
              <p className="section-description">
                导出的 JSON 配置文件不包含任何采集源密码；诊断包包含系统摘要、健康检查、近期告警/审计及日志尾部（不含 SQLite 数据库文件与明文密码），便于离线排查。
              </p>
              <div className="settings-action-grid">
                <a className="button button-primary" href="/api/v1/configuration">
                  <Download size={16} aria-hidden="true" />
                  导出配置 JSON
                </a>
                <a className="button button-outline" href="/api/v1/diagnostics">
                  <PackageOpen size={16} aria-hidden="true" />
                  下载诊断包
                </a>
              </div>
              <dl className="settings-list compact-settings-list">
                <div>
                  <dt>历史保留策略</dt>
                  <dd>
                    {info ? `${info.storage.auditRetentionDays} 天，单表上限 ${info.storage.maxAuditRows.toLocaleString('zh-CN')} 条` : '—'}
                  </dd>
                </div>
                <div>
                  <dt>业务命名空间</dt>
                  <dd><code>ns=2 · urn:SerialServer</code></dd>
                </div>
                <div>
                  <dt>管理命名空间</dt>
                  <dd><code>ns=3 · urn:RcdManager:management</code></dd>
                </div>
              </dl>
            </section>
          </div>

          {/* Collapsed Advanced Diagnostics for R&D */}
          <details className="advanced-section">
            <summary>高级诊断参数（研发排障）</summary>
            <div className="advanced-section-grid">
              <section className="advanced-card">
                <h3>运行指标与队列</h3>
                <dl className="settings-list">
                  <div><dt>Goroutine 数量</dt><dd>{info?.metrics.goroutines ?? '—'}</dd></div>
                  <div><dt>已分配内存 / 堆对象</dt><dd>{info ? `${formatBytes(info.metrics.allocatedBytes)} / ${info.metrics.heapObjects.toLocaleString('zh-CN')}` : '—'}</dd></div>
                  <div><dt>刷新队列深度</dt><dd>{info?.metrics.refreshQueueDepth ?? '—'}</dd></div>
                  <div><dt>待持久化队列</dt><dd>{info ? `点表 ${info.metrics.dirtyCatalogs} / 命令 ${info.metrics.dirtyCommands} / 审计 ${info.metrics.dirtyAudits} / 状态 ${info.metrics.dirtyStatusEvents} / 告警 ${info.metrics.dirtyStatusAlarms}` : '—'}</dd></div>
                  <div><dt>SSE 连接 / 合并丢弃</dt><dd>{info ? `${info.metrics.eventSubscribers} 个订阅端 / ${info.metrics.droppedEventNotifications} 次合并` : '—'}</dd></div>
                </dl>
                <div className="settings-actions">
                  <a className="button button-small button-outline" href="/metrics" target="_blank" rel="noreferrer">
                    <Activity size={14} aria-hidden="true" />
                    打开 Prometheus 指标 (/metrics)
                  </a>
                </div>
              </section>

              <section className="advanced-card">
                <h3>超时与容量上限</h3>
                <dl className="settings-list">
                  <div><dt>采样 / 发布周期</dt><dd>{info ? `${info.samplingIntervalMs} / ${info.publishingIntervalMs} ms` : '—'}</dd></div>
                  <div><dt>命令 / 等待超时</dt><dd>{info ? `${info.commandTimeoutMs} / ${info.pendingTimeoutMs} ms` : '—'}</dd></div>
                  <div><dt>容量上限</dt><dd>{info ? `最多 ${info.maxSources} 个采集源 / ${info.maxSessions} 个上位机连接` : '—'}</dd></div>
                  <div><dt>内网 Host 白名单</dt><dd>{info?.httpAllowedHosts.length ? info.httpAllowedHosts.join(', ') : '默认放行内网地址'}</dd></div>
                  <div><dt>开发模式</dt><dd>{info?.development ? '已开启' : '关闭'}</dd></div>
                </dl>
              </section>

              <section className="advanced-card">
                <h3>证书详细信息</h3>
                <dl className="settings-list">
                  <div><dt>主题 (Subject)</dt><dd>{cert?.subject || '—'}</dd></div>
                  <div><dt>序列号</dt><dd><code>{cert?.serialNumber || '—'}</code></dd></div>
                  <div><dt>有效期</dt><dd>{certUnavailable ? '—' : `${formatDateTime(cert.notBefore)} 至 ${formatDateTime(cert.notAfter)}`}</dd></div>
                  <div><dt>剩余天数</dt><dd className={certUnavailable ? 'text-muted' : certInvalid ? 'text-bad' : certExpiryWarning ? 'text-warning' : 'text-good'}>{certUnavailable ? '—' : cert.daysRemaining}</dd></div>
                  <div><dt>SHA-256 指纹</dt><dd><code className="fingerprint">{cert?.sha256 || '—'}</code></dd></div>
                  <div><dt>Application URI</dt><dd>{cert?.applicationUris.join(', ') || '—'}</dd></div>
                </dl>
              </section>

              <section className="advanced-card">
                <h3>文件与目录路径</h3>
                <dl className="settings-list">
                  <div><dt>数据目录</dt><dd><code>{info?.dataDirectory || '—'}</code></dd></div>
                  <div><dt>SQLite 数据库</dt><dd><code>{info?.databasePath || '—'}</code></dd></div>
                  <div><dt>日志目录</dt><dd><code>{info?.logDirectory || '—'}</code></dd></div>
                </dl>
              </section>
            </div>
          </details>
        </>
      )}
    </div>
  );
}
