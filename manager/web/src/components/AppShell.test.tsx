import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router-dom';
import { afterEach, describe, expect, it, vi } from 'vitest';
import App from '../App';

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } });
}

class StubEventSource {
  static readonly CONNECTING = 0;
  static readonly OPEN = 1;
  static readonly CLOSED = 2;
  static instances: StubEventSource[] = [];
  readyState = StubEventSource.OPEN;
  onopen: ((event: Event) => void) | null = null;
  onerror: ((event: Event) => void) | null = null;
  onmessage: ((event: MessageEvent<string>) => void) | null = null;
  private listeners = new Map<string, Set<EventListener>>();

  constructor() {
    StubEventSource.instances.push(this);
  }

  addEventListener(type: string, listener: EventListener) {
    const set = this.listeners.get(type) ?? new Set<EventListener>();
    set.add(listener);
    this.listeners.set(type, set);
  }

  removeEventListener(type: string, listener: EventListener) {
    this.listeners.get(type)?.delete(listener);
  }

  emitOpen() {
    this.readyState = StubEventSource.OPEN;
    this.onopen?.(new Event('open'));
  }

  emitError(state = StubEventSource.CLOSED) {
    this.readyState = state;
    this.onerror?.(new Event('error'));
  }

  emitRaw(type: string, payload: Record<string, unknown>) {
    const event = new MessageEvent<string>(type, { data: JSON.stringify(payload) });
    for (const listener of this.listeners.get(type) ?? []) listener(event);
  }

  close() {
    this.readyState = StubEventSource.CLOSED;
  }
}

function defaultFetchMock(overviewOverrides: Record<string, unknown> = {}) {
  return vi.fn((url: string) => {
    if (url === '/healthz') {
      return Promise.resolve(jsonResponse({
        ok: true,
        status: 'ok',
        checks: { database: 'ok' },
      }));
    }
    if (url.startsWith('/api/v1/overview')) {
      return Promise.resolve(jsonResponse({
        manager_state: 'Running',
        opc_endpoint: 'opc.tcp://10.0.0.10:4840',
        unacknowledged_alarms: 0,
        ...overviewOverrides,
      }));
    }
    if (url.startsWith('/api/v1/commands') || url.startsWith('/api/v1/alarms')) {
      return Promise.resolve(jsonResponse({ items: [], total: 0, limit: 50, offset: 0 }));
    }
    if (url.startsWith('/api/v1/system')) {
      return Promise.resolve(jsonResponse({ certificate: { valid_now: true, days_remaining: 200 }, storage: {}, metrics: {} }));
    }
    return Promise.resolve(jsonResponse([]));
  });
}

afterEach(() => {
  StubEventSource.instances = [];
  vi.unstubAllGlobals();
});

