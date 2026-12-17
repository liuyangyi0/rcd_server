import { useEffect, useMemo, useRef, useState } from 'react';
import { NavLink, Outlet } from 'react-router-dom';
import {
  AlertTriangle,
  Bell,
  Check,
  ChevronLeft,
  Copy,
  DatabaseZap,
  Menu,
  Network,
  Radio,
  Settings,
  Tags,
  TriangleAlert,
  X,
} from 'lucide-react';
import { useHealth, useOverview } from '../api/queries';
import { EventStreamContext, useEventStream } from '../hooks/useEventStream';
import { ServerClockContext } from '../hooks/useServerClock';
import { formatDateTime } from '../lib/format';
import { healthCheckLabel } from '../lib/labels';

const NAV_ITEMS = [
  { to: '/', label: '网关与选源', icon: Network, end: true },
  { to: '/points', label: '点位浏览', icon: Tags },
  { to: '/operations', label: '告警与记录', icon: TriangleAlert, showAlarmBadge: true },
  { to: '/settings', label: '系统维护', icon: Settings },
] as const;

function ServerCalibratedClock({ offsetMs }: { offsetMs: number }) {
  const [nowMs, setNowMs] = useState(() => Date.now());

  useEffect(() => {
    const timer = window.setInterval(() => setNowMs(Date.now()), 1000);
    return () => window.clearInterval(timer);
  }, []);

  const driftSeconds = Math.round(Math.abs(offsetMs) / 1000);
  const calibrated = new Date(nowMs + offsetMs);
  const formatted = calibrated.toLocaleString('zh-CN', { hour12: false });

  return (
    <span className="topbar-clock" title={driftSeconds > 30 ? `本机时间与服务端相差约 ${driftSeconds} 秒，已自动按服务端校准` : '已与管理服务时钟同步'}>
      <span className="topbar-time">{formatted}</span>
      {driftSeconds > 30 ? <span className="clock-drift-badge">时钟偏差 {driftSeconds}s</span> : null}
    </span>
  );
}

