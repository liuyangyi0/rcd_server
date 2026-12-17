import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { render, screen } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import SettingsPage from './SettingsPage';

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } });
}

const baseSystem = {
  opc_endpoint: 'opc.tcp://10.0.0.10:4840',
  opc_listen: '0.0.0.0:4840',
  http_listen: '0.0.0.0:8080',
  http_allowed_hosts: [],
  development: false,
  started_at: '2026-08-25T00:00:00Z',
  data_directory: 'C:\\data',
  database_path: 'C:\\data\\manager.db',
  log_directory: 'C:\\data\\logs',
  command_timeout_ms: 5000,
  pending_timeout_ms: 30000,
  sampling_interval_ms: 250,
  publishing_interval_ms: 250,
  max_sources: 20,
  max_sessions: 10,
  certificate: {
    subject: 'CN=Test',
    serial_number: '123456',
    sha256: 'AABBCC',
    not_before: '2026-01-01T00:00:00Z',
    not_after: '2027-01-01T00:00:00Z',
    days_remaining: 300,
    valid_now: true,
    expiry_warning: false,
    application_uris: ['urn:RcdManager:rcd_manager'],
  },
  storage: {
    data_directory_bytes: 1024,
    database_bytes: 512,
    log_bytes: 256,
    disk_free_bytes: 10240,
    audit_retention_days: 90,
    max_audit_rows: 100000,
  },
  metrics: {
    goroutines: 10,
    allocated_bytes: 2048,
    heap_objects: 100,
    refresh_queue_depth: 0,
    dirty_catalogs: 0,
    dirty_commands: 0,
    dirty_audits: 0,
    dirty_status_events: 0,
    dirty_status_alarms: 0,
    event_subscribers: 1,
    dropped_event_notifications: 0,
  },
};

afterEach(() => vi.unstubAllGlobals());

