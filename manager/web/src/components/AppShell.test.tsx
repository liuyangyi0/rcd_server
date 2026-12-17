import { act, cleanup, fireEvent, render, screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter, Route, Routes } from 'react-router-dom';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { AppShell } from './AppShell';

const state = vi.hoisted(() => ({ stream: 'connected' }));
vi.mock('../api/queries', () => ({ useOverview: () => ({
  data: { managerState: 'running', unacknowledgedAlarms: 0, opcEndpoint: 'opc.tcp://manager:4840', sessionCount: 1, subscriptionCount: 2, totalPoints: 3 },
  isPending: false, isError: false,
}) }));
vi.mock('../hooks/useEventStream', () => ({ useEventStream: () => state.stream }));
vi.mock('./AuthGate', () => ({ AuthAccount: () => <button type="button">账户操作</button> }));

let mobile = true;
const mediaListeners = new Set<() => void>();

beforeEach(() => {
  mobile = true;
  state.stream = 'connected';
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

it('groups all 13 routes once and keeps the diagnostic tools adjacent', () => {
  mobile = false;
  render(app());
  const nav = within(screen.getByRole('navigation', { name: '主导航' }));
  const routes = nav.getAllByRole('link').map((link) => link.getAttribute('href'));
  expect(routes).toHaveLength(13);
  expect(new Set(routes).size).toBe(13);
  const diagnostics = within(nav.getByRole('group', { name: '通信诊断' }));
  expect(diagnostics.getAllByRole('link').map((link) => link.getAttribute('href')))
    .toEqual(['/communication', '/commands', '/lower-logs']);
});