export function AppShell() {
  const [collapsed, setCollapsed] = useState(false);
  const [mobileOpen, setMobileOpen] = useState(false);
  const [copiedEndpoint, setCopiedEndpoint] = useState(false);
  const overview = useOverview();
  const health = useHealth();
  const stream = useEventStream();

  const data = overview.data;
  const unacknowledgedAlarms = data?.unacknowledgedAlarms ?? 0;

  // Track clock offset samples at receipt time so disconnecting SSE falls back cleanly
  // to the overview offset without locking onto a stale SSE server_time.
  const streamClockRef = useRef<{ offsetMs: number; receivedAt: number } | undefined>(undefined);
  const lastStreamServerTimeRef = useRef<string | undefined>(undefined);
  const overviewClockRef = useRef<{ offsetMs: number; receivedAt: number } | undefined>(undefined);
  const [serverOffsetMs, setServerOffsetMs] = useState(0);

  const pickServerOffset = (streamConnected: boolean) => {
    const overviewSample = overviewClockRef.current;
    const streamSample = streamConnected ? streamClockRef.current : undefined;
    if (streamSample && overviewSample) {
      return streamSample.receivedAt >= overviewSample.receivedAt ? streamSample.offsetMs : overviewSample.offsetMs;
    }
    return streamSample?.offsetMs ?? overviewSample?.offsetMs ?? 0;
  };

  useEffect(() => {
    if (!data?.systemTime) return;
    const parsed = new Date(data.systemTime).getTime();
    if (!Number.isFinite(parsed)) return;
    const now = Date.now();
    overviewClockRef.current = { offsetMs: parsed - now, receivedAt: now };
    setServerOffsetMs(pickServerOffset(stream.state === 'connected'));
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [data?.systemTime]);

  useEffect(() => {
    if (stream.state === 'connected' && stream.serverTime && stream.serverTime !== lastStreamServerTimeRef.current) {
      const parsed = new Date(stream.serverTime).getTime();
      if (Number.isFinite(parsed)) {
        const now = Date.now();
        lastStreamServerTimeRef.current = stream.serverTime;
        streamClockRef.current = { offsetMs: parsed - now, receivedAt: now };
      }
    }
    setServerOffsetMs(pickServerOffset(stream.state === 'connected'));
  }, [stream.serverTime, stream.state]);

  const failingChecks = useMemo(() => {
    if (!health.data || health.data.ok) return [];
    return Object.entries(health.data.checks).filter(([, value]) => value.trim().toLowerCase() !== 'ok');
  }, [health.data]);

  const serviceBadge = useMemo(() => {
    if (overview.isLoading && !data) return { cls: 'state-checking', label: '连接检查中' };
    if (overview.isError) return { cls: 'state-offline', label: '管理服务失联' };
    if ((health.data && !health.data.ok) || data?.managerState === 'degraded') return { cls: 'state-degraded', label: '服务降级' };
    if (data?.managerState === 'running') return { cls: 'state-online', label: '管理服务运行中' };
    return { cls: 'state-offline', label: '管理服务停止' };
  }, [data, health.data, overview.isError, overview.isLoading]);

  const streamDisplay = useMemo(() => {
    if (stream.state === 'connected') return { cls: 'stream-connected', label: '实时推送正常' };
    if (stream.state === 'connecting') return { cls: 'stream-reconnecting', label: '重连中' };
    return { cls: 'stream-disconnected', label: '推送断开' };
  }, [stream.state]);

  const streamTooltip = useMemo(() => {
    const parts: string[] = [`推送状态：${streamDisplay.label}`];
    if (stream.lastEventAt) parts.push(`最近推送：${formatDateTime(stream.lastEventAt)}`);
    const lastData = stream.lastLowerDataAt || data?.lastLowerDataAt;
    if (lastData) parts.push(`最近采数：${formatDateTime(lastData)}`);
    return parts.join('\n');
  }, [data?.lastLowerDataAt, stream.lastEventAt, stream.lastLowerDataAt, streamDisplay.label]);

  const handleCopyEndpoint = async () => {
    const endpoint = data?.opcEndpoint;
    if (!endpoint || endpoint === '—') return;
    try {
      await navigator.clipboard.writeText(endpoint);
      setCopiedEndpoint(true);
      window.setTimeout(() => setCopiedEndpoint(false), 1800);
    } catch {
      // Clipboard API unavailable in restricted contexts.
    }
  };

  return (
    <EventStreamContext.Provider value={stream}>
      <ServerClockContext.Provider value={serverOffsetMs}>
      <div className={`app-shell${collapsed ? ' sidebar-collapsed' : ''}`}>
        <header className="topbar">
          <div className="topbar-left">
            <button
              className="mobile-menu-button icon-button"
              type="button"
              onClick={() => setMobileOpen((value) => !value)}
              aria-expanded={mobileOpen}
              aria-label={mobileOpen ? '关闭导航' : '打开导航'}
            >
              {mobileOpen ? <X size={20} /> : <Menu size={20} />}
            </button>
            <div className="brand">
              <span className="brand-mark" aria-hidden="true"><DatabaseZap size={22} strokeWidth={2.1} /></span>
              <span>RCD 聚合管理台</span>
            </div>
            {data?.opcEndpoint && data.opcEndpoint !== '—' ? (
              <button
                type="button"
                className="endpoint-pill"
                onClick={() => void handleCopyEndpoint()}
                title="点击复制 OPC UA 服务地址"
              >
                <span className="endpoint-pill-label">OPC UA</span>
                <code>{data.opcEndpoint}</code>
                {copiedEndpoint ? <span className="endpoint-copied"><Check size={13} />已复制</span> : <Copy size={13} aria-hidden="true" />}
              </button>
            ) : null}
          </div>

          <div className="topbar-actions">
            <span className={`global-service-state ${serviceBadge.cls}`}>
              <i />
              {serviceBadge.label}
            </span>
            <span className={`sse-pill ${streamDisplay.cls}`} title={streamTooltip}>
              <Radio size={13} aria-hidden="true" />
              <span>{streamDisplay.label}</span>
            </span>
            <ServerCalibratedClock offsetMs={serverOffsetMs} />
            <NavLink
              className="icon-button notification-button"
              to="/operations?tab=alarms&state=Open"
              aria-label="查看未确认告警"
            >
              <Bell size={19} />
              {unacknowledgedAlarms > 0 ? <span className="notification-count">{unacknowledgedAlarms}</span> : null}
            </NavLink>
          </div>
        </header>

        {mobileOpen ? <button className="mobile-backdrop" type="button" aria-label="关闭导航" onClick={() => setMobileOpen(false)} /> : null}

        <aside className={`sidebar${mobileOpen ? ' mobile-open' : ''}`}>
          <nav aria-label="主导航">
            {NAV_ITEMS.map(({ to, label, icon: Icon, ...item }) => (
              <NavLink
                key={to}
                to={to}
                end={'end' in item ? item.end : undefined}
                onClick={() => setMobileOpen(false)}
                title={collapsed ? label : undefined}
              >
                <Icon size={18} strokeWidth={1.85} />
                <span className="nav-item-label">{label}</span>
                {'showAlarmBadge' in item && item.showAlarmBadge && unacknowledgedAlarms > 0 ? (
                  <span className="nav-badge">{unacknowledgedAlarms}</span>
                ) : null}
              </NavLink>
            ))}
          </nav>
          <div className="sidebar-footer">
            <button
              className="collapse-button"
              type="button"
              aria-label={collapsed ? '展开导航' : '收起导航'}
              title={collapsed ? '展开导航' : '收起导航'}
              onClick={() => setCollapsed((value) => !value)}
            >
              <ChevronLeft size={18} />
              <span>{collapsed ? '展开导航' : '收起导航'}</span>
            </button>
          </div>
        </aside>

        <main className="main-content">
          {health.data && !health.data.ok ? (
            <div className="health-degraded-banner" role="alert">
              <AlertTriangle size={17} aria-hidden="true" />
              <div className="health-degraded-content">
                <strong>管理服务子系统健康检查异常</strong>
                <span>
                  {failingChecks.length > 0
                    ? failingChecks.map(([key, reason]) => `${healthCheckLabel(key)}：${reason}`).join('；')
                    : '部分子系统状态异常，请前往系统维护页查看详情。'}
                </span>
              </div>
              <NavLink className="button button-small button-secondary" to="/settings">查看详情</NavLink>
            </div>
          ) : null}
          <Outlet />
        </main>
      </div>
      </ServerClockContext.Provider>
    </EventStreamContext.Provider>
  );
}
