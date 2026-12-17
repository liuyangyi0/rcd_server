import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router-dom';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { Pagination } from '../components/Pagination';
import OperationsPage, { formatAuditSummary } from './OperationsPage';

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } });
}

afterEach(() => vi.unstubAllGlobals());

describe('OperationsPage 4-tab console', () => {
  it('defaults alarms to Open, removes silence button, resolves group from source, and bases 一键全部确认 on overview.unacknowledgedAlarms', async () => {
    let ackedAll = false;
    const fetchMock = vi.fn((url: string, init?: RequestInit) => {
      if (url.startsWith('/api/v1/overview')) return Promise.resolve(jsonResponse({ manager_state: 'Running', unacknowledged_alarms: ackedAll ? 0 : 2 }));
      if (url.startsWith('/api/v1/groups')) return Promise.resolve(jsonResponse([{ id: 'fire', name: '一号机消防', revision: 1 }]));
      if (url.startsWith('/api/v1/sources')) return Promise.resolve(jsonResponse([{ id: 'rcd-1', name: '主网关', group_id: 'fire', revision: 1 }]));
      if (url === '/api/v1/alarms/acknowledge-all' && init?.method === 'POST') {
        ackedAll = true;
        return Promise.resolve(jsonResponse({ acknowledged_count: 2 }));
      }
      if (url.startsWith('/api/v1/alarms')) {
        return Promise.resolve(jsonResponse({
          items: [
            {
              id: 1,
              source_id: 'rcd-1',
              kind: 'source.point_quality',
              severity: 'Warning',
              state: 'Open',
              message: '下级点位质量异常（3/30 个点位异常）',
              occurrences: 2,
              acknowledged_at: ackedAll ? '2026-08-25T01:10:00Z' : undefined,
              acknowledged_by: ackedAll ? 'web@10.0.0.5' : undefined,
              opened_at: '2026-08-25T01:00:00Z',
              updated_at: '2026-08-25T01:05:00Z',
              revision: 1,
            },
          ],
          total: 1,
          limit: 50,
          offset: 0,
        }));
      }
      return Promise.resolve(jsonResponse({ items: [], total: 0, limit: 50, offset: 0 }));
    });
    vi.stubGlobal('fetch', fetchMock);

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={client}>
        <MemoryRouter initialEntries={['/operations']}>
          <OperationsPage />
        </MemoryRouter>
      </QueryClientProvider>,
    );

    expect(screen.getByLabelText('状态')).toHaveValue('Open');
    expect(await screen.findByText('点位质量异常')).toBeInTheDocument();
    expect(await screen.findByText('分组：一号机消防')).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: /静默/ })).not.toBeInTheDocument();

    const user = userEvent.setup();
    const ackAllBtn = screen.getByRole('button', { name: '一键全部确认' });
    await waitFor(() => expect(ackAllBtn).toBeEnabled());
    await user.click(ackAllBtn);

    expect(await screen.findByText('已一次性确认 2 条未恢复告警')).toBeInTheDocument();
    await waitFor(() => expect(screen.getByText(/web@10\.0\.0\.5/)).toBeInTheDocument());
    await waitFor(() => expect(screen.getByRole('button', { name: '一键全部确认' })).toBeDisabled());
  });

  it('sends If-Match on single-row ack, handles 409 refresh, and labels global ack clearly when filters are active', async () => {
    let alarmCalls = 0;
    const fetchMock = vi.fn((url: string, init?: RequestInit) => {
      if (url.startsWith('/api/v1/overview')) return Promise.resolve(jsonResponse({ manager_state: 'Running', unacknowledged_alarms: 1 }));
      if (url.startsWith('/api/v1/groups') || url.startsWith('/api/v1/sources')) return Promise.resolve(jsonResponse([]));
      if (url === '/api/v1/alarms/9/acknowledgement' && init?.method === 'PUT') {
        return Promise.resolve(jsonResponse({ error: { code: 'revision_conflict', message: 'revision conflict' } }, 409));
      }
      if (url.startsWith('/api/v1/alarms')) {
        alarmCalls += 1;
        return Promise.resolve(jsonResponse({
          items: [{
            id: 9,
            source_id: 'rcd-1',
            kind: 'source.connection',
            severity: 'Critical',
            state: 'Open',
            message: '断连',
            occurrences: 1,
            opened_at: '2026-08-25T01:00:00Z',
            updated_at: '2026-08-25T01:05:00Z',
            revision: 3,
          }],
          total: 1,
          limit: 50,
          offset: 0,
        }));
      }
      return Promise.resolve(jsonResponse({ items: [], total: 0, limit: 50, offset: 0 }));
    });
    vi.stubGlobal('fetch', fetchMock);

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={client}>
        <MemoryRouter initialEntries={['/operations?tab=alarms&state=all']}>
          <OperationsPage />
        </MemoryRouter>
      </QueryClientProvider>,
    );

    // Filter active: button clarifies it acknowledges all alarms system-wide
    expect(await screen.findByRole('button', { name: '一键全部确认（全系统）' })).toBeEnabled();

    const user = userEvent.setup();
    await user.click(screen.getByRole('button', { name: '确认' }));
    expect(await screen.findByRole('alert')).toHaveTextContent('版本冲突');

    const putCall = fetchMock.mock.calls.find(([u, i]) => u === '/api/v1/alarms/9/acknowledgement' && (i as RequestInit)?.method === 'PUT');
    expect(putCall).toBeDefined();
    expect((putCall?.[1] as RequestInit).headers).toMatchObject({ 'If-Match': '"3"' });
    await waitFor(() => expect(alarmCalls).toBeGreaterThanOrEqual(2));
  });

  it('renders commands tab with payload, response, clientName, Chinese operation labels, and Waiting live counter', async () => {
    const fetchMock = vi.fn((url: string) => {
      if (url.startsWith('/api/v1/groups')) return Promise.resolve(jsonResponse([{ id: 'fire', name: '消防', revision: 1 }]));
      if (url.startsWith('/api/v1/sources')) return Promise.resolve(jsonResponse([{ id: 'rcd-1', name: '主网关', group_id: 'fire', revision: 1 }]));
      if (url.startsWith('/api/v1/commands')) {
        return Promise.resolve(jsonResponse({
          items: [
            {
              id: 'cmd-101',
              group_id: 'fire',
              source_id: 'rcd-1',
              port: 'COM1',
              kind: 'Write',
              state: 'Waiting',
              status_code: 0x80b20000,
              payload_preview: 'AA5501',
              client_name: '中控 SCADA',
              remote_address: '10.0.1.9',
              started_at: new Date(Date.now() - 4000).toISOString(),
            },
            {
              id: 'cmd-100',
              group_id: 'fire',
              source_id: 'rcd-1',
              port: 'COM2',
              kind: 'Call',
              state: 'Received',
              status_code: 0,
              payload_preview: 'BB01',
              response: 'OK',
              started_at: '2026-08-25T01:00:00.000Z',
              finished_at: '2026-08-25T01:00:00.120Z',
            },
          ],
          total: 2,
          limit: 50,
          offset: 0,
        }));
      }
      return Promise.resolve(jsonResponse({ items: [], total: 0, limit: 50, offset: 0 }));
    });
    vi.stubGlobal('fetch', fetchMock);

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={client}>
        <MemoryRouter initialEntries={['/operations?tab=commands']}>
          <OperationsPage />
        </MemoryRouter>
      </QueryClientProvider>,
    );

    expect(await screen.findByText('写点下发')).toBeInTheDocument();
    expect(screen.getByText('方法调用')).toBeInTheDocument();
    expect(screen.getByText('中控 SCADA')).toBeInTheDocument();
    expect(screen.getByText('请求：AA5501')).toBeInTheDocument();
    expect(screen.getByText('返回：OK')).toBeInTheDocument();
    expect(screen.getByText(/已等待 \d+s/)).toBeInTheDocument();
    expect(screen.getByPlaceholderText('搜索命令编号、采集源、端口、上位机或载荷')).toBeInTheDocument();
    expect(screen.getByRole('link', { name: '导出 CSV' }).getAttribute('href')).toContain('/api/v1/commands/export?');
  });

  it('filters source-events by kind and formats error rows without duplicating error text', async () => {
    const fetchMock = vi.fn((url: string) => {
      if (url.startsWith('/api/v1/groups') || url.startsWith('/api/v1/sources')) return Promise.resolve(jsonResponse([]));
      if (url.startsWith('/api/v1/source-events')) {
        return Promise.resolve(jsonResponse({
          items: [
            {
              id: 10,
              source_id: 'rcd-1',
              kind: 'error',
              previous: '',
              current: 'dial tcp 10.10.1.21:4840: timeout',
              message: 'dial tcp 10.10.1.21:4840: timeout',
              occurred_at: '2026-08-25T01:00:00Z',
            },
          ],
          total: 1,
          limit: 50,
          offset: 0,
        }));
      }
      return Promise.resolve(jsonResponse({ items: [], total: 0, limit: 50, offset: 0 }));
    });
    vi.stubGlobal('fetch', fetchMock);

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={client}>
        <MemoryRouter initialEntries={['/operations?tab=events']}>
          <OperationsPage />
        </MemoryRouter>
      </QueryClientProvider>,
    );

    expect(await screen.findByText('dial tcp 10.10.1.21:4840: timeout')).toBeInTheDocument();
    // Error string appears only once (in details column), while 新状态 displays '异常'
    expect(screen.getAllByText('dial tcp 10.10.1.21:4840: timeout')).toHaveLength(1);
    expect(screen.getByText('异常')).toBeInTheDocument();

    const user = userEvent.setup();
    await user.selectOptions(screen.getByLabelText('事件类型'), 'error');
    await waitFor(() => {
      const urls = fetchMock.mock.calls.map(([u]) => String(u)).filter((u) => u.startsWith('/api/v1/source-events'));
      expect(urls.some((u) => u.includes('kind=error'))).toBe(true);
    });
  });

  it('formats management audit summaries in Chinese without Revision column or user_agent noise', async () => {
    expect(formatAuditSummary({
      id: 1,
      kind: 'group.default_source',
      actor: 'web@10.0.0.5',
      target: 'fire',
      revision: 3,
      details: { previous_source_id: 'rcd-1', source_id: 'rcd-2', batch_switch: true, user_agent: 'Mozilla/5.0' },
      occurredAt: '2026-08-25T01:00:00Z',
    })).toBe('默认源：rcd-1 → rcd-2（一键切源）');

    expect(formatAuditSummary({
      id: 2,
      kind: 'session.selection',
      actor: 'web@10.0.0.5',
      target: 'sess-1/fire',
      revision: 4,
      details: { previous_source_id: 'rcd-1', source_id: 'rcd-2', session_client_name: 'SCADA-1' },
      occurredAt: '2026-08-25T01:00:00Z',
    })).toBe('上位机 SCADA-1：rcd-1 → rcd-2');

    expect(formatAuditSummary({ id: 3, kind: 'source.reconnect', actor: 'web', target: 'rcd-1', revision: 1, occurredAt: '2026-08-25T01:00:00Z' })).toBe('手动触发重连采集源');
    expect(formatAuditSummary({ id: 4, kind: 'source.rediscover', actor: 'web', target: 'rcd-1', revision: 1, occurredAt: '2026-08-25T01:00:00Z' })).toBe('手动触发重连并重新扫描点表');
    expect(formatAuditSummary({ id: 5, kind: 'alarm.silence', actor: 'web', target: '1', revision: 1, details: { source_id: 'rcd-1' }, occurredAt: '2026-08-25T01:00:00Z' })).toBe('静默采集源 rcd-1 的告警');
    expect(formatAuditSummary({ id: 6, kind: 'source.probe_draft', actor: 'web', target: 'ep', revision: 1, details: { endpoint: 'opc.tcp://10.0.0.1:4840', ok: true }, occurredAt: '2026-08-25T01:00:00Z' })).toBe('opc.tcp://10.0.0.1:4840 · 保存前测试通过');
    expect(formatAuditSummary({ id: 7, kind: 'configuration.import', actor: 'web', target: 'manager', revision: 1, details: { groups: 2, sources: 4 }, occurredAt: '2026-08-25T01:00:00Z' })).toBe('导入 2 个分组、4 个采集源');
    expect(formatAuditSummary({ id: 8, kind: 'alarms.acknowledge_all', actor: 'web', target: 'alarms', revision: 1, details: { acknowledged_count: 5 }, occurredAt: '2026-08-25T01:00:00Z' })).toBe('批量确认 5 条未恢复告警');

    const fetchMock = vi.fn((url: string) => {
      if (url.startsWith('/api/v1/groups') || url.startsWith('/api/v1/sources')) return Promise.resolve(jsonResponse([]));
      if (url.startsWith('/api/v1/management-audit')) {
        return Promise.resolve(jsonResponse({
          items: [{
            id: 1,
            kind: 'group.default_source',
            actor: 'web@10.0.0.5',
            target: 'fire',
            revision: 3,
            details: { previous_source_id: 'rcd-1', source_id: 'rcd-2', user_agent: 'SecretBrowser' },
            occurred_at: '2026-08-25T01:00:00Z',
          }],
          total: 1,
          limit: 50,
          offset: 0,
        }));
      }
      return Promise.resolve(jsonResponse({ items: [], total: 0, limit: 50, offset: 0 }));
    });
    vi.stubGlobal('fetch', fetchMock);

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={client}>
        <MemoryRouter initialEntries={['/operations?tab=audit']}>
          <OperationsPage />
        </MemoryRouter>
      </QueryClientProvider>,
    );

    expect(await screen.findByText('默认源：rcd-1 → rcd-2')).toBeInTheDocument();
    expect(screen.queryByText('Revision')).not.toBeInTheDocument();
    expect(screen.queryByText(/SecretBrowser/)).not.toBeInTheDocument();

    const user = userEvent.setup();
    await user.selectOptions(screen.getByLabelText('操作类型'), 'configuration.import');
    await waitFor(() => {
      const urls = fetchMock.mock.calls.map(([u]) => String(u)).filter((u) => u.startsWith('/api/v1/management-audit'));
      expect(urls.some((u) => u.includes('kind=configuration.import'))).toBe(true);
    });
  });

  it('supports upgraded Pagination with page indicator, page size selector, and page jump', async () => {
    const onPageChange = vi.fn();
    const onPageSizeChange = vi.fn();
    render(
      <Pagination
        page={2}
        pageSize={50}
        total={230}
        onPageChange={onPageChange}
        onPageSizeChange={onPageSizeChange}
      />,
    );

    expect(screen.getByText('第 2 / 5 页（共 230 条）')).toBeInTheDocument();

    const user = userEvent.setup();
    await user.selectOptions(screen.getByLabelText('每页条数'), '100');
    expect(onPageSizeChange).toHaveBeenCalledWith(100);

    const jumpInput = screen.getByLabelText('跳转页码');
    await user.clear(jumpInput);
    await user.type(jumpInput, '4');
    await user.click(screen.getByRole('button', { name: '跳转' }));
    expect(onPageChange).toHaveBeenCalledWith(4);
  });
});
