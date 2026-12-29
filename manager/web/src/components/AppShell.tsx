import { useEffect, useMemo, useRef, useState, useSyncExternalStore } from 'react';
import { Link, NavLink, Outlet, useLocation } from 'react-router-dom';
import { Activity, Bell, BookOpen, Boxes, Cable, ChevronLeft, ClipboardList, Cpu, Gauge, Menu, ScrollText, ServerCog, Settings, Sigma, Tags, TriangleAlert, X } from 'lucide-react';
import { useOverview } from '../api/queries';
import { useEventStream } from '../hooks/useEventStream';
import { ServerClockContext, useServerOffsetMs } from '../hooks/useServerClock';
import { formatNumber } from '../lib/format';
import { AuthAccount } from './AuthGate';
import { RcdBrandMark } from './RcdBrandMark';
import {
  hasOpenDrawer,
  hasOpenOperationsDrawer,
  hasOpenTopologyDrawer,
  isTopOverlay,
  popOverlay,
  pushOverlay,
  subscribeOverlayStack,
} from './overlayStack';

const MOBILE_NAV_QUERY = '(max-width: 820px)';

const NAV_SECTIONS = [
  { label: '运行监视', items: [
    { to: '/', label: '运行总览', icon: Gauge, end: true },
    { to: '/operations', label: '告警与审计', icon: TriangleAlert },
    { to: '/points', label: '点位浏览', icon: Tags },
  ] },
  { label: '来源与计算', items: [
    { to: '/sources', label: '下级来源', icon: ServerCog },
    { to: '/groups', label: '分组与选源', icon: Boxes },
    { to: '/calculations', label: '计算中心', icon: Sigma },
    { to: '/device-versions', label: '设备版本', icon: Cpu },
  ] },
  { label: '通信诊断', items: [
    { to: '/communication', label: '串口通信', icon: Cable },
    { to: '/commands', label: '命令记录', icon: ClipboardList },
    { to: '/lower-logs', label: '下级日志', icon: ScrollText },
  ] },
  { label: '系统与帮助', items: [
    { to: '/settings', label: '系统维护', icon: Settings },
    { to: '/help', label: '帮助中心', icon: BookOpen },
  ] },
] as const;

