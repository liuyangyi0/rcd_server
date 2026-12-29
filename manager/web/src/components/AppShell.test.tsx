import { act, cleanup, fireEvent, render, screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter, Route, Routes } from 'react-router-dom';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { AppShell } from './AppShell';
import { Drawer } from './Drawer';
import { useServerOffsetMs } from '../hooks/useServerClock';

const state = vi.hoisted(() => ({
  stream: 'connected',
  managerState: 'running',
  unacknowledgedAlarms: 0,
  systemTime: undefined as string | undefined,
  dataUpdatedAt: 0,
}));
vi.mock('../api/queries', () => ({ useOverview: () => ({
  data: {
    managerState: state.managerState,
    unacknowledgedAlarms: state.unacknowledgedAlarms,
    opcEndpoint: 'opc.tcp://manager:4840',
    sessionCount: 1,
    subscriptionCount: 2,
    totalPoints: 3,
    systemTime: state.systemTime,
  },
  dataUpdatedAt: state.dataUpdatedAt,
  isPending: false, isError: false,
}) }));
vi.mock('../hooks/useEventStream', () => ({ useEventStream: () => state.stream }));
vi.mock('./AuthGate', () => ({ AuthAccount: () => <button type="button">账户操作</button> }));

let mobile = true;
const mediaListeners = new Set<() => void>();

beforeEach(() => {
  mobile = true;
  state.stream = 'connected';
  state.managerState = 'running';
  state.unacknowledgedAlarms = 0;
  state.systemTime = undefined;
  state.dataUpdatedAt = 0;
  mediaListeners.clear();
  vi.spyOn(window, 'scrollTo').mockImplementation(() => {});
  vi.stubGlobal('matchMedia', vi.fn((query: string) => ({
    get matches() { return mobile; }, media: query,
    addEventListener: (_type: string, listener: () => void) => mediaListeners.add(listener),
    removeEventListener: (_type: string, listener: () => void) => mediaListeners.delete(listener),
  })));
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  document.body.style.overflow = '';
});

function app() {
  return <MemoryRouter><Routes><Route element={<AppShell />}>
    <Route index element={<><h1>测试页面</h1><input aria-label="页面输入" /></>} />
    <Route path="points" element={<h1>点位页面</h1>} />
  </Route></Routes></MemoryRouter>;
}

it('removes the closed mobile navigation from focus and the accessibility tree', () => {
  const { container } = render(app());
  const sidebar = container.querySelector('#app-navigation');
  expect(sidebar).toHaveAttribute('inert');
  expect(sidebar).toHaveAttribute('aria-hidden', 'true');
  expect(screen.queryByRole('navigation', { name: '主导航' })).not.toBeInTheDocument();
  expect(screen.getByRole('button', { name: '打开导航' })).toHaveAttribute('aria-expanded', 'false');
});

it('moves focus into the menu, wraps keyboard navigation, and restores focus and scrolling on Escape', async () => {
  document.body.style.overflow = 'clip';
  const { container } = render(app());
  const opener = screen.getByRole('button', { name: '打开导航' });
  await userEvent.click(opener);
  const menu = screen.getByRole('dialog', { name: '主导航菜单' });
  const close = within(menu).getByRole('button', { name: '关闭导航' });
  const lastLink = within(menu).getByRole('link', { name: '帮助中心' });
  expect(close).toHaveFocus();
  expect(menu).toHaveAttribute('aria-modal', 'true');
  expect(container.querySelector('.topbar')).toHaveAttribute('inert');
  expect(container.querySelector('main')).toHaveAttribute('inert');
  expect(document.body.style.overflow).toBe('hidden');
  fireEvent.keyDown(document, { key: 'Tab', shiftKey: true });
  expect(lastLink).toHaveFocus();
  fireEvent.keyDown(document, { key: 'Tab' });
  expect(close).toHaveFocus();
  fireEvent.keyDown(document, { key: 'Escape' });
  expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
  expect(opener).toHaveFocus();
  expect(document.body.style.overflow).toBe('clip');
  expect(container.querySelector('main')).not.toHaveAttribute('inert');
});

it('closes the mobile menu after choosing a route and preserves explicit names when collapsed', async () => {
  render(app());
  await userEvent.click(screen.getByRole('button', { name: '打开导航' }));
  await userEvent.click(screen.getByRole('link', { name: '点位浏览' }));
  expect(screen.getByRole('heading', { name: '点位页面' })).toBeInTheDocument();
  expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
  act(() => { mobile = false; mediaListeners.forEach((listener) => listener()); });
  await userEvent.click(screen.getByRole('button', { name: '收起导航' }));
  expect(screen.getByRole('link', { name: '点位浏览' })).toHaveAttribute('aria-label', '点位浏览');
});

