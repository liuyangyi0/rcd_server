import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, expect, it, vi } from 'vitest';
import { AuthAccount, AuthGate } from './AuthGate';

afterEach(() => { vi.useRealTimers(); vi.restoreAllMocks(); vi.unstubAllGlobals(); });

it('gates content, reports incorrect credentials with error alert, logs in and confirms logout via modal', async () => {
  const fetchMock = vi.fn(async (path: string, init?: RequestInit) => {
    if (path.endsWith('/session')) return json({ authenticated: false });
    if (path.endsWith('/logout')) return new Response(null, { status: 204 });
    if (path.endsWith('/login')) return JSON.parse(String(init?.body)).password === 'admin' ? json({ authenticated: true, username: 'admin' }) : json({ error: { code: 'invalid_credentials', message: '账号或密码错误' } }, 401);
    throw new Error(path);
  });
  vi.stubGlobal('fetch', fetchMock);
  const confirmSpy = vi.spyOn(window, 'confirm');
  const user = userEvent.setup();
  render(<QueryClientProvider client={new QueryClient()}><AuthGate><AuthAccount /><p>受保护的内容</p></AuthGate></QueryClientProvider>);
  expect(screen.queryByText('受保护的内容')).not.toBeInTheDocument();

  await user.type(await screen.findByLabelText('密码'), 'wrong');
  await user.click(screen.getByRole('button', { name: '登录' }));
  const errorAlert = await screen.findByRole('alert');
  expect(errorAlert).toHaveTextContent('账号或密码错误');
  expect(errorAlert).not.toHaveClass('text-warning');
  expect(errorAlert.closest('.notice-error')).not.toBeNull();

  await user.clear(screen.getByLabelText('密码'));
  await user.type(screen.getByLabelText('密码'), 'admin');
  await user.click(screen.getByRole('button', { name: '登录' }));
  expect(await screen.findByText('受保护的内容')).toBeInTheDocument();

  await user.click(screen.getByRole('button', { name: '退出登录' }));
  expect(confirmSpy).not.toHaveBeenCalled();
  const cancelDialog = screen.getByRole('dialog', { name: '确认退出登录' });
  await user.click(within(cancelDialog).getByRole('button', { name: '取消' }));
  expect(screen.getByText('受保护的内容')).toBeInTheDocument();

  await user.click(screen.getByRole('button', { name: '退出登录' }));
  const confirmDialog = screen.getByRole('dialog', { name: '确认退出登录' });
  await user.click(within(confirmDialog).getByRole('button', { name: '确认退出' }));
  await waitFor(() => expect(screen.queryByText('受保护的内容')).not.toBeInTheDocument());
});

it('confirms voluntary password-change entry via modal without using window.confirm', async () => {
  const fetchMock = vi.fn(async (path: string) => {
    if (path.endsWith('/session')) return json({ authenticated: true, username: 'admin' });
    throw new Error(path);
  });
  vi.stubGlobal('fetch', fetchMock);
  const confirmSpy = vi.spyOn(window, 'confirm');
  const user = userEvent.setup();
  render(<QueryClientProvider client={new QueryClient()}><AuthGate><AuthAccount /><p>受保护的内容</p></AuthGate></QueryClientProvider>);
  expect(await screen.findByText('受保护的内容')).toBeInTheDocument();

  await user.click(screen.getByRole('button', { name: '修改密码' }));
  expect(confirmSpy).not.toHaveBeenCalled();
  const dialog = screen.getByRole('dialog', { name: '确认进入修改密码' });
  await user.click(within(dialog).getByRole('button', { name: '继续修改密码' }));
  expect(await screen.findByRole('button', { name: '保存密码' })).toBeInTheDocument();
  expect(screen.queryByText('受保护的内容')).not.toBeInTheDocument();
});

it('switches to password-change mode instead of logging out on password_change_required', async () => {
  let mustChange = false;
  const fetchMock = vi.fn(async (path: string) => {
    if (path.endsWith('/session')) return json({ authenticated: true, username: 'admin', password_change_required: mustChange });
    throw new Error(path);
  });
  vi.stubGlobal('fetch', fetchMock);
  render(<QueryClientProvider client={new QueryClient()}><AuthGate><p>受保护的内容</p></AuthGate></QueryClientProvider>);
  expect(await screen.findByText('受保护的内容')).toBeInTheDocument();
  mustChange = true;
  act(() => { window.dispatchEvent(new Event('rcd-auth-password-change-required')); });
  expect(await screen.findByRole('button', { name: '保存密码' })).toBeInTheDocument();
  expect(screen.queryByText('受保护的内容')).not.toBeInTheDocument();
  expect(screen.queryByText(/登录已过期/)).not.toBeInTheDocument();
  expect(screen.queryByText(/会话已过期/)).not.toBeInTheDocument();
});

