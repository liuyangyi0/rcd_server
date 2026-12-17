import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter, useNavigate } from 'react-router-dom';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { api } from '../api/client';
import { normalizeOverview } from '../api/normalizers';
import { queryKeys } from '../api/queries';
import type { Alarm, DeviceVersionPage, ListParams, PageResult, Source } from '../api/types';
import OperationsPage from './OperationsPage';

const calculationStatus = vi.hoisted(() => ({ value: { data: { badCount: 0 } as { badCount: number } | undefined, isError: false, isPending: false } }));
vi.mock('../api/calculations', () => ({ useCalculationStatus: () => calculationStatus.value }));
let client: QueryClient;
const page = <T,>(items: T[] = [], total = 0, current = 1): PageResult<T> => ({ items, total, page: current, pageSize: 50 });
function Navigation() { const navigate = useNavigate(); return <button onClick={() => navigate(-1)}>返回之前筛选</button>; }
function setup(entry = '/operations', total = 0, quality?: 'failed' | 'pending') {
  client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
  vi.spyOn(api, 'sources').mockResolvedValue([{ id: 'fixture', name: '隔离来源', groupId: 'line', endpoint: 'opc.tcp://fixture.invalid:4841', securityPolicy: 'None', securityMode: 'None', hasPassword: false, enabled: true, connectionState: 'Connected', sessionState: 'Active', subscriptionState: 'Active', catalogState: 'Ready', revision: 1, reconnectCount: 0, monitoredCount: 0, goodPoints: 0, badPoints: 0, totalPoints: 0 } satisfies Source]);
  const overview = vi.spyOn(api, 'overview').mockResolvedValue(normalizeOverview({}));
  const versions = vi.spyOn(api, 'deviceVersions').mockResolvedValue({ ...page(), summary: { failed: 0, mismatch: 0 } } as DeviceVersionPage);
  if (quality === 'failed') { overview.mockRejectedValue(new Error('overview unavailable')); versions.mockRejectedValue(new Error('versions unavailable')); }
  if (quality === 'pending') { overview.mockImplementation(() => new Promise(() => {})); versions.mockImplementation(() => new Promise(() => {})); }
  const alarms = vi.spyOn(api, 'alarms').mockImplementation(async (params: ListParams) => page<Alarm>([], total, params.page));
  const events = vi.spyOn(api, 'sourceEvents').mockResolvedValue(page());
  const audit = vi.spyOn(api, 'managementAudit').mockResolvedValue(page());
  render(<QueryClientProvider client={client}><MemoryRouter initialEntries={[entry]}><Navigation /><OperationsPage /></MemoryRouter></QueryClientProvider>);
  return { alarms, events, audit, overview, versions, user: userEvent.setup() };
}
afterEach(() => { client?.clear(); calculationStatus.value = { data: { badCount: 0 }, isError: false, isPending: false }; vi.restoreAllMocks(); vi.useRealTimers(); });

