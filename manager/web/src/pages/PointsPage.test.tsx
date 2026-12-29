import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router-dom';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { api } from '../api/client';
import { queryKeys } from '../api/queries';
import type { Group, ListParams, PageResult, Point, Source, UaSession } from '../api/types';
import { useEventStream } from '../hooks/useEventStream';
import { TestEventSource } from '../test/eventSource';
import PointsPage from './PointsPage';

const group: Group = { id: 'device-a', name: 'Device A', defaultSourceId: 'lower-a', selectionRevision: 1, sourceCount: 2, goodPoints: 2, badPoints: 0, totalPoints: 2, pendingCommandCount: 0, status: 'good' };
const sources: Source[] = ['lower-a', 'lower-b'].map((id) => ({ id, name: id, groupId: 'device-a', endpoint: '', securityPolicy: 'None', securityMode: 'None', hasPassword: false, enabled: true, connectionState: 'Connected', sessionState: 'Active', subscriptionState: 'Active', catalogState: 'Ready', reconnectCount: 0, monitoredCount: 2, goodPoints: 2, badPoints: 0, totalPoints: 2, revision: 1 }));
const sessions: UaSession[] = [
  { id: 'session-1', clientName: 'First', remoteAddress: '', selectedSources: { 'device-a': 'lower-a' }, routeRevisions: { 'device-a': 1 }, selectionRevision: 1 },
  { id: 'session-2', clientName: 'Second', remoteAddress: '', selectedSources: { 'device-a': 'lower-b' }, routeRevisions: { 'device-a': 2 }, selectionRevision: 2 },
];
const compareRoute = '/points?group=device-a&compare=1&left=lower-a&right=lower-b';

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (reason: unknown) => void;
  const promise = new Promise<T>((done, fail) => { resolve = done; reject = fail; });
  return { promise, resolve, reject };
}

function pointPage(params: ListParams): PageResult<Point> {
  const sourceId = params.routeSourceId || (params.sessionId === 'session-2' ? 'lower-b' : 'lower-a');
  const names = params.query ? ['A_VALUE'] : ['A_VALUE', 'CALC_A'];
  return { items: names.map((nodeId) => ({ nodeId, browseName: nodeId, nodeClass: 'Variable', groupId: 'device-a', selectedSourceId: sourceId, dataType: 'Double', value: sourceId === 'lower-a' ? 11 : 101, statusCode: 'Good', sourcePresent: true, deleted: false })), page: params.page ?? 1, pageSize: 50, total: names.length };
}

function EventSubscriber() {
  useEventStream();
  return null;
}

function setup(route: string, events = false) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  client.setQueryData(queryKeys.groups, [group]);
  client.setQueryData(queryKeys.sources(), sources);
  client.setQueryData(queryKeys.sessions, sessions);
  vi.spyOn(api, 'groups').mockResolvedValue([group]);
  vi.spyOn(api, 'sources').mockResolvedValue(sources);
  const sessionList = vi.spyOn(api, 'sessions').mockResolvedValue(sessions);
  if (events) vi.stubGlobal('EventSource', TestEventSource);
  render(<QueryClientProvider client={client}><MemoryRouter initialEntries={[route]}><PointsPage />{events ? <EventSubscriber /> : null}</MemoryRouter></QueryClientProvider>);
  return { client, sessionList, user: userEvent.setup() };
}

afterEach(() => {
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  TestEventSource.instances = [];
});

