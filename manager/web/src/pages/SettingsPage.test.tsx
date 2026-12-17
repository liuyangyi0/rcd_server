import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { render, screen } from '@testing-library/react';
import { MemoryRouter } from 'react-router-dom';
import { expect, it, vi } from 'vitest';
import { normalizeSystemInfo } from '../api/normalizers';
import SettingsPage from './SettingsPage';

const state = vi.hoisted(() => ({ metrics: {} as Record<string, number> }));
vi.mock('../api/queries', () => ({
  useOverview: () => ({ data: {} }),
  useGroups: () => ({ data: [] }),
  useSessions: () => ({ data: [] }),
  useSystemInfo: () => ({ data: normalizeSystemInfo({ metrics: state.metrics }) }),
}));
vi.mock('../features/operations/SoftwareVersions', () => ({ SoftwareVersions: () => null }));
vi.mock('../features/operations/FleetStatus', () => ({ FleetStatus: () => null }));

it('keeps missing historical counters distinct from a zero count, pending work and SSE drops', () => {
  const client = new QueryClient();
  const page = () => <QueryClientProvider client={client}><MemoryRouter><SettingsPage /></MemoryRouter></QueryClientProvider>;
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