describe('operations filters', () => {
  it('distinguishes explicit all alarms from the default Open filter', async () => {
    const { alarms, user } = setup();
    await waitFor(() => expect(alarms).toHaveBeenCalled());
    expect(alarms.mock.calls.at(-1)?.[0].status).toBe('Open');
    await user.selectOptions(screen.getByRole('combobox', { name: '告警状态' }), 'all');
    await waitFor(() => expect(alarms.mock.calls.at(-1)?.[0].status).toBe(''));
    expect(screen.getByRole('combobox', { name: '告警状态' })).toHaveValue('all');
    await user.selectOptions(screen.getByRole('combobox', { name: '告警状态' }), 'Resolved');
    await waitFor(() => expect(alarms.mock.calls.at(-1)?.[0].status).toBe('Resolved'));
  });
  it('does not freeze a relative upper bound and advances its lower bound on refresh', async () => {
    vi.useFakeTimers({ toFake: ['Date'] });
    vi.setSystemTime(new Date('2026-10-22T02:00:00Z'));
    const { alarms, user } = setup('/operations?range=1h');
    await waitFor(() => expect(alarms).toHaveBeenCalled());
    expect(alarms.mock.calls.at(-1)?.[0]).toMatchObject({ from: '2026-10-22T01:00:00.000Z' });
    expect(alarms.mock.calls.at(-1)?.[0].to).toBeUndefined();
    vi.setSystemTime(new Date('2026-10-22T03:00:00Z'));
    await user.click(screen.getByRole('button', { name: '刷新' }));
    await waitFor(() => expect(alarms.mock.calls.at(-1)?.[0].from).toBe('2026-10-22T02:00:00.000Z'));
    expect(alarms.mock.calls.at(-1)?.[0].to).toBeUndefined();
  });
  it('preserves fixed custom history boundaries during refresh', async () => {
    const { alarms, user } = setup('/operations?range=custom&from=2026-10-20T00:00:00Z&to=2026-10-21T00:00:00Z');
    await waitFor(() => expect(alarms).toHaveBeenCalled());
    await user.click(screen.getByRole('button', { name: '刷新' }));
    expect(alarms.mock.calls.at(-1)?.[0]).toMatchObject({ from: '2026-10-20T00:00:00Z', to: '2026-10-21T00:00:00Z' });
  });
  it.each(['alarms', 'events', 'audit'])('does not query %s for a reversed custom time window, even on refresh', async (tab) => {
    const { alarms, events, audit, user } = setup(`/operations?tab=${tab}&range=custom&from=2026-10-21T00:00:00Z&to=2026-10-20T00:00:00Z`);
    expect(screen.getByRole('alert')).toHaveTextContent('开始时间不能晚于结束时间');
    await user.click(screen.getByRole('button', { name: '刷新' }));
    expect(alarms).not.toHaveBeenCalled(); expect(events).not.toHaveBeenCalled(); expect(audit).not.toHaveBeenCalled();
    expect(screen.queryByText(/没有匹配|暂无状态历史|暂无管理审计/)).not.toBeInTheDocument();
    await user.selectOptions(screen.getByRole('combobox', { name: '时间范围' }), 'all');
    await waitFor(() => expect(tab === 'alarms' ? alarms : tab === 'events' ? events : audit).toHaveBeenCalled());
  });
  it('rejects malformed custom timestamps supplied in a URL', async () => {
    const { alarms, user } = setup('/operations?range=custom&from=invalid-date');
    expect(screen.getByRole('alert')).toHaveTextContent('自定义时间无效');
    await user.click(screen.getByRole('button', { name: '刷新' }));
    expect(alarms).not.toHaveBeenCalled();
  });
  it('shows unknown quality instead of zero when the first quality reads fail', async () => {
    calculationStatus.value = { data: undefined, isError: true, isPending: false };
    setup('/operations', 0, 'failed');
    const strip = screen.getByRole('region', { name: '当前数据质量关注项' });
    await waitFor(() => expect(within(strip).getAllByText('未知')).toHaveLength(3));
    expect(within(strip).queryByText('0')).not.toBeInTheDocument();
    expect(within(strip).getAllByText(/读取失败/)).toHaveLength(3);
  });
  it('distinguishes quality still loading from a known zero', () => {
    calculationStatus.value = { data: undefined, isError: false, isPending: true };
    setup('/operations', 0, 'pending');
    const strip = screen.getByRole('region', { name: '当前数据质量关注项' });
    expect(within(strip).getAllByText('读取中')).toHaveLength(3);
    expect(within(strip).queryByText('0')).not.toBeInTheDocument();
  });
  it('retains the last quality count while labeling a failed refresh as an old snapshot', async () => {
    const { overview } = setup();
    const strip = screen.getByRole('region', { name: '当前数据质量关注项' });
    const pointLink = within(strip).getByRole('link', { name: /采集点非 Good/ });
    await waitFor(() => expect(within(pointLink).getByText('0')).toBeInTheDocument());
    overview.mockRejectedValue(new Error('refresh unavailable'));
    await act(async () => { await client.invalidateQueries({ queryKey: queryKeys.overview }); });
    expect(within(pointLink).getByText('0')).toBeInTheDocument();
    await within(pointLink).findByText(/刷新失败，仅为上次快照/);
  });
  it('keeps pagination available for an empty out-of-range page', async () => {
    const { alarms, user } = setup('/operations?page=4&range=all', 2);
    await screen.findByRole('button', { name: '返回末页' });
    expect(screen.getByRole('button', { name: '上一页' })).toBeEnabled();
    await user.click(screen.getByRole('button', { name: '返回末页' }));
    await waitFor(() => expect(alarms.mock.calls.at(-1)?.[0].page).toBe(1));
  });
  it('restores the search input when browser navigation restores its URL', async () => {
    const { alarms, user } = setup('/operations?q=old');
    const input = screen.getByPlaceholderText('搜索来源、类型、目标或信息');
    await user.clear(input); await user.type(input, 'new'); await user.click(screen.getByRole('button', { name: '搜索' }));
    await waitFor(() => expect(alarms.mock.calls.at(-1)?.[0].query).toBe('new'));
    await user.click(screen.getByRole('button', { name: '返回之前筛选' }));
    await waitFor(() => expect(input).toHaveValue('old'));
    expect(alarms.mock.calls.at(-1)?.[0].query).toBe('old');
  });
  it('accumulates a search and multiple filters before the router render commits', async () => {
    const { alarms, user } = setup('/operations?range=24h');
    await screen.findByRole('option', { name: '隔离来源' });
    await user.type(screen.getByPlaceholderText('搜索来源、类型、目标或信息'), 'fast');
    act(() => {
      fireEvent.submit(screen.getByRole('button', { name: '搜索' }).closest('form')!);
      fireEvent.change(screen.getByRole('combobox', { name: /来源/ }), { target: { value: 'fixture' } });
      fireEvent.change(screen.getByRole('combobox', { name: '告警状态' }), { target: { value: 'all' } });
      fireEvent.change(screen.getByRole('combobox', { name: '时间范围' }), { target: { value: 'all' } });
    });
    await waitFor(() => expect(alarms.mock.calls.at(-1)?.[0]).toMatchObject({ query: 'fast', sourceId: 'fixture', status: '' }));
    expect(alarms.mock.calls.at(-1)?.[0].from).toBeUndefined();
    expect(screen.getByPlaceholderText('搜索来源、类型、目标或信息')).toHaveValue('fast');
  });
  it('uses the restored URL after back navigation instead of reviving queued filters', async () => {
    // Establish a committed history entry before changing the status. Batched
    // navigations need not expose each intermediate PUSH as a history entry.
    const { alarms, user } = setup('/operations?range=24h&state=all&q=fast&source=fixture');
    await screen.findByRole('option', { name: '隔离来源' });
    await waitFor(() => expect(alarms.mock.calls.at(-1)?.[0]).toMatchObject({ query: 'fast', sourceId: 'fixture', status: '' }));
    await user.selectOptions(screen.getByRole('combobox', { name: '告警状态' }), 'Resolved');
    await waitFor(() => expect(alarms.mock.calls.at(-1)?.[0]).toMatchObject({ query: 'fast', sourceId: 'fixture', status: 'Resolved' }));
    await user.click(screen.getByRole('button', { name: '返回之前筛选' }));
    await waitFor(() => expect(screen.getByRole('combobox', { name: '告警状态' })).toHaveValue('all'));
    act(() => {
      fireEvent.change(screen.getByRole('combobox', { name: '时间范围' }), { target: { value: 'all' } });
      fireEvent.change(screen.getByRole('combobox', { name: /来源/ }), { target: { value: '' } });
    });
    await waitFor(() => expect(alarms.mock.calls.at(-1)?.[0]).toMatchObject({ query: 'fast', sourceId: '', status: '' }));
    expect(alarms.mock.calls.at(-1)?.[0].from).toBeUndefined();
  });
});
