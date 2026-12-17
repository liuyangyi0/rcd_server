import { useEffect, useRef, useState } from 'react';
import { NavLink, Outlet, useLocation } from 'react-router-dom';
import { Activity, Bell, BookOpen, Boxes, Cable, ChevronLeft, ClipboardList, Cpu, DatabaseZap, Gauge, Menu, ScrollText, ServerCog, Settings, Sigma, Tags, TriangleAlert, X } from 'lucide-react';
import { useOverview } from '../api/queries';
import { useEventStream } from '../hooks/useEventStream';
import { formatNumber } from '../lib/format';
import { AuthAccount } from './AuthGate';
import { isTopOverlay, popOverlay, pushOverlay } from './overlayStack';

const MOBILE_NAV_QUERY = '(max-width: 820px)';

const NAV_SECTIONS = [
  { label: '运行监视', items: [
    { to: '/', label: '运行总览', icon: Gauge, end: true },
    { to: '/workbench', label: '网关工作台', icon: Gauge },
    { to: '/flow', label: '数据流监视', icon: Activity },
    { to: '/points', label: '点位浏览', icon: Tags },
    { to: '/operations', label: '告警与审计', icon: TriangleAlert },
  ] },
  { label: '来源与数据', items: [
    { to: '/sources', label: '下级 OPC', icon: ServerCog },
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
    { to: '/settings', label: '系统信息', icon: Settings },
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
  const breakpointFocusRef = useRef<{ destination: 'navigation' | 'menu'; from: Element | null } | undefined>(undefined);
  const mobileNavigationOpen = mobileViewport && mobileOpen;
  const overview = useOverview();
  const streamState = useEventStream();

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
  const streamLabel = streamState === 'connected' ? '实时' : streamState === 'mock' ? '演示数据' : streamState === 'connecting' ? '连接中' : '已断开';
  const managerGood = !overview.isError && data?.managerState === 'running';
  const managerPending = overview.isPending;
  const managerLabel = managerPending ? '正在读取' : overview.isError ? '状态获取失败' : managerGood ? '运行中' : '异常';

  return (
    <div className={`app-shell${collapsed ? ' sidebar-collapsed' : ''}`}>
      <header className="topbar" inert={mobileNavigationOpen}>
        <button ref={menuButtonRef} className="mobile-menu-button icon-button" type="button" onClick={() => setMobileOpen(true)} aria-label="打开导航" aria-expanded={mobileNavigationOpen} aria-controls="app-navigation"><Menu aria-hidden="true" size={21} /></button>
        <div className="brand"><span className="brand-mark" aria-hidden="true"><DatabaseZap size={24} strokeWidth={2.1} /></span><span>RCD OPC 管理中心</span></div>
        <div className="topbar-actions">
          <span className={`global-service-state ${managerPending ? 'state-pending' : managerGood ? 'state-online' : 'state-offline'}`}><i />管理 OPC {managerLabel}</span>
          <Clock />
          <AuthAccount />
          <NavLink className="icon-button notification-button" to="/operations?tab=alarms&state=Open" aria-label="查看未确认告警"><Bell size={19} />{data && data.unacknowledgedAlarms > 0 ? <span className="notification-count">{data.unacknowledgedAlarms}</span> : null}</NavLink>
        </div>
      </header>

      {mobileNavigationOpen ? <button className="mobile-backdrop" type="button" tabIndex={-1} aria-label="关闭导航遮罩" onClick={() => setMobileOpen(false)} /> : null}
      <aside ref={sidebarRef} id="app-navigation" className={`sidebar${mobileNavigationOpen ? ' mobile-open' : ''}`} inert={mobileViewport && !mobileNavigationOpen} aria-hidden={mobileViewport && !mobileNavigationOpen ? true : undefined} role={mobileNavigationOpen ? 'dialog' : undefined} aria-modal={mobileNavigationOpen ? true : undefined} aria-label={mobileNavigationOpen ? '主导航菜单' : undefined}>
        <div className="mobile-nav-heading" inert={!mobileViewport} aria-hidden={!mobileViewport ? true : undefined}><strong>主导航</strong><button className="mobile-nav-close icon-button" type="button" aria-label="关闭导航" onClick={() => setMobileOpen(false)}><X aria-hidden="true" size={21} /></button></div>
        <nav aria-label="主导航">{NAV_SECTIONS.map((section) => <div className="nav-section" role="group" aria-label={section.label} key={section.label}><span className="nav-section-label">{section.label}</span>{section.items.map(({ to, label, icon: Icon, ...item }) => <NavLink key={to} to={to} end={'end' in item ? item.end : undefined} onClick={() => setMobileOpen(false)} aria-label={label} title={collapsed ? label : undefined}><Icon aria-hidden="true" size={19} strokeWidth={1.8} /><span>{label}</span></NavLink>)}</div>)}</nav>
        <div className="sidebar-footer"><div className="sidebar-mini-state"><span><i className={managerPending ? 'mini-pending' : managerGood ? 'mini-good' : 'mini-bad'} />管理 OPC {managerLabel}</span><span><i className={streamState === 'connected' ? 'mini-blue' : 'mini-pending'} />实时通知 {streamLabel}</span></div><button className="collapse-button" type="button" tabIndex={mobileViewport ? -1 : undefined} aria-hidden={mobileViewport ? true : undefined} aria-label={collapsed ? '展开导航' : '收起导航'} onClick={() => setCollapsed((value) => !value)}><ChevronLeft size={18} /><span>{collapsed ? '展开' : '收起导航'}</span></button></div>
      </aside>

      <main className="main-content" inert={mobileNavigationOpen}>{streamState === 'disconnected' ? <p className="stream-warning" role="status">实时通知已断开，数据可能延迟；正在自动重连。</p> : null}<Outlet /></main>
      <footer className="statusbar" inert={mobileNavigationOpen}><span><i className={`status-light ${managerPending ? 'light-pending' : managerGood ? 'light-good' : 'light-bad'}`} />OPC：{data?.opcEndpoint ?? (managerPending ? '正在读取' : '无法获取')}</span><span>实时通知：{streamLabel}</span><span>客户端会话：{data ? formatNumber(data.sessionCount) : '—'}</span><span>订阅：{data ? formatNumber(data.subscriptionCount) : '—'}</span><span>变量：{data ? formatNumber(data.totalPoints) : '—'}</span></footer>
    </div>
  );
}

function Clock() {
  const [now, setNow] = useState(() => new Date());
  useEffect(() => { const timer = setInterval(() => setNow(new Date()), 1000); return () => clearInterval(timer); }, []);
  return <span className="topbar-time">{now.toLocaleString('zh-CN', { hour12: false })}</span>;
}