describe('AppShell and 4-page routing', () => {
  it('renders 4-item navigation, degraded banner without raw /healthz path, clock drift warning, accessible nav buttons, and preserves query params on /commands redirect', async () => {
    vi.stubGlobal('EventSource', StubEventSource);
    const driftedServerTime = new Date(Date.now() + 90_000).toISOString();
    const fetchMock = vi.fn((url: string) => {
      if (url === '/healthz') {
        return Promise.resolve(jsonResponse({
          ok: false,
          status: 'unhealthy',
          checks: { database: 'ok', upstream_catalog: 'catalog sync error' },
        }, 503));
      }
      if (url.startsWith('/api/v1/overview')) {
        return Promise.resolve(jsonResponse({
          manager_state: 'Running',
          opc_endpoint: 'opc.tcp://10.0.0.10:4840',
          unacknowledged_alarms: 3,
          system_time: driftedServerTime,
        }));
      }
      if (url.startsWith('/api/v1/commands') || url.startsWith('/api/v1/alarms')) {
        return Promise.resolve(jsonResponse({ items: [], total: 0, limit: 50, offset: 0 }));
      }
      return Promise.resolve(jsonResponse([]));
    });
    vi.stubGlobal('fetch', fetchMock);

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={client}>
        <MemoryRouter initialEntries={['/commands?status=Waiting']}>
          <App />
        </MemoryRouter>
      </QueryClientProvider>,
    );

    // 4-item sidebar nav only
    const navLinks = screen.getByRole('navigation', { name: '主导航' }).querySelectorAll('a');
    expect(navLinks).toHaveLength(4);
    expect([...navLinks].map((el) => el.textContent?.replace(/\d+$/, ''))).toEqual([
      '网关与选源',
      '点位浏览',
      '告警与记录',
      '系统维护',
    ]);

    // Global degraded banner without raw (/healthz) path
    const bannerHeading = await screen.findByText('管理服务子系统健康检查异常');
    expect(bannerHeading).toBeInTheDocument();
    expect(bannerHeading.textContent).not.toContain('/healthz');
    expect(screen.getByText(/上级地址空间发布：catalog sync error/)).toBeInTheDocument();

    // Topbar copyable OPC UA endpoint and clock drift indicator
    expect(screen.getByText('opc.tcp://10.0.0.10:4840')).toBeInTheDocument();
    expect(screen.getByText(/时钟偏差 \d+s/)).toBeInTheDocument();

    // /commands?status=Waiting redirected preserving status=Waiting
    const commandsTab = await screen.findByRole('tab', { name: '命令记录' });
    expect(commandsTab).toHaveAttribute('aria-selected', 'true');
    expect(screen.getByLabelText('执行状态')).toHaveValue('Waiting');

    // Accessible sidebar collapse button & mobile menu button
    const user = userEvent.setup();
    const collapseBtn = screen.getByRole('button', { name: '收起导航' });
    expect(collapseBtn).toHaveAttribute('title', '收起导航');
    await user.click(collapseBtn);
    expect(screen.getByRole('button', { name: '展开导航' })).toHaveAttribute('title', '展开导航');

    const mobileBtn = screen.getByRole('button', { name: '打开导航' });
    expect(mobileBtn).toHaveAttribute('aria-expanded', 'false');
    await user.click(mobileBtn);
    const openMobileBtn = screen.getAllByRole('button', { name: '关闭导航' })[0];
    expect(openMobileBtn).toHaveAttribute('aria-expanded', 'true');
  });

  it('updates clock drift from SSE heartbeat and falls back to overview offset on SSE disconnect', async () => {
    vi.stubGlobal('EventSource', StubEventSource);
    const overviewSynced = new Date().toISOString();
    vi.stubGlobal('fetch', defaultFetchMock({ system_time: overviewSynced }));

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={client}>
        <MemoryRouter initialEntries={['/']}>
          <App />
        </MemoryRouter>
      </QueryClientProvider>,
    );

    await screen.findByText('opc.tcp://10.0.0.10:4840');
    expect(screen.queryByText(/时钟偏差/)).not.toBeInTheDocument();

    const sse = StubEventSource.instances[0];
    act(() => {
      sse.emitOpen();
      sse.emitRaw('heartbeat', {
        server_time: new Date(Date.now() + 120_000).toISOString(),
        last_lower_data_at: new Date().toISOString(),
      });
    });

    expect(await screen.findByText(/时钟偏差 12\ds/)).toBeInTheDocument();

    // When SSE disconnects, fall back to overview offset instead of staying stuck on stale SSE clock
    act(() => sse.emitError(StubEventSource.CLOSED));
    await waitFor(() => expect(screen.queryByText(/时钟偏差/)).not.toBeInTheDocument());
  });

  it.each(['/groups', '/sources', '/unknown-route'])('redirects legacy route %s to /', async (route) => {
    vi.stubGlobal('EventSource', StubEventSource);
    vi.stubGlobal('fetch', defaultFetchMock());

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={client}>
        <MemoryRouter initialEntries={[route]}>
          <App />
        </MemoryRouter>
      </QueryClientProvider>,
    );

    expect(await screen.findByRole('heading', { name: '网关与选源' })).toBeInTheDocument();
  });
});