it('does not poll /auth/session or clear login errors while unauthenticated', async () => {
  vi.useFakeTimers();
  const fetchMock = vi.fn(async (path: string) => {
    if (path.endsWith('/session')) return json({ authenticated: false });
    if (path.endsWith('/login')) return json({ error: { code: 'invalid_credentials', message: '账号或密码错误' } }, 401);
    throw new Error(path);
  });
  vi.stubGlobal('fetch', fetchMock);
  render(<QueryClientProvider client={new QueryClient()}><AuthGate><p>受保护的内容</p></AuthGate></QueryClientProvider>);
  const flushMicrotasks = async () => { for (let i = 0; i < 20; i += 1) await Promise.resolve(); };
  await act(flushMicrotasks);
  const passwordInput = screen.getByLabelText('密码');
  fireEvent.change(passwordInput, { target: { value: 'wrong' } });
  fireEvent.submit(passwordInput.closest('form')!);
  await act(flushMicrotasks);
  expect(screen.getByText('账号或密码错误')).toBeInTheDocument();
  const sessionCallsBefore = fetchMock.mock.calls.filter(([path]) => String(path).endsWith('/session')).length;
  await act(async () => { await vi.advanceTimersByTimeAsync(120_000); });
  const sessionCallsAfter = fetchMock.mock.calls.filter(([path]) => String(path).endsWith('/session')).length;
  expect(sessionCallsAfter).toBe(sessionCallsBefore);
  expect(screen.getByText('账号或密码错误')).toBeInTheDocument();
});

it('displays and dismisses authenticated .auth-alert when logout fails', async () => {
  const fetchMock = vi.fn(async (path: string) => {
    if (path.endsWith('/session')) return json({ authenticated: true, username: 'admin' });
    if (path.endsWith('/logout')) return json({ error: { code: 'internal_error', message: '退出服务暂不可用' } }, 500);
    throw new Error(path);
  });
  vi.stubGlobal('fetch', fetchMock);
  const user = userEvent.setup();
  render(<QueryClientProvider client={new QueryClient()}><AuthGate><AuthAccount /><p>受保护的内容</p></AuthGate></QueryClientProvider>);
  expect(await screen.findByText('受保护的内容')).toBeInTheDocument();

  await user.click(screen.getByRole('button', { name: '退出登录' }));
  const confirmDialog = screen.getByRole('dialog', { name: '确认退出登录' });
  await user.click(within(confirmDialog).getByRole('button', { name: '确认退出' }));

  const alert = await screen.findByRole('alert');
  expect(alert).toHaveClass('auth-alert');
  expect(alert).toHaveTextContent('退出服务暂不可用');
  expect(screen.getByText('受保护的内容')).toBeInTheDocument();

  await user.click(within(alert).getByRole('button', { name: '关闭' }));
  expect(screen.queryByRole('alert')).not.toBeInTheDocument();
});

it('toggles password visibility, auto-focuses password, resets visibility on submit, and selects password on 401', async () => {
  const fetchMock = vi.fn(async (path: string) => {
    if (path.endsWith('/session')) return json({ authenticated: false });
    if (path.endsWith('/login')) return json({ error: { code: 'invalid_credentials', message: '账号或密码错误' } }, 401);
    throw new Error(path);
  });
  vi.stubGlobal('fetch', fetchMock);
  const user = userEvent.setup();
  render(<QueryClientProvider client={new QueryClient()}><AuthGate><p>受保护的内容</p></AuthGate></QueryClientProvider>);

  const passwordInput = (await screen.findByLabelText('密码')) as HTMLInputElement;
  await waitFor(() => expect(passwordInput).toHaveFocus());
  expect(passwordInput.type).toBe('password');

  const toggleButton = screen.getByRole('button', { name: '显示密码' });
  expect(toggleButton).toHaveAttribute('aria-pressed', 'false');
  await user.click(toggleButton);
  expect(passwordInput.type).toBe('text');
  expect(screen.getByRole('button', { name: '隐藏密码' })).toHaveAttribute('aria-pressed', 'true');

  await user.type(passwordInput, 'wrongpass');
  await user.click(screen.getByRole('button', { name: '登录' }));

  const errorAlert = await screen.findByRole('alert');
  expect(errorAlert).toHaveTextContent('账号或密码错误');
  expect(errorAlert.closest('.notice-error')).not.toBeNull();
  expect(passwordInput.type).toBe('password');
  expect(screen.getByRole('button', { name: '显示密码' })).toHaveAttribute('aria-pressed', 'false');
  expect(passwordInput.value).toBe('wrongpass');
  await waitFor(() => {
    expect(passwordInput).toHaveFocus();
    expect(passwordInput.selectionStart).toBe(0);
    expect(passwordInput.selectionEnd).toBe('wrongpass'.length);
  });
});