it('releases the mobile overlay on a desktop resize and does not reopen it on the next mobile resize', async () => {
  const { container } = render(app());
  await userEvent.click(screen.getByRole('button', { name: '打开导航' }));
  act(() => { mobile = false; mediaListeners.forEach((listener) => listener()); });
  expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
  expect(container.querySelector('#app-navigation')).not.toHaveAttribute('inert');
  expect(document.body.style.overflow).toBe('');
  expect(screen.getByRole('link', { name: '运行总览' })).toHaveFocus();
  act(() => { mobile = true; mediaListeners.forEach((listener) => listener()); });
  expect(container.querySelector('#app-navigation')).toHaveAttribute('inert');
  expect(screen.getByRole('button', { name: '打开导航' })).toHaveFocus();
});

it('preserves page input focus in both directions across the navigation breakpoint', () => {
  render(app());
  const input = screen.getByRole('textbox', { name: '页面输入' });
  input.focus();
  act(() => { mobile = false; mediaListeners.forEach((listener) => listener()); });
  expect(input).toHaveFocus();
  act(() => { mobile = true; mediaListeners.forEach((listener) => listener()); });
  expect(input).toHaveFocus();
});

it('preserves focus on desktop navigation links that remain visible after leaving the mobile menu', async () => {
  render(app());
  await userEvent.click(screen.getByRole('button', { name: '打开导航' }));
  const link = screen.getByRole('link', { name: '点位浏览' });
  link.focus();
  act(() => { mobile = false; mediaListeners.forEach((listener) => listener()); });
  expect(link).toHaveFocus();
});

it('keeps a visible stale-data notice outside the closed mobile menu until SSE reconnects', () => {
  state.stream = 'disconnected';
  const view = render(app());
  expect(screen.getByRole('status')).toHaveTextContent('实时通知已断开，数据可能延迟；正在自动重连。');
  expect(screen.getByRole('status').closest('[inert]')).toBeNull();
  state.stream = 'connected';
  view.rerender(app());
  expect(screen.queryByRole('status')).not.toBeInTheDocument();
  expect(screen.getByRole('heading', { name: '测试页面' })).toBeInTheDocument();
});

it('groups 12 sidebar routes across 4 sections and exposes topbar monitor link and SSE pill', () => {
  mobile = false;
  const { container, rerender } = render(app());
  const nav = within(screen.getByRole('navigation', { name: '主导航' }));
  const routes = nav.getAllByRole('link').map((link) => link.getAttribute('href'));
  expect(routes).toHaveLength(12);
  expect(new Set(routes).size).toBe(12);
  expect(routes).not.toContain('/workbench');
  expect(routes).not.toContain('/flow');

  expect(within(nav.getByRole('group', { name: '运行监视' })).getAllByRole('link').map((link) => link.getAttribute('href')))
    .toEqual(['/', '/operations', '/points']);
  expect(within(nav.getByRole('group', { name: '来源与计算' })).getAllByRole('link').map((link) => link.getAttribute('href')))
    .toEqual(['/sources', '/groups', '/calculations', '/device-versions']);
  expect(within(nav.getByRole('group', { name: '通信诊断' })).getAllByRole('link').map((link) => link.getAttribute('href')))
    .toEqual(['/communication', '/commands', '/lower-logs']);
  expect(within(nav.getByRole('group', { name: '系统与帮助' })).getAllByRole('link').map((link) => link.getAttribute('href')))
    .toEqual(['/settings', '/help']);

  const topbar = within(container.querySelector('.topbar') as HTMLElement);
  expect(topbar.getByRole('link', { name: /大屏监视/ })).toHaveAttribute('href', '/flow');
  const pill = container.querySelector('.topbar-stream-pill');
  expect(pill).toHaveAttribute('data-stream-state', 'connected');
  expect(pill).toHaveTextContent('实时');

  state.stream = 'connecting';
  rerender(app());
  expect(container.querySelector('.topbar-stream-pill')).toHaveAttribute('data-stream-state', 'connecting');
  expect(container.querySelector('.topbar-stream-pill')).toHaveTextContent('连接中');

  state.stream = 'disconnected';
  rerender(app());
  expect(container.querySelector('.topbar-stream-pill')).toHaveAttribute('data-stream-state', 'disconnected');
  expect(container.querySelector('.topbar-stream-pill')).toHaveTextContent('已断开');
});