describe('point comparison rendered transitions', () => {
  it.each(['/points?group=device-a', compareRoute])('retains a clearly marked complete snapshot after a background read fails: %s', async (route) => {
    const points = vi.spyOn(api, 'points').mockImplementation(async (params) => pointPage(params));
    const { client } = setup(route);
    await screen.findByText('A_VALUE');
    points.mockRejectedValue(new Error('后台读取失败'));
    await act(async () => { await client.invalidateQueries({ queryKey: queryKeys.allPoints }); });
    expect(await screen.findByText(/刷新失败，当前保留上次成功读取的点位快照/)).toBeInTheDocument();
    expect(screen.getByRole('table')).toBeInTheDocument();
    expect(screen.getByText('A_VALUE')).toBeInTheDocument();
    expect(screen.queryByText('没有匹配的点位')).not.toBeInTheDocument();
    expect(screen.queryByText('点位不存在')).not.toBeInTheDocument();
  });

  it.each(['/points?group=device-a&page=3', compareRoute + '&page=3'])('keeps pagination available on an empty stale page: %s', async (route) => {
    const points = vi.spyOn(api, 'points').mockImplementation(async (params) => ({ ...pointPage(params), items: params.page === 3 ? [] : pointPage(params).items }));
    const { user } = setup(route);
    await screen.findByRole('button', { name: '返回末页' });
    expect(screen.getByText('3 / 1 页')).toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: '返回末页' }));
    await screen.findByText('A_VALUE');
    expect(screen.getByText('1 / 1 页')).toBeInTheDocument();
    expect(points.mock.calls.some(([params]) => params.page === 1)).toBe(true);
  });

  it('does not render false missing points while only one filtered side has returned', async () => {
    const right = deferred<PageResult<Point>>();
    const points = vi.spyOn(api, 'points').mockImplementation(async (params) => params.query && params.routeSourceId === 'lower-b' ? right.promise : pointPage(params));
    const { user } = setup(compareRoute);
    await screen.findByText('CALC_A');
    await user.type(screen.getByPlaceholderText('搜索 Node ID 或 BrowseName'), 'A_VALUE');
    await user.click(screen.getByRole('button', { name: '搜索' }));
    await waitFor(() => expect(points.mock.calls.filter(([params]) => params.query === 'A_VALUE')).toHaveLength(2));
    expect(screen.getByText('正在加载同一查询的双来源点位…')).toBeInTheDocument();
    expect(screen.queryByRole('table')).not.toBeInTheDocument();
    expect(screen.queryByText('点位不存在')).not.toBeInTheDocument();
    await act(async () => { right.resolve(pointPage({ query: 'A_VALUE', routeSourceId: 'lower-b' })); });
    await screen.findByText('A_VALUE');
    expect(screen.queryByText('CALC_A')).not.toBeInTheDocument();
    expect(screen.queryByText('点位不存在')).not.toBeInTheDocument();
    const row = within(screen.getByRole('row', { name: /A_VALUE/ }));
    expect(row.getAllByRole('cell')[1]).toHaveTextContent('11');
    expect(row.getAllByRole('cell')[3]).toHaveTextContent('101');
  });

  it('shows a retryable error rather than an empty or partial comparison when one read fails', async () => {
    const right = deferred<PageResult<Point>>();
    let failRight = true;
    const points = vi.spyOn(api, 'points').mockImplementation(async (params) => params.routeSourceId === 'lower-b' && failRight ? right.promise : pointPage(params));
    const { user } = setup(compareRoute);
    await waitFor(() => expect(points).toHaveBeenCalledTimes(2));
    await act(async () => { right.reject(new Error('右侧查询失败')); });
    await screen.findByText('右侧查询失败');
    expect(screen.queryByRole('table')).not.toBeInTheDocument();
    expect(screen.queryByText('点位不存在')).not.toBeInTheDocument();
    failRight = false;
    await user.click(screen.getByRole('button', { name: '重试' }));
    await screen.findByText('A_VALUE');
    expect(screen.queryByRole('alert')).not.toBeInTheDocument();
  });
});