it('shows and clears CapsLock hint when CapsLock modifier changes on password input', async () => {
  const fetchMock = vi.fn(async (path: string) => {
    if (path.endsWith('/session')) return json({ authenticated: false });
    throw new Error(path);
  });
  vi.stubGlobal('fetch', fetchMock);
  render(<QueryClientProvider client={new QueryClient()}><AuthGate><p>受保护的内容</p></AuthGate></QueryClientProvider>);

  const passwordInput = await screen.findByLabelText('密码');
  await waitFor(() => expect(passwordInput).toHaveFocus());
  expect(screen.queryByText('大写锁定已开启')).not.toBeInTheDocument();

  fireEvent.keyDown(passwordInput, { key: 'A', modifierCapsLock: true });
  expect(screen.getByText('大写锁定已开启')).toBeInTheDocument();

  fireEvent.keyUp(passwordInput, { key: 'CapsLock', modifierCapsLock: false });
  expect(screen.queryByText('大写锁定已开启')).not.toBeInTheDocument();
});

it('pre-validates UTF-8 byte length and password equality in forced mustChange mode and allows direct logout', async () => {
  const fetchMock = vi.fn(async (path: string) => {
    if (path.endsWith('/session')) return json({ authenticated: true, username: 'admin', password_change_required: true });
    if (path.endsWith('/logout')) return new Response(null, { status: 204 });
    throw new Error(`unexpected fetch: ${path}`);
  });
  vi.stubGlobal('fetch', fetchMock);
  const user = userEvent.setup();
  render(<QueryClientProvider client={new QueryClient()}><AuthGate><p>受保护的内容</p></AuthGate></QueryClientProvider>);

  const currentInput = await screen.findByLabelText('原密码');
  await waitFor(() => expect(currentInput).toHaveFocus());
  expect(screen.getByText(/检测到初始密码或弱密码/)).toBeInTheDocument();

  const newInput = screen.getByLabelText('新密码');
  const confirmInput = screen.getByLabelText('确认新密码');

  await user.type(currentInput, 'initpass1');
  await user.type(newInput, '1234567');
  await user.type(confirmInput, '1234567');
  expect(screen.getByText('UTF-8 8–128 字节 (7)')).toBeInTheDocument();
  await user.click(screen.getByRole('button', { name: '保存密码' }));

  const shortAlert = await screen.findByRole('alert');
  expect(shortAlert).toHaveTextContent('当前 UTF-8 编码为 7 字节');
  expect(shortAlert.closest('.notice-error')).not.toBeNull();
  expect(fetchMock.mock.calls.some(([path]) => String(path).endsWith('/password'))).toBe(false);

  // Multi-byte UTF-8 check: 3 Chinese characters = 9 UTF-8 bytes satisfies 8..128 bytes.
  fireEvent.change(newInput, { target: { value: '密码一' } });
  fireEvent.change(confirmInput, { target: { value: '密码一' } });
  expect(screen.getByText('UTF-8 8–128 字节 (9)').closest('.login-rule-chip')).toHaveClass('is-ok');

  // Multi-byte UTF-8 upper bound: 43 Chinese characters = 129 UTF-8 bytes (> 128) must be rejected client-side.
  const tooLongUtf8 = '密'.repeat(43);
  fireEvent.change(newInput, { target: { value: tooLongUtf8 } });
  fireEvent.change(confirmInput, { target: { value: tooLongUtf8 } });
  expect(screen.getByText('UTF-8 8–128 字节 (129)')).toBeInTheDocument();
  await user.click(screen.getByRole('button', { name: '保存密码' }));
  expect(await screen.findByRole('alert')).toHaveTextContent('当前 UTF-8 编码为 129 字节');
  expect(fetchMock.mock.calls.some(([path]) => String(path).endsWith('/password'))).toBe(false);

  // Same as current password must be rejected client-side.
  fireEvent.change(newInput, { target: { value: 'initpass1' } });
  fireEvent.change(confirmInput, { target: { value: 'initpass1' } });
  await user.click(screen.getByRole('button', { name: '保存密码' }));
  expect(await screen.findByRole('alert')).toHaveTextContent('新密码不能与原密码相同');
  expect(fetchMock.mock.calls.some(([path]) => String(path).endsWith('/password'))).toBe(false);

  // Forced mustChange offers direct logout exit back to login screen.
  await user.click(screen.getByRole('button', { name: '退出登录' }));
  expect(await screen.findByRole('button', { name: '登录' })).toBeInTheDocument();
  expect(fetchMock.mock.calls.some(([path]) => String(path).endsWith('/logout'))).toBe(true);
});