export function AppShell() {
  const location = useLocation();
  useEffect(() => { window.scrollTo(0, 0); }, [location.pathname]);
  const [collapsed, setCollapsed] = useState(false);
  const [mobileOpen, setMobileOpen] = useState(false);
  const [mobileViewport, setMobileViewport] = useState(() => window.matchMedia(MOBILE_NAV_QUERY).matches);
  const menuButtonRef = useRef<HTMLButtonElement>(null);
  const sidebarRef = useRef<HTMLElement>(null);
  const mainRef = useRef<HTMLElement>(null);
  const breakpointFocusRef = useRef<{ destination: 'navigation' | 'menu'; from: Element | null } | undefined>(undefined);
  const mobileNavigationOpen = mobileViewport && mobileOpen;
  const overview = useOverview();
  const streamState = useEventStream();
  const openDrawer = useSyncExternalStore(subscribeOverlayStack, hasOpenDrawer, () => false);
  const openTopologyDrawer = useSyncExternalStore(subscribeOverlayStack, hasOpenTopologyDrawer, () => false);
  const openOperationsDrawer = useSyncExternalStore(subscribeOverlayStack, hasOpenOperationsDrawer, () => false);
  const mainClassName = [
    'main-content',
    openDrawer ? 'has-open-drawer' : '',
    openTopologyDrawer ? 'has-open-topology-drawer' : '',
    openOperationsDrawer ? 'has-open-operations-drawer' : '',
  ].filter(Boolean).join(' ');

  useEffect(() => {
    const media = window.matchMedia(MOBILE_NAV_QUERY);
    let wasMobile = media.matches;
    const updateViewport = () => {
      if (media.matches !== wasMobile) {
        const focused = document.activeElement;
        breakpointFocusRef.current = undefined;
        if (media.matches && sidebarRef.current?.contains(focused)) {
          breakpointFocusRef.current = { destination: 'menu', from: focused };
        } else if (!media.matches && (focused === menuButtonRef.current || sidebarRef.current?.querySelector('.mobile-nav-heading')?.contains(focused))) {
          breakpointFocusRef.current = { destination: 'navigation', from: focused };
        }
        wasMobile = media.matches;
      }
      setMobileViewport(media.matches);
      if (!media.matches) setMobileOpen(false);
    };
    updateViewport();
    media.addEventListener('change', updateViewport);
    return () => media.removeEventListener('change', updateViewport);
  }, []);

  useEffect(() => {
    const pending = breakpointFocusRef.current;
    breakpointFocusRef.current = undefined;
    if (!pending || (document.activeElement !== pending.from && document.activeElement !== document.body)) return;
    if (pending.destination === 'menu') menuButtonRef.current?.focus();
    else (sidebarRef.current?.querySelector<HTMLAnchorElement>('nav a.active') ?? sidebarRef.current?.querySelector<HTMLAnchorElement>('nav a'))?.focus();
  }, [mobileViewport]);

  useEffect(() => setMobileOpen(false), [location.key]);

  useEffect(() => {
    if (!mobileNavigationOpen) return;
    const sidebar = sidebarRef.current;
    if (!sidebar) return;
    const previousOverflow = document.body.style.overflow;
    document.body.style.overflow = 'hidden';
    const token = pushOverlay('dialog');
    sidebar.querySelector<HTMLButtonElement>('.mobile-nav-close')?.focus();
    const onKeyDown = (event: KeyboardEvent) => {
      if (!isTopOverlay(token)) return;
      if (event.key === 'Escape') {
        event.preventDefault();
        setMobileOpen(false);
      }
      if (event.key !== 'Tab') return;
      const links = [...sidebar.querySelectorAll<HTMLElement>('a[href], button')]
        .filter((element) => element.tabIndex >= 0 && !element.matches(':disabled')
          && !element.closest('[hidden], [inert], [aria-hidden="true"]')
          && window.getComputedStyle(element).display !== 'none');
      const first = links[0];
      const last = links[links.length - 1];
      if (!first || !last) return;
      if (event.shiftKey && (document.activeElement === first || !sidebar.contains(document.activeElement))) {
        event.preventDefault();
        last.focus();
      } else if (!event.shiftKey && (document.activeElement === last || !sidebar.contains(document.activeElement))) {
        event.preventDefault();
        first.focus();
      }
    };
    document.addEventListener('keydown', onKeyDown);
    return () => {
      document.removeEventListener('keydown', onKeyDown);
      popOverlay(token);
      document.body.style.overflow = previousOverflow;
      if (window.matchMedia(MOBILE_NAV_QUERY).matches) menuButtonRef.current?.focus();
    };
  }, [mobileNavigationOpen]);

  const data = overview.data;
  const serverOffsetMs = useMemo(() => {
    const serverMs = data?.systemTime ? Date.parse(data.systemTime) : Number.NaN;
    if (!Number.isFinite(serverMs) || !overview.dataUpdatedAt) return 0;
    return serverMs - overview.dataUpdatedAt;
  }, [data?.systemTime, overview.dataUpdatedAt]);
  const streamLabel = streamState === 'connected' ? '实时' : streamState === 'mock' ? '演示数据' : streamState === 'connecting' ? '连接中' : '已断开';
  const managerGood = !overview.isError && data?.managerState === 'running';
  const managerPending = overview.isPending;
  const managerLabel = managerPending ? '正在读取' : overview.isError ? '状态获取失败' : managerGood ? '运行中' : '异常';
  const unacknowledgedAlarms = data?.unacknowledgedAlarms ?? 0;
  const hasAlarms = unacknowledgedAlarms > 0;
  const navAlarmLabel = unacknowledgedAlarms > 99 ? '99+' : String(unacknowledgedAlarms);
  const opcEndpointText = data?.opcEndpoint ?? (managerPending ? '正在读取' : '无法获取');
  const streamLightClass = streamState === 'connected'
    ? 'light-good'
    : streamState === 'connecting'
      ? 'light-warn'
      : streamState === 'disconnected'
        ? 'light-bad'
        : 'light-pending';

  return (
    <ServerClockContext.Provider value={serverOffsetMs}>
    <div className={`app-shell${collapsed ? ' sidebar-collapsed' : ''}`}>
      <a
        className="skip-to-main"
        href="#main-content"
        inert={mobileNavigationOpen}
        onClick={(event) => {
          event.preventDefault();
          mainRef.current?.focus();
        }}
      >
        跳至主内容
      </a>
      <header className="topbar" inert={mobileNavigationOpen}>
        <button ref={menuButtonRef} className="mobile-menu-button icon-button" type="button" onClick={() => setMobileOpen(true)} aria-label="打开导航" aria-expanded={mobileNavigationOpen} aria-controls="app-navigation"><Menu aria-hidden="true" size={20} /></button>
        <div className="brand"><span className="brand-mark" aria-hidden="true"><RcdBrandMark className="brand-mark-svg" size={20} strokeWidth={1.8} /></span><span>RCD OPC 管理中心</span></div>
        <div className="topbar-actions">
          <Link className="topbar-monitor-link" to="/flow" title="打开免登录大屏监视">
            <Activity aria-hidden="true" size={14} />
            <span>大屏监视 ↗</span>
          </Link>
          <div className="topbar-telemetry">
            <span className={`topbar-stream-pill stream-${streamState}`} data-stream-state={streamState} title={`实时推送状态：${streamLabel}`}>
              <i aria-hidden="true" />
              <span>{streamLabel}</span>
            </span>
            <span className={`global-service-state ${managerPending ? 'state-pending' : managerGood ? 'state-online' : 'state-offline'}`}><i aria-hidden="true" />管理 OPC {managerLabel}</span>
          </div>
          <Clock />
          <AuthAccount />
          <NavLink className={`icon-button notification-button${hasAlarms ? ' has-alarms' : ''}`} to="/operations?tab=alarms&state=Open&range=all" aria-label="查看未确认告警"><Bell aria-hidden="true" size={16} />{hasAlarms ? <span className="notification-count">{unacknowledgedAlarms}</span> : null}</NavLink>
        </div>
      </header>

      {mobileNavigationOpen ? <button className="mobile-backdrop" type="button" tabIndex={-1} aria-label="关闭导航遮罩" onClick={() => setMobileOpen(false)} /> : null}
      <aside ref={sidebarRef} id="app-navigation" className={`sidebar${mobileNavigationOpen ? ' mobile-open' : ''}`} inert={mobileViewport && !mobileNavigationOpen} aria-hidden={mobileViewport && !mobileNavigationOpen ? true : undefined} role={mobileNavigationOpen ? 'dialog' : undefined} aria-modal={mobileNavigationOpen ? true : undefined} aria-label={mobileNavigationOpen ? '主导航菜单' : undefined}>
        <div className="mobile-nav-heading" inert={!mobileViewport} aria-hidden={!mobileViewport ? true : undefined}><strong>主导航</strong><button className="mobile-nav-close icon-button" type="button" aria-label="关闭导航" onClick={() => setMobileOpen(false)}><X aria-hidden="true" size={20} /></button></div>
        <nav aria-label="主导航">{NAV_SECTIONS.map((section) => <div className="nav-section" role="group" aria-label={section.label} key={section.label}><span className="nav-section-label">{section.label}</span>{section.items.map(({ to, label, icon: Icon, ...item }) => <NavLink key={to} to={to} end={'end' in item ? item.end : undefined} onClick={() => setMobileOpen(false)} aria-label={label} title={collapsed ? label : undefined}><Icon aria-hidden="true" size={17} strokeWidth={1.85} /><span className="nav-item-label">{label}</span>{to === '/operations' && hasAlarms ? <span className="nav-alarm-badge" aria-hidden="true">{navAlarmLabel}</span> : null}</NavLink>)}</div>)}</nav>
        <div className="sidebar-footer"><div className="sidebar-mini-state"><span><i className={managerPending ? 'mini-pending' : managerGood ? 'mini-good' : 'mini-bad'} />管理 OPC {managerLabel}</span><span><i className={streamState === 'connected' ? 'mini-good' : streamState === 'connecting' ? 'mini-warn' : streamState === 'disconnected' ? 'mini-bad' : 'mini-pending'} />实时通知 {streamLabel}</span></div><button className="collapse-button" type="button" tabIndex={mobileViewport ? -1 : undefined} aria-hidden={mobileViewport ? true : undefined} aria-label={collapsed ? '展开导航' : '收起导航'} onClick={() => setCollapsed((value) => !value)}><ChevronLeft size={17} /><span>{collapsed ? '展开' : '收起导航'}</span></button></div>
      </aside>

      <main ref={mainRef} id="main-content" className={mainClassName} tabIndex={-1} inert={mobileNavigationOpen}>{streamState === 'disconnected' ? <p className="stream-warning" role="status">实时通知已断开，数据可能延迟；正在自动重连。</p> : null}<Outlet /></main>
      <footer className="statusbar" inert={mobileNavigationOpen}>
        <span className="statusbar-endpoint-wrap" title={`OPC：${opcEndpointText}`}><i className={`status-light ${managerPending ? 'light-pending' : managerGood ? 'light-good' : 'light-bad'}`} aria-hidden="true" /><span className="statusbar-label">OPC：</span><span className="statusbar-endpoint mono">{opcEndpointText}</span></span>
        <span className="statusbar-stream"><i className={`status-light ${streamLightClass}`} aria-hidden="true" /><span>实时通知：{streamLabel}</span></span>
        <span className="statusbar-metric statusbar-metric-first"><span>客户端会话：</span><b className="mono">{data ? formatNumber(data.sessionCount) : '—'}</b></span>
        <span className="statusbar-metric statusbar-metric-secondary"><span>订阅：</span><b className="mono">{data ? formatNumber(data.subscriptionCount) : '—'}</b></span>
        <span className="statusbar-metric statusbar-metric-secondary"><span>变量：</span><b className="mono">{data ? formatNumber(data.totalPoints) : '—'}</b></span>
      </footer>
    </div>
    </ServerClockContext.Provider>
  );
}

function Clock() {
  const offsetMs = useServerOffsetMs();
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => { const timer = setInterval(() => setNow(Date.now()), 1000); return () => clearInterval(timer); }, []);
  return <span className="topbar-time">{new Date(now + offsetMs).toLocaleString('zh-CN', { hour12: false })}</span>;
}
