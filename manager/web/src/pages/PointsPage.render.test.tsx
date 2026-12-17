import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router-dom';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { EventStreamContext } from '../hooks/useEventStream';
import PointsPage from './PointsPage';

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } });
}

afterEach(() => vi.unstubAllGlobals());

describe('PointsPage streamlined rendering', () => {
  it('renders single-row filters without compare mode or catalog_source, preserves whitespace, and supports debounced instant search', async () => {
    const fetchMock = vi.fn((url: string) => {
      if (url.startsWith('/api/v1/groups')) return Promise.resolve(jsonResponse([{ id: 'fire', name: '一号机消防', revision: 1 }]));
      if (url.startsWith('/api/v1/sources')) {
        return Promise.resolve(jsonResponse([
          { id: 'rcd-1', name: '主源', group_id: 'fire', endpoint: 'opc.tcp://10.0.0.1:4840/', revision: 1 },
          { id: 'rcd-2', name: '备源', group_id: 'fire', endpoint: 'opc.tcp://10.0.0.2:4840/', revision: 1 },
        ]));
      }
      if (url.startsWith('/api/v1/sessions')) return Promise.resolve(jsonResponse([]));
      return Promise.resolve(jsonResponse({
        items: [
          {
            group_id: 'fire',
            source_ids: ['rcd-1'],
            selected_source_id: 'rcd-1',
            source_present: true,
            node: {
              key: { identifier: 'KKS ' },
              browse_name: 'KKS ',
              parent_path: 'Port1/Dev1',
              data_type: 'Float',
              value_rank: 1,
              writable: true,
            },
            sample: { value: [1.5], status_code: 0, received_at: '2026-08-25T01:00:00Z' },
          },
          {
            group_id: 'fire',
            source_ids: ['rcd-1', 'rcd-2'],
            selected_source_id: '',
            source_present: false,
            node: {
              key: { identifier: 'KKS-NO-DEFAULT' },
              browse_name: '未选源点位',
              data_type: 'Double',
              value_rank: -1,
              writable: false,
            },
            sample: { status_code: 0x80320000 },
          },
        ],
        total: 2,
        limit: 50,
        offset: 0,
      }));
    });
    vi.stubGlobal('fetch', fetchMock);

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={client}>
        <EventStreamContext.Provider value={{ state: 'connected' }}>
          <MemoryRouter initialEntries={['/points']}>
            <PointsPage />
          </MemoryRouter>
        </EventStreamContext.Provider>
      </QueryClientProvider>,
    );

    // Removed legacy controls
    expect(screen.queryByText('双来源对比')).not.toBeInTheDocument();
    expect(screen.queryByText('目录成员')).not.toBeInTheDocument();

    const whitespaceEl = await screen.findByTitle(/\"KKS \"/);
    expect(whitespaceEl).toHaveClass('node-id-exact', 'node-id-whitespace');
    expect(screen.getByText('Float[]')).toBeInTheDocument();
    expect(screen.getByText('可写')).toBeInTheDocument();
    expect(screen.getByText('单源独有')).toBeInTheDocument();
    expect(screen.getByText('Port1/Dev1')).toBeInTheDocument();

    // Missing default source clearly displays 未指定采集源 instead of 选中源缺少该点
    expect(screen.getByText('未指定采集源')).toBeInTheDocument();
    expect(screen.queryByText('选中源缺少该点')).not.toBeInTheDocument();

    // Instant debounced search (no submit button)
    const user = userEvent.setup();
    const searchInput = screen.getByLabelText('搜索点位');
    await user.type(searchInput, 'KKS ');

    await waitFor(() => {
      const pointUrls = fetchMock.mock.calls.map(([url]) => String(url)).filter((url) => url.startsWith('/api/v1/points'));
      expect(pointUrls.some((url) => url.includes('q=KKS+'))).toBe(true);
    });
  });

  it('auto-selects group, sends server-side kind=writable to API & CSV export, clears route_source on 全部分组, and recovers from disconnected session', async () => {
    const tempPoint = {
      group_id: 'fire',
      source_ids: ['rcd-1'],
      selected_source_id: 'rcd-1',
      source_present: true,
      node: { key: { identifier: 'TEMP_1' }, browse_name: '温度', data_type: 'Double', writable: false },
      sample: { value: 22.5, status_code: 0 },
    };
    const methodPoint = {
      group_id: 'fire',
      source_ids: ['rcd-1'],
      selected_source_id: 'rcd-1',
      source_present: true,
      node: {
        key: { identifier: 'COM1_SendCommand' },
        browse_name: 'COM1_SendCommand',
        class: 'Method',
        input_arguments: [{ name: 'HexData', data_type: 'String', value_rank: -1 }],
        output_arguments: [{ name: 'Result', data_type: 'String', value_rank: -1 }],
      },
      sample: { status_code: 0x80320000 },
    };

    const fetchMock = vi.fn((url: string) => {
      if (url.startsWith('/api/v1/groups')) return Promise.resolve(jsonResponse([{ id: 'fire', name: '消防', revision: 1 }]));
      if (url.startsWith('/api/v1/sources')) {
        return Promise.resolve(jsonResponse([
          { id: 'rcd-1', name: '主源', group_id: 'fire', endpoint: 'opc.tcp://10.0.0.1:4840/', revision: 1 },
        ]));
      }
      if (url.startsWith('/api/v1/sessions')) return Promise.resolve(jsonResponse([]));
      if (url.includes('kind=writable')) {
        return Promise.resolve(jsonResponse({ items: [methodPoint], total: 1, limit: 50, offset: 0 }));
      }
      return Promise.resolve(jsonResponse({ items: [tempPoint, methodPoint], total: 2, limit: 50, offset: 0 }));
    });
    vi.stubGlobal('fetch', fetchMock);

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={client}>
        <EventStreamContext.Provider value={{ state: 'disconnected' }}>
          <MemoryRouter initialEntries={['/points']}>
            <PointsPage />
          </MemoryRouter>
        </EventStreamContext.Provider>
      </QueryClientProvider>,
    );

    // Disconnected SSE shows fallback polling hint
    expect(await screen.findByText(/推送未连接，已启用 5 秒自动轮询/)).toBeInTheDocument();

    const perspective = screen.getByLabelText('数据视角');
    await waitFor(() => expect(perspective.querySelector('option[value="source:rcd-1"]')).not.toBeNull());

    const user = userEvent.setup();
    await user.selectOptions(perspective, 'source:rcd-1');
    expect(screen.getByLabelText('分组')).toHaveValue('fire');

    // Filter to writable/command nodes sends kind=writable to backend without limit=1000 hack
    await user.selectOptions(screen.getByLabelText('筛选'), 'writable');
    await waitFor(() => expect(screen.queryByText('TEMP_1')).not.toBeInTheDocument());
    expect(screen.getByText('COM1_SendCommand')).toBeInTheDocument();
    expect(screen.getByText('控制方法 (HexData -> Result)')).toBeInTheDocument();

    const pointUrls = fetchMock.mock.calls.map(([u]) => String(u)).filter((u) => u.startsWith('/api/v1/points?'));
    const writableUrl = pointUrls.find((u) => u.includes('kind=writable'));
    expect(writableUrl).toBeDefined();
    expect(writableUrl).toContain('limit=50');
    expect(writableUrl).not.toContain('limit=1000');

    const exportHref = screen.getByRole('link', { name: '导出 CSV' }).getAttribute('href') ?? '';
    expect(exportHref).toContain('/api/v1/points/export?');
    expect(exportHref).toContain('kind=writable');

    // Choosing 全部分组 clears route_source cleanly without bouncing back to fire
    await user.selectOptions(screen.getByLabelText('分组'), '');
    await waitFor(() => expect(screen.getByLabelText('分组')).toHaveValue(''));
    expect(screen.getByLabelText('数据视角')).toHaveValue('default');
  });

  it('shows recovery option and banner instead of a 404 deadlock when selected session disconnects', async () => {
    const fetchMock = vi.fn((url: string) => {
      if (url.startsWith('/api/v1/groups')) return Promise.resolve(jsonResponse([{ id: 'fire', name: '消防', revision: 1 }]));
      if (url.startsWith('/api/v1/sources')) return Promise.resolve(jsonResponse([]));
      if (url.startsWith('/api/v1/sessions')) return Promise.resolve(jsonResponse([]));
      if (url.includes('session_id=dead-session-1234567890')) {
        return Promise.resolve(jsonResponse({ error: { code: 'not_found', message: 'session not found' } }, 404));
      }
      return Promise.resolve(jsonResponse({ items: [], total: 0, limit: 50, offset: 0 }));
    });
    vi.stubGlobal('fetch', fetchMock);

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={client}>
        <EventStreamContext.Provider value={{ state: 'connected' }}>
          <MemoryRouter initialEntries={['/points?session=dead-session-1234567890']}>
            <PointsPage />
          </MemoryRouter>
        </EventStreamContext.Provider>
      </QueryClientProvider>,
    );

    expect(await screen.findByText(/已断开连接/)).toBeInTheDocument();
    expect(screen.getByRole('option', { name: /已断开上位机.*不可用/ })).toBeInTheDocument();
    expect(screen.getByLabelText('数据视角')).toHaveValue('session:dead-session-1234567890');

    const user = userEvent.setup();
    await user.click(screen.getByRole('button', { name: '切回分组默认源' }));
    await waitFor(() => expect(screen.getByLabelText('数据视角')).toHaveValue('default'));
    expect(screen.queryByText(/已断开连接/)).not.toBeInTheDocument();
  });
});