it('renders calm warning notices for session expiry, 429 login_rate_limited, and 429 login_busy', async () => {
  let loginCall = 0;
  const fetchMock = vi.fn(async (path: string) => {
    if (path.endsWith('/session')) return json({ authenticated: true, username: 'admin' });
    if (path.endsWith('/login')) {
      loginCall += 1;
      if (loginCall === 1) {
        return json({ error: { code: 'login_rate_limited', message: '登录尝试过多，请一分钟后重试' } }, 429);
      }
      return json({ error: { code: 'login_busy', message: '登录服务忙，请稍后重试' } }, 429);
    }
    throw new Error(path);
  });
  vi.stubGlobal('fetch', fetchMock);
  const user = userEvent.setup();
  render(<QueryClientProvider client={new QueryClient()}><AuthGate><p>受保护的内容</p></AuthGate></QueryClientProvider>);
  expect(await screen.findByText('受保护的内容')).toBeInTheDocument();

  act(() => { window.dispatchEvent(new Event('rcd-auth-expired')); });
  const expiredNotice = await screen.findByText('会话已过期，请重新登录。');
  expect(expiredNotice.closest('.notice-warning')).not.toBeNull();
  expect(expiredNotice.closest('.notice-error')).toBeNull();

  await user.type(screen.getByLabelText('密码'), 'anypass1');
  await user.click(screen.getByRole('button', { name: '登录' }));
  const rateLimitedAlert = await screen.findByRole('alert');
  expect(rateLimitedAlert).toHaveTextContent('安全冷却');
  expect(rateLimitedAlert.closest('.notice-warning')).not.toBeNull();

  await user.click(screen.getByRole('button', { name: '登录' }));
  const busyAlert = await screen.findByRole('alert');
  expect(busyAlert).toHaveTextContent('当前验证通道繁忙');
  expect(busyAlert.closest('.notice-warning')).not.toBeNull();
});

it('makes zero extra pre-login fetches, hides decorative SVGs from AT, and recovers from session check failure via retry', async () => {
  let attempt = 0;
  const fetchMock = vi.fn(async (path: string) => {
    if (path.endsWith('/session')) {
      attempt += 1;
      if (attempt === 1) throw new TypeError('Failed to fetch');
      return json({ authenticated: false });
    }
    throw new Error(`unexpected pre-login fetch: ${path}`);
  });
  vi.stubGlobal('fetch', fetchMock);
  const user = userEvent.setup();
  const { container } = render(<QueryClientProvider client={new QueryClient()}><AuthGate><p>受保护的内容</p></AuthGate></QueryClientProvider>);

  const retryButton = await screen.findByRole('button', { name: '重试' });
  expect(screen.getByRole('alert')).toHaveTextContent('无法连接管理 API');
  const flowLink = screen.getByRole('link', { name: /实时数据流监视大屏/ });
  expect(flowLink).toHaveAttribute('href', '#/flow');

  await user.click(retryButton);
  expect(await screen.findByRole('button', { name: '登录' })).toBeInTheDocument();

  const requestedUrls = fetchMock.mock.calls.map(([path]) => String(path));
  expect(requestedUrls).toEqual(['/api/v1/auth/session', '/api/v1/auth/session']);

  const decorativeSvgs = container.querySelectorAll('.login-brand-svg, .login-topology-svg');
  expect(decorativeSvgs).toHaveLength(2);
  decorativeSvgs.forEach((svg) => {
    expect(svg).toHaveAttribute('aria-hidden', 'true');
    expect(svg).toHaveAttribute('focusable', 'false');
  });
});

const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } });
