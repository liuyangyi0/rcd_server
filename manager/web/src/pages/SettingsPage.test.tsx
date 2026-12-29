import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter, useLocation } from 'react-router-dom';
import { afterEach, expect, it, vi } from 'vitest';
import { normalizeSystemInfo } from '../api/normalizers';
import type { UaSession } from '../api/types';
import SettingsPage from './SettingsPage';

const state = vi.hoisted(() => ({
  metrics: {} as Record<string, number>,
  certificate: undefined as Record<string, unknown> | undefined,
  sessions: [] as UaSession[],
}));
vi.mock('../api/queries', () => ({
  useOverview: () => ({ data: {} }),
  useGroups: () => ({ data: [] }),
  useSessions: () => ({ data: state.sessions }),
  useSystemInfo: () => ({ data: normalizeSystemInfo({ metrics: state.metrics, certificate: state.certificate }) }),
}));
vi.mock('../features/operations/SoftwareVersions', () => ({ SoftwareVersions: () => <div>软件版本组件</div> }));
vi.mock('../features/operations/FleetStatus', () => ({ FleetStatus: () => <div>集群状态组件</div> }));

afterEach(() => {
  state.metrics = {};
  state.certificate = undefined;
  state.sessions = [];
});

function LocationProbe() {
  const location = useLocation();
  return <output data-testid="settings-location">{location.search}</output>;
}

it('keeps missing historical counters distinct from a zero count, pending work and SSE drops', () => {
  const client = new QueryClient();
  const page = () => <QueryClientProvider client={client}><MemoryRouter><SettingsPage /></MemoryRouter></QueryClientProvider>;
  state.certificate = undefined;
  state.metrics = { dirty_audits: 5, dropped_event_notifications: 3 };
  const view = render(page());
  expect(screen.queryByRole('alert')).toBeNull();
  expect(screen.getByText('未提供 / 未提供')).toBeVisible();
  state.metrics = { audit_backlog_bytes: 1024, status_event_backlog_bytes: 0, dropped_audits: 0, dropped_status_events: 2 };
  view.rerender(page());
  expect(screen.getByText('1.0 KiB / 0 B')).toBeVisible();
  expect(screen.getByRole('alert')).toHaveTextContent('管理审计 0 条，来源事件 2 条');
  state.metrics = { dropped_audits: 1 };
  view.rerender(page());
  expect(screen.getByRole('alert')).toHaveTextContent('管理审计 1 条，来源事件 未提供');
  state.metrics = { dropped_audits: 0, dropped_status_events: 0 };
  view.rerender(page());
  expect(screen.queryByRole('alert')).toBeNull();
  client.clear();
});

it('colors expired or errored certificates red instead of green', () => {
  const client = new QueryClient();
  const page = () => <QueryClientProvider client={client}><MemoryRouter><SettingsPage /></MemoryRouter></QueryClientProvider>;
  state.metrics = {};
  state.certificate = { subject: 'CN=Test', valid_now: false, days_remaining: 0, expiry_warning: false, not_after: '2026-01-01T00:00:00Z' };
  const view = render(page());
  const expiredDays = screen.getByText('剩余天数').nextElementSibling!;
  expect(expiredDays).toHaveClass('text-bad');
  expect(expiredDays).not.toHaveClass('text-good');

  state.certificate = { error: 'certificate unreadable', valid_now: false, days_remaining: 0, expiry_warning: false };
  view.rerender(page());
  expect(screen.getByText('剩余天数').nextElementSibling!).toHaveClass('text-bad');

  state.certificate = { subject: 'CN=Test', valid_now: true, days_remaining: 15, expiry_warning: true, not_after: '2027-01-01T00:00:00Z' };
  view.rerender(page());
  expect(screen.getByText('剩余天数').nextElementSibling!).toHaveClass('text-warning');

  state.certificate = { subject: 'CN=Test', valid_now: true, days_remaining: 180, expiry_warning: false, not_after: '2027-06-01T00:00:00Z' };
  view.rerender(page());
  expect(screen.getByText('剩余天数').nextElementSibling!).toHaveClass('text-good');
  state.certificate = undefined;
  client.clear();
});

it('organizes settings into 3 URL-synced tabs and renders session copy actions', async () => {
  state.sessions = [{
    id: 'ns=1;s=session-abcdef123456',
    clientName: 'UpperClient',
    remoteAddress: '192.168.10.20:51234',
    connectedAt: '2026-10-01T08:00:00Z',
    lastSeenAt: '2026-10-01T08:05:00Z',
    selectionRevision: 1,
    selectedSources: {},
    routeRevisions: {},
  }];
  const client = new QueryClient();
  const user = userEvent.setup();
  render(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={['/settings']}>
        <LocationProbe />
        <SettingsPage />
      </MemoryRouter>
    </QueryClientProvider>,
  );

  expect(screen.getByRole('tab', { name: '运行与会话' })).toHaveAttribute('aria-selected', 'true');
  expect(screen.getByRole('button', { name: '复制 Session ID' })).toBeInTheDocument();
  expect(screen.queryByText('安全边界（保持当前配置）')).not.toBeInTheDocument();

  await user.click(screen.getByRole('tab', { name: '安全与配置' }));
  expect(screen.getByRole('tab', { name: '安全与配置' })).toHaveAttribute('aria-selected', 'true');
  expect(screen.getByTestId('settings-location')).toHaveTextContent('?tab=security');
  expect(screen.getByText('安全边界（保持当前配置）')).toBeInTheDocument();
  expect(screen.getByRole('button', { name: '导出配置 JSON' })).toBeInTheDocument();

  await user.click(screen.getByRole('tab', { name: '版本与集群' }));
  expect(screen.getByRole('tab', { name: '版本与集群' })).toHaveAttribute('aria-selected', 'true');
  expect(screen.getByTestId('settings-location')).toHaveTextContent('?tab=diagnostics');
  expect(screen.getByText('软件版本组件')).toBeInTheDocument();
  expect(screen.getByText('集群状态组件')).toBeInTheDocument();
  expect(screen.getByRole('button', { name: '下载诊断包' })).toBeInTheDocument();
  expect(screen.getByRole('link', { name: '打开 Prometheus 指标' })).toHaveAttribute('href', '/metrics');

  await user.click(screen.getByRole('tab', { name: '运行与会话' }));
  expect(screen.getByTestId('settings-location').textContent).toBe('');
  client.clear();
});

it('honors direct ?tab=security and ?tab=diagnostics deep links', () => {
  const client = new QueryClient();
  render(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={['/settings?tab=security']}>
        <SettingsPage />
      </MemoryRouter>
    </QueryClientProvider>,
  );
  expect(screen.getByRole('tab', { name: '安全与配置' })).toHaveAttribute('aria-selected', 'true');
  expect(screen.getByText('登录认证与操作者标识')).toBeInTheDocument();
  client.clear();
});

it('shows neutral unprovided certificate state in the pulse strip without false bad tone when metadata is absent', () => {
  const client = new QueryClient();
  state.certificate = undefined;
  state.metrics = {};
  render(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={['/settings']}>
        <SettingsPage />
      </MemoryRouter>
    </QueryClientProvider>,
  );
  const certPulseCell = screen.getByText('证书状态').closest('.settings-pulse-cell');
  expect(certPulseCell).toHaveTextContent('未提供');
  expect(certPulseCell).not.toHaveAttribute('data-tone', 'bad');
  expect(certPulseCell).not.toHaveAttribute('data-tone', 'warning');
  client.clear();
});
