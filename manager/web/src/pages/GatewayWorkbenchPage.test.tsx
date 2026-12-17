import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router-dom';
import { afterEach, describe, expect, it, vi } from 'vitest';
import GatewayWorkbenchPage from './GatewayWorkbenchPage';

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } });
}

afterEach(() => vi.unstubAllGlobals());

describe('GatewayWorkbenchPage', () => {
  it('separates disabled sources from abnormal, surfaces degraded badPoints in Attention Panel, and enables 设置默认源 even with 0 sessions', async () => {
    const fetchMock = vi.fn((url: string) => {
      if (url === '/healthz') {
        return Promise.resolve(jsonResponse({
          ok: true,
          status: 'ok',
          checks: { database: 'ok', upstream_catalog: 'ok' },
        }));
      }
      if (url.startsWith('/api/v1/overview')) {
        return Promise.resolve(jsonResponse({
          manager_state: 'Running',
          opc_endpoint: 'opc.tcp://10.0.0.10:4840',
          group_count: 1,
          source_count: 3,
          connected_sources: 2,
          point_count: 30,
          good_points: 25,
          bad_points: 5,
          pending_commands: 0,
          catalog_conflicts: 0,
          session_count: 0,
          subscription_count: 0,
          open_alarms: 1,
          unacknowledged_alarms: 1,
          started_at: '2026-08-25T00:00:00Z',
          system_time: '2026-08-25T01:00:00Z',
          last_lower_data_at: '2026-08-25T00:59:55Z',
        }));
      }
      if (url.startsWith('/api/v1/groups')) {
        return Promise.resolve(jsonResponse({
          items: [{
            id: 'fire',
            name: '一号机消防',
            default_source_id: 'rcd-1',
            revision: 3,
            member_source_ids: ['rcd-1', 'rcd-2', 'rcd-disabled'],
            source_count: 3,
            good_points: 25,
            bad_points: 5,
            total_points: 30,
            pending_commands: 0,
            status: 'Degraded',
          }],
        }));
      }
      if (url.startsWith('/api/v1/sources')) {
        return Promise.resolve(jsonResponse({
          items: [
            {
              id: 'rcd-1',
              name: '主采集网关',
              group_id: 'fire',
              endpoint: 'opc.tcp://10.10.1.21:4840/',
              security_policy: 'None',
              security_mode: 'None',
              enabled: true,
              connection_state: 'Connected',
              session_state: 'Active',
              subscription_state: 'Active',
              catalog_state: 'Ready',
              good_points: 25,
              bad_points: 5,
              total_points: 30,
              variable_count: 30,
              method_count: 1,
              last_probe_latency_ms: 12,
              reconnect_count: 1,
              revision: 2,
            },
            {
              id: 'rcd-2',
              name: '备采集网关',
              group_id: 'fire',
              endpoint: 'opc.tcp://10.10.1.22:4840/',
              security_policy: 'Basic256Sha256',
              security_mode: 'SignAndEncrypt',
              username: 'ops',
              has_password: true,
              enabled: true,
              connection_state: 'Connected',
              session_state: 'Active',
              subscription_state: 'Active',
              catalog_state: 'Ready',
              good_points: 30,
              bad_points: 0,
              total_points: 30,
              variable_count: 30,
              method_count: 1,
              reconnect_count: 0,
              revision: 1,
            },
            {
              id: 'rcd-disabled',
              name: '停用测试源',
              group_id: 'fire',
              endpoint: 'opc.tcp://10.10.1.99:4840/',
              security_policy: 'None',
              security_mode: 'None',
              enabled: false,
              connection_state: 'Disconnected',
              session_state: 'Inactive',
              subscription_state: 'Inactive',
              catalog_state: 'Discovering',
              good_points: 0,
              bad_points: 0,
              total_points: 0,
              revision: 1,
            },
          ],
        }));
      }
      if (url.startsWith('/api/v1/sessions')) return Promise.resolve(jsonResponse({ items: [] }));
      if (url.startsWith('/api/v1/alarms')) {
        return Promise.resolve(jsonResponse({
          items: [{
            id: 7,
            source_id: 'rcd-1',
            kind: 'source.point_quality',
            severity: 'Warning',
            state: 'Open',
            message: '下级点位质量异常（5/30 个点位异常）',
            occurrences: 1,
            opened_at: '2026-08-25T00:50:00Z',
            updated_at: '2026-08-25T00:55:00Z',
            revision: 1,
          }],
          total: 1,
          limit: 50,
          offset: 0,
        }));
      }
      if (url.startsWith('/api/v1/system')) {
        return Promise.resolve(jsonResponse({
          opc_endpoint: 'opc.tcp://10.0.0.10:4840',
          http_listen: '0.0.0.0:8080',
          certificate: { valid_now: true, days_remaining: 200, expiry_warning: false, not_after: '2027-01-01T00:00:00Z' },
          storage: { disk_free_bytes: 10000 },
          metrics: {},
        }));
      }
      return Promise.resolve(jsonResponse({}));
    });
    vi.stubGlobal('fetch', fetchMock);

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={client}>
        <MemoryRouter>
          <GatewayWorkbenchPage />
        </MemoryRouter>
      </QueryClientProvider>,
    );

    // Group & member sources render directly without drawer
    expect(await screen.findByText('一号机消防')).toBeInTheDocument();
    expect(screen.getAllByText('主采集网关').length).toBeGreaterThan(0);
    expect(screen.getByText('备采集网关')).toBeInTheDocument();
    expect(screen.getByText('停用测试源')).toBeInTheDocument();
    expect(screen.getByText('已停用')).toBeInTheDocument();

    // Disabled source is NOT shown as an issue in Attention Panel; degraded badPoints source IS shown
    expect(screen.getByText('点位质量降级 · 主采集网关')).toBeInTheDocument();
    expect(screen.queryByText(/停用测试源.*异常/)).not.toBeInTheDocument();

    // Bad points count links directly to /points?group=fire&view=source&source=rcd-1&quality=bad
    const badPointLinks = screen.getAllByRole('link', { name: '异常 5' });
    expect(badPointLinks.some((el) => el.getAttribute('href') === '/points?group=fire&view=source&source=rcd-1&quality=bad')).toBe(true);

    // 设置默认源 is enabled even when 0 sessions are online
    const switchBtn = screen.getByRole('button', { name: '设置默认源' });
    expect(switchBtn).toBeEnabled();

    // Clicking 设置默认源 opens the streamlined switch dialog
    const user = userEvent.setup();
    await user.click(switchBtn);
    expect(await screen.findByRole('dialog')).toHaveTextContent('设置逻辑组默认数据源');
  });

  it('shows attached/detached upstream sessions and deviating route badges with quick session switch', async () => {
    const fetchMock = vi.fn((url: string) => {
      if (url === '/healthz') return Promise.resolve(jsonResponse({ ok: true, status: 'ok', checks: { database: 'ok' } }));
      if (url.startsWith('/api/v1/overview')) return Promise.resolve(jsonResponse({ manager_state: 'Running', group_count: 1, source_count: 2, connected_sources: 2, session_count: 1 }));
      if (url.startsWith('/api/v1/groups')) {
        return Promise.resolve(jsonResponse([{
          id: 'fire', name: '消防组', default_source_id: 'rcd-1', revision: 2, status: 'Healthy',
        }]));
      }
      if (url.startsWith('/api/v1/sources')) {
        return Promise.resolve(jsonResponse([
          { id: 'rcd-1', name: '主源', group_id: 'fire', endpoint: 'opc.tcp://10.0.0.1:4840/', enabled: true, connection_state: 'Connected', session_state: 'Active', subscription_state: 'Active', catalog_state: 'Ready', revision: 1 },
          { id: 'rcd-2', name: '备源', group_id: 'fire', endpoint: 'opc.tcp://10.0.0.2:4840/', enabled: true, connection_state: 'Connected', session_state: 'Active', subscription_state: 'Active', catalog_state: 'Ready', revision: 1 },
        ]));
      }
      if (url.startsWith('/api/v1/sessions')) {
        return Promise.resolve(jsonResponse([{
          id: 'sess-detached-1',
          client_name: '中控 SCADA-A',
          remote_address: '10.10.2.50:55123',
          attached: false,
          subscription_count: 2,
          monitored_item_count: 64,
          routes: { fire: { group_id: 'fire', source_id: 'rcd-2', revision: 5 } },
        }]));
      }
      if (url.startsWith('/api/v1/alarms')) return Promise.resolve(jsonResponse({ items: [], total: 0, limit: 50, offset: 0 }));
      if (url.startsWith('/api/v1/system')) return Promise.resolve(jsonResponse({ certificate: { valid_now: true, days_remaining: 200 }, storage: {}, metrics: {} }));
      return Promise.resolve(jsonResponse({}));
    });
    vi.stubGlobal('fetch', fetchMock);

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={client}>
        <MemoryRouter>
          <GatewayWorkbenchPage />
        </MemoryRouter>
      </QueryClientProvider>,
    );

    expect(await screen.findByText('中控 SCADA-A')).toBeInTheDocument();
    expect(screen.getByText('已断开（会话保留）')).toBeInTheDocument();
    expect(screen.getByText('偏离默认源')).toBeInTheDocument();
    expect(screen.getByText('64 监控项')).toBeInTheDocument();

    const user = userEvent.setup();
    await user.click(screen.getByRole('button', { name: '切源' }));
    await waitFor(() => {
      const dialog = screen.getByRole('dialog');
      expect(dialog).toHaveTextContent('目标上级 Session');
    });
  });

  it('keeps 设置默认源 enabled when all sources conflict if defaultSourceId is set, avoids 点表点表冲突, and counts empty-string session as deviating', async () => {
    const fetchMock = vi.fn((url: string) => {
      if (url === '/healthz') return Promise.resolve(jsonResponse({ ok: true, status: 'ok', checks: { database: 'ok' } }));
      if (url.startsWith('/api/v1/overview')) return Promise.resolve(jsonResponse({ manager_state: 'Running', group_count: 1, source_count: 1, connected_sources: 1, session_count: 1 }));
      if (url.startsWith('/api/v1/groups')) {
        return Promise.resolve(jsonResponse([{
          id: 'fire', name: '消防组', default_source_id: 'rcd-1', revision: 2, status: 'Healthy',
        }]));
      }
      if (url.startsWith('/api/v1/sources')) {
        return Promise.resolve(jsonResponse([{
          id: 'rcd-1', name: '冲突源', group_id: 'fire', endpoint: 'opc.tcp://10.0.0.1:4840/',
          security_policy: 'None', security_mode: 'None', enabled: true,
          connection_state: 'Connected', session_state: 'Active', subscription_state: 'Active',
          catalog_state: 'CatalogConflict', selectable: false,
          status_code_counts: { '0x80310000': 3 },
          revision: 1,
        }]));
      }
      if (url.startsWith('/api/v1/sessions')) {
        return Promise.resolve(jsonResponse([{
          id: 'sess-empty',
          client_name: '未选源客户端',
          remote_address: '10.10.2.51:1234',
          attached: true,
          subscription_count: 1,
          monitored_item_count: 0,
          routes: { fire: { group_id: 'fire', source_id: '', revision: 2 } },
        }]));
      }
      if (url.startsWith('/api/v1/alarms')) return Promise.resolve(jsonResponse({ items: [], total: 0, limit: 50, offset: 0 }));
      if (url.startsWith('/api/v1/system')) return Promise.resolve(jsonResponse({ certificate: { valid_now: true, days_remaining: 200 }, storage: {}, metrics: {} }));
      return Promise.resolve(jsonResponse({}));
    });
    vi.stubGlobal('fetch', fetchMock);

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const { container } = render(
      <QueryClientProvider client={client}>
        <MemoryRouter>
          <GatewayWorkbenchPage />
        </MemoryRouter>
      </QueryClientProvider>,
    );

    expect(await screen.findByText('未选源客户端')).toBeInTheDocument();
    expect(screen.getByText('连接正常')).toBeInTheDocument();
    expect(screen.getByText('偏离默认源')).toBeInTheDocument();
    expect(screen.getByText('不加密 · 匿名')).toBeInTheDocument();
    // No duplicated 点表点表冲突
    expect(screen.getAllByText('点表冲突').length).toBeGreaterThan(0);
    expect(screen.queryByText(/点表点表冲突/)).not.toBeInTheDocument();
    // Group card gets bad class when all enabled sources are bad
    expect(container.querySelector('.group-card-bad')).not.toBeNull();
    // Hex status code tooltip resolves to Chinese label
    expect(screen.getByTitle(/通信中断（BadNoCommunication · 0x80310000）：3 点/)).toBeInTheDocument();

    // 设置默认源 stays enabled so operator can clear defaultSourceId
    const switchBtn = screen.getByRole('button', { name: '设置默认源' });
    expect(switchBtn).toBeEnabled();
    const user = userEvent.setup();
    await user.click(switchBtn);
    const dialog = await screen.findByRole('dialog');
    expect(dialog).toHaveTextContent('未设置默认源');
  });

  it('does not wipe groups on /sessions error and does not display green 运行正常 when core API fails', async () => {
    const fetchMock = vi.fn((url: string) => {
      if (url === '/healthz') return Promise.resolve(jsonResponse({ ok: true, status: 'ok', checks: { database: 'ok' } }));
      if (url.startsWith('/api/v1/overview')) return Promise.resolve(jsonResponse({ error: { code: 'internal_error', message: 'boom' } }, 500));
      if (url.startsWith('/api/v1/groups')) {
        return Promise.resolve(jsonResponse([{
          id: 'fire', name: '消防组', default_source_id: '', revision: 1, status: 'Healthy',
        }]));
      }
      if (url.startsWith('/api/v1/sources')) return Promise.resolve(jsonResponse([]));
      if (url.startsWith('/api/v1/sessions')) return Promise.resolve(jsonResponse({ error: { code: 'internal_error', message: 'sessions failed' } }, 500));
      if (url.startsWith('/api/v1/alarms')) return Promise.resolve(jsonResponse({ items: [], total: 0, limit: 50, offset: 0 }));
      if (url.startsWith('/api/v1/system')) return Promise.resolve(jsonResponse({ certificate: { valid_now: true, days_remaining: 200 }, storage: {}, metrics: {} }));
      return Promise.resolve(jsonResponse({}));
    });
    vi.stubGlobal('fetch', fetchMock);

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={client}>
        <MemoryRouter>
          <GatewayWorkbenchPage />
        </MemoryRouter>
      </QueryClientProvider>,
    );

    expect(await screen.findByText('消防组')).toBeInTheDocument();
    expect(screen.getByText('未配置')).toBeInTheDocument();
    expect(screen.queryByText('所有已启用采集源链路、点位质量、服务证书及子系统检查均无待处理事项。')).not.toBeInTheDocument();
  });
});