describe('Session point view lifecycle', () => {
  it('removes ended Session data on session.changed without needing lower samples and never changes the target implicitly', async () => {
    const points = vi.spyOn(api, 'points').mockImplementation(async (params) => pointPage(params));
    const { sessionList, user } = setup('/points?group=device-a&view=session&session=session-2', true);
    await screen.findByRole('table');
    expect(screen.getByRole('combobox', { name: /^Session/ })).toHaveValue('session-2');
    sessionList.mockResolvedValue([sessions[0]]);
    act(() => TestEventSource.instances[0].emit('session.changed', { closed_id: 'session-2' }));
    await screen.findByText('目标 Session 已结束');
    expect(screen.getByRole('combobox', { name: /^Session/ })).toHaveValue('session-2');
    expect(screen.queryByRole('table')).not.toBeInTheDocument();
    expect(screen.getByRole('button', { name: '刷新' })).toBeDisabled();
    expect(screen.queryByRole('link', { name: '导出当前结果' })).not.toBeInTheDocument();
    expect(points.mock.calls.every(([params]) => params.sessionId === 'session-2')).toBe(true);
    await user.selectOptions(screen.getByRole('combobox', { name: /^Session/ }), 'session-1');
    await screen.findByRole('table');
    expect(screen.queryByText('目标 Session 已结束')).not.toBeInTheDocument();
    expect(points.mock.calls.some(([params]) => params.sessionId === 'session-1')).toBe(true);
  });

  it('keeps an ended Session URL as an ended view instead of requesting a default route', async () => {
    const points = vi.spyOn(api, 'points').mockImplementation(async (params) => pointPage(params));
    setup('/points?group=device-a&view=session&session=already-closed');
    expect(screen.getByText('目标 Session 已结束')).toBeInTheDocument();
    expect(screen.getByRole('combobox', { name: /^Session/ })).toHaveValue('already-closed');
    expect(points).not.toHaveBeenCalled();
  });

  it('normalizes lowercase quality query params and never renders Unknown or Uncertain status green', async () => {
    const points = vi.spyOn(api, 'points').mockResolvedValue({
      items: [
        { nodeId: 'P_UNKNOWN', browseName: 'P_UNKNOWN', nodeClass: 'Variable', groupId: 'device-a', selectedSourceId: 'lower-a', dataType: 'Double', value: 0, statusCode: 'Unknown', sourcePresent: false, deleted: false },
        { nodeId: 'P_UNCERTAIN', browseName: 'P_UNCERTAIN', nodeClass: 'Variable', groupId: 'device-a', selectedSourceId: 'lower-a', dataType: 'Double', value: 1, statusCode: 'UncertainLastUsableValue', sourcePresent: true, deleted: false },
        { nodeId: 'P_GOOD', browseName: 'P_GOOD', nodeClass: 'Variable', groupId: 'device-a', selectedSourceId: 'lower-a', dataType: 'Double', value: 2, statusCode: 'Good', sourcePresent: true, deleted: false },
      ],
      page: 1, pageSize: 50, total: 3,
    });
    setup('/points?group=device-a&quality=bad');
    await screen.findByText('P_UNKNOWN');
    expect(screen.getByRole('combobox', { name: '质量' })).toHaveValue('Bad');
    expect(points).toHaveBeenCalledWith(expect.objectContaining({ status: 'Bad' }), expect.anything());
    const unknownCell = within(screen.getByRole('row', { name: /P_UNKNOWN/ })).getAllByRole('cell')[6];
    expect(unknownCell).toHaveClass('text-muted');
    expect(unknownCell).not.toHaveClass('text-good');
    const uncertainCell = within(screen.getByRole('row', { name: /P_UNCERTAIN/ })).getAllByRole('cell')[6];
    expect(uncertainCell).toHaveClass('text-warning');
    expect(uncertainCell).not.toHaveClass('text-good');
    const goodCell = within(screen.getByRole('row', { name: /P_GOOD/ })).getAllByRole('cell')[6];
    expect(goodCell).toHaveClass('text-good');
  });

  it('auto-expands advanced filters on ?source= deep links and renders NodeId copy buttons', async () => {
    const points = vi.spyOn(api, 'points').mockResolvedValue({
      items: [{ nodeId: 'P_ERR', browseName: 'P_ERR', nodeClass: 'Variable', groupId: 'device-a', selectedSourceId: 'lower-a', dataType: 'Double', value: 0, statusCode: 'BadNoCommunication', sourcePresent: true, deleted: false }],
      page: 1, pageSize: 50, total: 1,
    });
    setup('/points?source=lower-a&quality=bad');
    await screen.findByText('P_ERR');
    expect(screen.getByRole('region', { name: '高级筛选' })).toBeInTheDocument();
    expect(screen.getByRole('button', { name: /^高级筛选/ })).toHaveClass('is-active');
    expect(points).toHaveBeenCalledWith(expect.objectContaining({ sourceId: 'lower-a', routeSourceId: 'lower-a', status: 'Bad' }), expect.anything());
    expect(screen.getByRole('button', { name: '复制 NodeId' })).toHaveAttribute('title', expect.stringContaining('P_ERR'));
  });

  it('applies quality-degraded-flash only on Good -> non-Good transitions and never on normal value ticks', async () => {
    let currentPoint: Point = { nodeId: 'P_LIVE', browseName: 'P_LIVE', nodeClass: 'Variable', groupId: 'device-a', selectedSourceId: 'lower-a', dataType: 'Double', value: 11, statusCode: 'Good', sourcePresent: true, deleted: false };
    vi.spyOn(api, 'points').mockImplementation(async () => ({ items: [{ ...currentPoint }], page: 1, pageSize: 50, total: 1 }));
    const { client } = setup('/points?group=device-a');
    await screen.findByText('P_LIVE');
    expect(screen.getByRole('row', { name: /P_LIVE/ })).not.toHaveClass('quality-degraded-flash');

    currentPoint = { ...currentPoint, value: 12, statusCode: 'Good' };
    await act(async () => { await client.invalidateQueries({ queryKey: queryKeys.allPoints }); });
    await waitFor(() => expect(screen.getByRole('row', { name: /P_LIVE/ })).toHaveTextContent('12'));
    expect(screen.getByRole('row', { name: /P_LIVE/ })).not.toHaveClass('quality-degraded-flash');

    currentPoint = { ...currentPoint, value: 0, statusCode: 'BadNoCommunication' };
    await act(async () => { await client.invalidateQueries({ queryKey: queryKeys.allPoints }); });
    await waitFor(() => expect(screen.getByRole('row', { name: /P_LIVE/ })).toHaveClass('quality-degraded-flash'));
  });

  it('classifies hexadecimal Uncertain 0x40000000 strictly as warning row/cell and keeps overflow status code pure ASCII', async () => {
    vi.spyOn(api, 'points').mockResolvedValue({
      items: [
        { nodeId: 'P_HEX_UNC', browseName: 'P_HEX_UNC', nodeClass: 'Variable', groupId: 'device-a', selectedSourceId: 'lower-a', dataType: 'Double', value: 5, statusCode: '0x40000000', sourcePresent: true, deleted: false },
        { nodeId: 'P_HEX_OVF', browseName: 'P_HEX_OVF', nodeClass: 'Variable', groupId: 'device-a', selectedSourceId: 'lower-a', dataType: 'Double', value: 0, statusCode: '0x80310080', sourcePresent: true, deleted: false },
      ],
      page: 1, pageSize: 50, total: 2,
    });
    setup('/points?group=device-a');
    await screen.findByText('P_HEX_UNC');

    const uncRow = screen.getByRole('row', { name: /P_HEX_UNC/ });
    expect(uncRow).toHaveClass('health-row-warning');
    expect(uncRow).not.toHaveClass('health-row-bad');
    expect(within(uncRow).getAllByRole('cell')[6]).toHaveClass('text-warning');

    const ovfRow = screen.getByRole('row', { name: /P_HEX_OVF/ });
    expect(ovfRow).toHaveClass('health-row-bad');
    const ovfStatusCell = within(ovfRow).getAllByRole('cell')[6];
    expect(ovfStatusCell).toHaveTextContent('通信中断 · 队列溢出');
    const codeSpan = ovfStatusCell.querySelector('.points-status-code');
    expect(codeSpan?.textContent).toBe('BadNoCommunication · 0x80310080');
  });

  it('suppresses panel header totals and timestamp once a Session has ended', async () => {
    vi.spyOn(api, 'points').mockImplementation(async (params) => pointPage(params));
    const { sessionList } = setup('/points?group=device-a&view=session&session=session-2', true);
    await screen.findByText('匹配节点');
    sessionList.mockResolvedValue([sessions[0]]);
    act(() => TestEventSource.instances[0].emit('session.changed', { closed_id: 'session-2' }));
    await screen.findByText('目标 Session 已结束');
    expect(screen.queryByText('匹配节点')).not.toBeInTheDocument();
    expect(screen.queryByText(/更新于/)).not.toBeInTheDocument();
  });

  it('labels dual-source comparison differences in the panel header without calling them abnormal', async () => {
    vi.spyOn(api, 'points').mockImplementation(async (params) => pointPage(params));
    setup(compareRoute);
    await screen.findByText('A_VALUE');
    expect(screen.getByText(/本页差异/)).toBeInTheDocument();
    expect(screen.queryByText(/本页异常/)).not.toBeInTheDocument();
  });
});
