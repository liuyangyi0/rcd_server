import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter, useNavigate } from 'react-router-dom';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { ApiError, api } from '../api/client';
import { normalizeOverview } from '../api/normalizers';
import { queryKeys } from '../api/queries';
import type { Alarm, DeviceVersionPage, ListParams, ManagementAudit, PageResult, Source } from '../api/types';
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
  it('distinguishes explicit all alarms from the default Open filter and defaults Open alarms to all time', async () => {
    const { alarms, user } = setup();
    await waitFor(() => expect(alarms).toHaveBeenCalled());
    const lastAlarmArg = () => alarms.mock.calls[alarms.mock.calls.length - 1]?.[0];
    expect(lastAlarmArg()?.status).toBe('Open');
    expect(lastAlarmArg()?.from).toBeUndefined();
    expect(screen.getByRole('combobox', { name: '时间范围' })).toHaveValue('all');
    await user.selectOptions(screen.getByRole('combobox', { name: '告警状态' }), 'all');
    await waitFor(() => expect(lastAlarmArg()?.status).toBe(''));
    expect(screen.getByRole('combobox', { name: '告警状态' })).toHaveValue('all');
    expect(screen.getByRole('combobox', { name: '时间范围' })).toHaveValue('24h');
    expect(lastAlarmArg()?.from).toBeDefined();
    await user.selectOptions(screen.getByRole('combobox', { name: '告警状态' }), 'Resolved');
    await waitFor(() => expect(lastAlarmArg()?.status).toBe('Resolved'));
  });
  it('does not freeze a relative upper bound and advances its lower bound on refresh', async () => {
    vi.useFakeTimers({ toFake: ['Date'] });
    vi.setSystemTime(new Date('2026-10-22T02:00:00Z'));
    const { alarms, user } = setup('/operations?range=1h');
    await waitFor(() => expect(alarms).toHaveBeenCalled());
    const lastAlarmArg = () => alarms.mock.calls[alarms.mock.calls.length - 1]?.[0];
    expect(lastAlarmArg()).toMatchObject({ from: '2026-10-22T01:00:00.000Z' });
    expect(lastAlarmArg()?.to).toBeUndefined();
    vi.setSystemTime(new Date('2026-10-22T03:00:00Z'));
    await user.click(screen.getByRole('button', { name: '刷新' }));
    await waitFor(() => expect(lastAlarmArg()?.from).toBe('2026-10-22T02:00:00.000Z'));
    expect(lastAlarmArg()?.to).toBeUndefined();
  });
  it('preserves fixed custom history boundaries during refresh', async () => {
    const { alarms, user } = setup('/operations?range=custom&from=2026-10-20T00:00:00Z&to=2026-10-21T00:00:00Z');
    await waitFor(() => expect(alarms).toHaveBeenCalled());
    await user.click(screen.getByRole('button', { name: '刷新' }));
    expect(alarms.mock.calls[alarms.mock.calls.length - 1]?.[0]).toMatchObject({ from: '2026-10-20T00:00:00Z', to: '2026-10-21T00:00:00Z' });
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
    await waitFor(() => expect(alarms.mock.calls[alarms.mock.calls.length - 1]?.[0].page).toBe(1));
  });
  it('restores the search input when browser navigation restores its URL', async () => {
    const { alarms, user } = setup('/operations?q=old');
    const lastAlarmArg = () => alarms.mock.calls[alarms.mock.calls.length - 1]?.[0];
    const input = screen.getByPlaceholderText('搜索来源、类型、目标或信息');
    await user.clear(input); await user.type(input, 'new'); await user.click(screen.getByRole('button', { name: '搜索' }));
    await waitFor(() => expect(lastAlarmArg()?.query).toBe('new'));
    await user.click(screen.getByRole('button', { name: '返回之前筛选' }));
    await waitFor(() => expect(input).toHaveValue('old'));
    expect(lastAlarmArg()?.query).toBe('old');
  });
  it('accumulates a search and multiple filters before the router render commits', async () => {
    const { alarms, user } = setup('/operations?range=24h');
    const lastAlarmArg = () => alarms.mock.calls[alarms.mock.calls.length - 1]?.[0];
    await screen.findByRole('option', { name: '隔离来源' });
    await user.type(screen.getByPlaceholderText('搜索来源、类型、目标或信息'), 'fast');
    act(() => {
      fireEvent.submit(screen.getByRole('button', { name: '搜索' }).closest('form')!);
      fireEvent.change(screen.getByRole('combobox', { name: /来源/ }), { target: { value: 'fixture' } });
      fireEvent.change(screen.getByRole('combobox', { name: '告警状态' }), { target: { value: 'all' } });
      fireEvent.change(screen.getByRole('combobox', { name: '时间范围' }), { target: { value: 'all' } });
    });
    await waitFor(() => expect(lastAlarmArg()).toMatchObject({ query: 'fast', sourceId: 'fixture', status: '' }));
    expect(lastAlarmArg()?.from).toBeUndefined();
    expect(screen.getByPlaceholderText('搜索来源、类型、目标或信息')).toHaveValue('fast');
  });
  it('uses the restored URL after back navigation instead of reviving queued filters', async () => {
    // Establish a committed history entry before changing the status. Batched
    // navigations need not expose each intermediate PUSH as a history entry.
    const { alarms, user } = setup('/operations?range=24h&state=all&q=fast&source=fixture');
    const lastAlarmArg = () => alarms.mock.calls[alarms.mock.calls.length - 1]?.[0];
    await screen.findByRole('option', { name: '隔离来源' });
    await waitFor(() => expect(lastAlarmArg()).toMatchObject({ query: 'fast', sourceId: 'fixture', status: '' }));
    await user.selectOptions(screen.getByRole('combobox', { name: '告警状态' }), 'Resolved');
    await waitFor(() => expect(lastAlarmArg()).toMatchObject({ query: 'fast', sourceId: 'fixture', status: 'Resolved' }));
    await user.click(screen.getByRole('button', { name: '返回之前筛选' }));
    await waitFor(() => expect(screen.getByRole('combobox', { name: '告警状态' })).toHaveValue('all'));
    act(() => {
      fireEvent.change(screen.getByRole('combobox', { name: '时间范围' }), { target: { value: 'all' } });
      fireEvent.change(screen.getByRole('combobox', { name: /来源/ }), { target: { value: '' } });
    });
    await waitFor(() => expect(lastAlarmArg()).toMatchObject({ query: 'fast', sourceId: '', status: '' }));
    expect(lastAlarmArg()?.from).toBeUndefined();
  });
  it('supports ?source= deep links and renders contextual drill-down links and copy actions on alarm rows', async () => {
    client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
    vi.spyOn(api, 'sources').mockResolvedValue([]);
    vi.spyOn(api, 'overview').mockResolvedValue(normalizeOverview({}));
    vi.spyOn(api, 'deviceVersions').mockResolvedValue({ ...page(), summary: { failed: 0, mismatch: 0 } } as DeviceVersionPage);
    const alarms = vi.spyOn(api, 'alarms').mockResolvedValue(page<Alarm>([{
      id: 42, sourceId: 'lower-deep', kind: 'source.connection', severity: 'critical', state: 'Open',
      message: '串口通信链路中断', occurrences: 3, openedAt: '2026-10-22T01:00:00Z', updatedAt: '2026-10-22T01:05:00Z', revision: 1,
    }], 1, 1));
    vi.spyOn(api, 'sourceEvents').mockResolvedValue(page());
    vi.spyOn(api, 'managementAudit').mockResolvedValue(page());
    render(<QueryClientProvider client={client}><MemoryRouter initialEntries={['/operations?source=lower-deep']}><OperationsPage /></MemoryRouter></QueryClientProvider>);
    await waitFor(() => expect(alarms).toHaveBeenCalledWith(expect.objectContaining({ sourceId: 'lower-deep' })));
    expect(screen.getByRole('combobox', { name: /来源/ })).toHaveValue('lower-deep');
    const row = within(await screen.findByRole('row', { name: /串口通信链路中断/ }));
    expect(row.getByRole('link', { name: '异常点位' })).toHaveAttribute('href', '/points?source=lower-deep&quality=bad');
    expect(row.getByRole('link', { name: '下级日志' })).toHaveAttribute('href', '/lower-logs?source=lower-deep');
    expect(row.getByRole('link', { name: '下级运维' })).toHaveAttribute('href', '/sources?operations=lower-deep');
    expect(row.getByRole('link', { name: '串口通信' })).toHaveAttribute('href', '/communication?source=lower-deep');
    expect(row.getByRole('button', { name: '复制告警编号' })).toHaveAttribute('title', expect.stringContaining('42'));
  });

  it('supports two-step batch acknowledge and retains failed 409 selections with an error summary', async () => {
    client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
    vi.spyOn(api, 'sources').mockResolvedValue([]);
    vi.spyOn(api, 'overview').mockResolvedValue(normalizeOverview({ unacknowledged_alarms: 2, open_alarms: 2 }));
    vi.spyOn(api, 'deviceVersions').mockResolvedValue({ ...page(), summary: { failed: 0, mismatch: 0 } } as DeviceVersionPage);
    let currentAlarms: Alarm[] = [
      {
        id: 101, sourceId: 'src-a', kind: 'source.connection', severity: 'critical', state: 'Open',
        message: '主链路中断', occurrences: 2, openedAt: '2026-10-22T01:00:00Z', updatedAt: '2026-10-22T01:02:00Z', revision: 3,
      },
      {
        id: 102, sourceId: 'src-b', kind: 'source.subscription', severity: 'warning', state: 'Open',
        message: '订阅创建超时', occurrences: 1, openedAt: '2026-10-22T01:03:00Z', updatedAt: '2026-10-22T01:04:00Z', revision: 5,
      },
    ];
    vi.spyOn(api, 'alarms').mockImplementation(async () => page<Alarm>(currentAlarms, currentAlarms.length, 1));
    vi.spyOn(api, 'sourceEvents').mockResolvedValue(page());
    vi.spyOn(api, 'managementAudit').mockResolvedValue(page());
    const ackSpy = vi.spyOn(api, 'acknowledgeAlarm').mockImplementation(async (id, revision) => {
      if (id === 101) {
        currentAlarms = currentAlarms.map((item) =>
          item.id === 101 ? { ...item, acknowledgedAt: '2026-10-22T01:10:00Z', acknowledgedBy: 'admin', revision: revision + 1 } : item,
        );
        return currentAlarms[0];
      }
      throw new ApiError(409, { message: '版本冲突，告警已被他人更新' }, '冲突');
    });

    const user = userEvent.setup();
    render(<QueryClientProvider client={client}><MemoryRouter initialEntries={['/operations']}><OperationsPage /></MemoryRouter></QueryClientProvider>);

    await screen.findByText('主链路中断');
    await user.click(screen.getByRole('checkbox', { name: '选择告警 #101' }));
    await user.click(screen.getByRole('checkbox', { name: '选择告警 #102' }));
    await user.click(screen.getByRole('button', { name: '批量确认 (2)' }));

    const confirmButton = screen.getByRole('button', { name: '确认提交（含 1 条严重未恢复）' });
    await user.click(confirmButton);

    await waitFor(() => expect(ackSpy).toHaveBeenCalledTimes(2));
    expect(ackSpy).toHaveBeenNthCalledWith(1, 101, 3);
    expect(ackSpy).toHaveBeenNthCalledWith(2, 102, 5);

    const alert = await screen.findByRole('alert');
    expect(alert).toHaveTextContent('#102：版本冲突，告警已被他人更新');
    await waitFor(() => expect(screen.getByRole('checkbox', { name: '选择告警 #101' })).toBeDisabled());
    expect(screen.getByRole('checkbox', { name: '选择告警 #102' })).toBeChecked();

    await user.selectOptions(screen.getByRole('combobox', { name: '告警状态' }), 'all');
    await waitFor(() => expect(screen.queryByRole('alert')).not.toBeInTheDocument());
  });

  it('opens the overlay audit drawer with correlated timestamps and JSON, and closes it on filter changes', async () => {
    client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
    vi.spyOn(api, 'sources').mockResolvedValue([]);
    vi.spyOn(api, 'overview').mockResolvedValue(normalizeOverview({}));
    vi.spyOn(api, 'deviceVersions').mockResolvedValue({ ...page(), summary: { failed: 0, mismatch: 0 } } as DeviceVersionPage);
    vi.spyOn(api, 'alarms').mockResolvedValue(page());
    vi.spyOn(api, 'sourceEvents').mockResolvedValue(page());
    vi.spyOn(api, 'managementAudit').mockResolvedValue(page<ManagementAudit>([
      {
        id: 11, kind: 'source.operation.requested', actor: 'operator', target: 'rcd-1', revision: 4,
        occurredAt: '2026-10-22T01:00:00Z',
        details: { operation_id: 'op-99', action: 'set_logging_level', log_level: 'debug' },
      },
      {
        id: 12, kind: 'source.operation.completed', actor: 'operator', target: 'rcd-1', revision: 4,
        occurredAt: '2026-10-22T01:00:02Z',
        details: { operation_id: 'op-99', action: 'set_logging_level', outcome: 'success', duration_ms: 120 },
      },
    ], 2, 1));

    const user = userEvent.setup();
    render(<QueryClientProvider client={client}><MemoryRouter initialEntries={['/operations?tab=audit&range=all']}><OperationsPage /></MemoryRouter></QueryClientProvider>);

    await screen.findByText('调整日志等级');
    await user.click(screen.getByRole('button', { name: '查看 JSON' }));

    const drawer = screen.getByRole('dialog', { name: '审计技术明细' });
    expect(within(drawer).getByText('op-99')).toBeInTheDocument();
    expect(within(drawer).getByText('请求时间')).toBeInTheDocument();
    expect(within(drawer).getByText('完成时间')).toBeInTheDocument();
    expect(within(drawer).getByText(/"log_level": "debug"/)).toBeInTheDocument();

    await user.selectOptions(screen.getByRole('combobox', { name: '时间范围' }), '24h');
    await waitFor(() => expect(screen.queryByRole('dialog', { name: '审计技术明细' })).not.toBeInTheDocument());
  });
});