it('provides server clock offset context and links open alarms with range=all', () => {
  mobile = false;
  state.dataUpdatedAt = Date.parse('2026-10-22T02:00:00Z');
  state.systemTime = '2026-10-22T02:00:05Z';
  function ClockProbe() {
    const offset = useServerOffsetMs();
    return <output data-testid="server-offset">{offset}</output>;
  }
  render(<MemoryRouter><Routes><Route element={<AppShell />}><Route index element={<ClockProbe />} /></Route></Routes></MemoryRouter>);
  expect(screen.getByTestId('server-offset')).toHaveTextContent('5000');
  expect(screen.getByRole('link', { name: '查看未确认告警' })).toHaveAttribute('href', '/operations?tab=alarms&state=Open&range=all');
});

it('tracks open detail, topology, and operations drawers via explicit state classes on .main-content', () => {
  mobile = false;
  function DrawerHarness({ open, className }: { open: boolean; className?: string }) {
    return (
      <MemoryRouter>
        <Routes>
          <Route element={<AppShell />}>
            <Route index element={<Drawer open={open} title="测试抽屉" className={className} onClose={() => {}}>内容</Drawer>} />
          </Route>
        </Routes>
      </MemoryRouter>
    );
  }
  const { container, rerender } = render(<DrawerHarness open={false} />);
  const main = container.querySelector('main.main-content')!;
  expect(main).not.toHaveClass('has-open-drawer');

  rerender(<DrawerHarness open />);
  expect(main).toHaveClass('has-open-drawer');
  expect(main).not.toHaveClass('has-open-topology-drawer');
  expect(main).not.toHaveClass('has-open-operations-drawer');

  rerender(<DrawerHarness open className="topology-drawer" />);
  expect(main).toHaveClass('has-open-drawer');
  expect(main).toHaveClass('has-open-topology-drawer');

  rerender(<DrawerHarness open className="operations-drawer" />);
  expect(main).toHaveClass('has-open-drawer');
  expect(main).toHaveClass('has-open-operations-drawer');
  expect(main).not.toHaveClass('has-open-topology-drawer');

  rerender(<DrawerHarness open={false} />);
  expect(main).not.toHaveClass('has-open-drawer');
  expect(main).not.toHaveClass('has-open-operations-drawer');
});

it('renders standalone RcdBrandMark, explicit alarm badge states, and accessible skip-to-main navigation', async () => {
  mobile = false;
  const user = userEvent.setup();
  const { container, rerender } = render(app());

  const brandSvg = container.querySelector('.brand-mark svg.brand-mark-svg');
  expect(brandSvg).not.toBeNull();
  expect(brandSvg).toHaveAttribute('viewBox', '0 0 32 32');
  expect(brandSvg).toHaveAttribute('width', '20');
  expect(brandSvg).toHaveAttribute('height', '20');
  expect(brandSvg).toHaveAttribute('aria-hidden', 'true');
  expect(brandSvg).toHaveAttribute('focusable', 'false');

  const skipLink = screen.getByRole('link', { name: '跳至主内容' });
  expect(skipLink).toHaveClass('skip-to-main');
  expect(skipLink).toHaveAttribute('href', '#main-content');
  const main = container.querySelector('main#main-content') as HTMLElement;
  expect(main).not.toBeNull();
  expect(main).toHaveAttribute('tabindex', '-1');
  await user.click(skipLink);
  expect(main).toHaveFocus();

  const bell = screen.getByRole('link', { name: '查看未确认告警' });
  expect(bell).not.toHaveClass('has-alarms');
  expect(bell.querySelector('.notification-count')).toBeNull();
  const operationsLink = screen.getByRole('link', { name: '告警与审计' });
  expect(operationsLink.querySelector('.nav-alarm-badge')).toBeNull();

  state.unacknowledgedAlarms = 12;
  state.managerState = 'stopped';
  rerender(app());

  expect(bell).toHaveClass('has-alarms');
  expect(bell.querySelector('.notification-count')).toHaveTextContent('12');
  expect(screen.getByRole('link', { name: '告警与审计' })).toBe(operationsLink);
  const navBadge = operationsLink.querySelector('.nav-alarm-badge');
  expect(navBadge).not.toBeNull();
  expect(navBadge).toHaveAttribute('aria-hidden', 'true');
  expect(navBadge).toHaveTextContent('12');
  expect(container.querySelector('.topbar-telemetry .global-service-state')).toHaveClass('state-offline');

  state.unacknowledgedAlarms = 120;
  rerender(app());
  expect(bell.querySelector('.notification-count')).toHaveTextContent('120');
  expect(operationsLink.querySelector('.nav-alarm-badge')).toHaveTextContent('99+');
});