describe('SettingsPage streamlined maintenance console', () => {
  it('renders 2 clean cards, /healthz 6 checks, and omits import, operator, red security banner, and session table', async () => {
    const fetchMock = vi.fn((url: string) => {
      if (url === '/healthz') {
        return Promise.resolve(jsonResponse({
          ok: false,
          status: 'unhealthy',
          checks: {
            database: 'ok',
            catalog_persistence: 'ok',
            upstream_catalog: 'reconcile timeout',
            command_persistence: 'ok',
            management_audit_persistence: 'ok',
            status_history_persistence: 'ok',
          },
        }, 503));
      }
      if (url.startsWith('/api/v1/overview')) return Promise.resolve(jsonResponse({ manager_state: 'Running', version: 'v2.1.0', git_sha: 'abcdef123456', started_at: '2026-08-25T00:00:00Z', system_time: '2026-08-25T01:00:00Z' }));
      if (url.startsWith('/api/v1/system')) return Promise.resolve(jsonResponse(baseSystem));
      return Promise.resolve(jsonResponse({}));
    });
    vi.stubGlobal('fetch', fetchMock);

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={client}>
        <SettingsPage />
      </QueryClientProvider>,
    );

    expect(await screen.findByText('服务与系统健康')).toBeInTheDocument();
    expect(screen.getByText('配置导出与诊断包')).toBeInTheDocument();
    expect(screen.getByRole('link', { name: '导出配置 JSON' })).toHaveAttribute('href', '/api/v1/configuration');
    expect(screen.getByRole('link', { name: '下载诊断包' })).toHaveAttribute('href', '/api/v1/diagnostics');

    // /healthz 6 subsystem checks: concise badge + detail text below, without raw (/healthz) heading
    expect(screen.getByRole('heading', { name: '系统健康检查' })).toBeInTheDocument();
    expect(screen.queryByText(/（\/healthz）/)).not.toBeInTheDocument();
    expect(screen.getByText('本地数据库 (SQLite)')).toBeInTheDocument();
    expect(screen.getByText('上级地址空间发布')).toBeInTheDocument();
    const detail = screen.getByText('reconcile timeout');
    expect(detail).toHaveClass('health-check-detail');
    expect(screen.getByText('异常')).toBeInTheDocument();

    // Valid certificate summarized in one green line
    expect(screen.getByText(/有效 · 剩余 300 天/)).toBeInTheDocument();

    // Advanced details collapsed by default, containing serial number & metrics link
    expect(screen.getByText('高级诊断参数（研发排障）')).toBeInTheDocument();
    expect(screen.getByText('123456')).toBeInTheDocument();

    // Removed sections are completely gone
    expect(screen.queryByText('操作者标识')).not.toBeInTheDocument();
    expect(screen.queryByText(/选择配置并预检/)).not.toBeInTheDocument();
    expect(screen.queryByText(/安全边界/)).not.toBeInTheDocument();
    expect(screen.queryByText('在线上级 Session')).not.toBeInTheDocument();
  });

  it('shows clear red notice for certificate read errors and expired certificates', async () => {
    const expiredSystem = {
      ...baseSystem,
      certificate: {
        ...baseSystem.certificate,
        days_remaining: -5,
        valid_now: false,
        expiry_warning: true,
      },
    };
    const fetchMock = vi.fn((url: string) => {
      if (url === '/healthz') return Promise.resolve(jsonResponse({ ok: true, status: 'ok', checks: { database: 'ok' } }));
      if (url.startsWith('/api/v1/overview')) return Promise.resolve(jsonResponse({ manager_state: 'Running', version: 'v2.1.0' }));
      if (url.startsWith('/api/v1/system')) return Promise.resolve(jsonResponse(expiredSystem));
      return Promise.resolve(jsonResponse({}));
    });
    vi.stubGlobal('fetch', fetchMock);

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={client}>
        <SettingsPage />
      </QueryClientProvider>,
    );

    const expiredNotice = await screen.findByText(/证书已过期或尚未生效/);
    expect(expiredNotice.closest('.inline-notice')).toHaveClass('notice-error');
    expect(screen.queryByText(/天后到期/)).not.toBeInTheDocument();
  });

  it('renders certificate.error, expiry_warning, and wraps long health check error details separately from badge', async () => {
    const longError = 'sqlite3_disk_io_error_'.repeat(12);
    const errorSystem = {
      ...baseSystem,
      certificate: { ...baseSystem.certificate, error: 'permission denied reading cert.der' },
    };
    let useWarning = false;
    const fetchMock = vi.fn((url: string) => {
      if (url === '/healthz') {
        return Promise.resolve(jsonResponse({ ok: false, status: 'unhealthy', checks: { database: longError } }, 503));
      }
      if (url.startsWith('/api/v1/overview')) return Promise.resolve(jsonResponse({ manager_state: 'Running', version: 'v2.1.0' }));
      if (url.startsWith('/api/v1/system')) {
        return Promise.resolve(jsonResponse(
          useWarning
            ? { ...baseSystem, certificate: { ...baseSystem.certificate, days_remaining: 14, valid_now: true, expiry_warning: true } }
            : errorSystem,
        ));
      }
      return Promise.resolve(jsonResponse({}));
    });
    vi.stubGlobal('fetch', fetchMock);

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const view = render(
      <QueryClientProvider client={client}>
        <SettingsPage />
      </QueryClientProvider>,
    );

    const errNotice = await screen.findByText(/无法读取服务证书：permission denied reading cert\.der/);
    expect(errNotice.closest('.inline-notice')).toHaveClass('notice-error');
    const detail = screen.getByText(longError);
    expect(detail).toHaveClass('health-check-detail');
    expect(screen.getByText('异常').closest('.status-badge')).not.toHaveTextContent(longError);

    // Switch to expiry_warning
    useWarning = true;
    view.unmount();
    const client2 = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={client2}>
        <SettingsPage />
      </QueryClientProvider>,
    );
    const warnNotice = await screen.findByText(/证书将在 14 天后到期/);
    expect(warnNotice.closest('.inline-notice')).toHaveClass('notice-warning');
  });
});
