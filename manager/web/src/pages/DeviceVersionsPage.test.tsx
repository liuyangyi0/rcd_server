import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router-dom';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { api } from '../api/client';
import { operationsApi, type AcquisitionSnapshot } from '../api/operations';
import { queryKeys } from '../api/queries';
import type { DeviceVersion, DeviceVersionPage, Source } from '../api/types';
import * as downloadLib from '../lib/download';
import DeviceVersionsPage from './DeviceVersionsPage';

const source: Source = { id: 'lower-a', name: '下级 A', groupId: 'g1', endpoint: '', securityPolicy: 'None', securityMode: 'None', hasPassword: false, enabled: true, connectionState: 'Connected', sessionState: 'Active', subscriptionState: 'Active', catalogState: 'Ready', reconnectCount: 0, monitoredCount: 2, goodPoints: 2, badPoints: 0, totalPoints: 2, revision: 7 };
const rows: DeviceVersion[] = [
  { sourceId: 'lower-a', sourceName: '下级 A', sourceRevision: 7, rcdSoftwareVersion: '0.2.0', rcdBuildCommit: 'abc12345', portId: '/dev/ttyWCH0', portName: 'ttyWCH0', deviceId: '12', deviceName: '站点 12', configuredModuleType: 'domestic', detectedModuleType: 'domestic', typeMismatch: false, communicationModuleVersion: 'V1.4', communicationModuleVersionRaw: 0x0104, plcVersion: 'V0.5', plcVersionRaw: 5, versionPayload: '01 04 00 05', versionState: 'success', lastVersionAttemptAt: '2026-09-01T00:00:00Z', lastVersionSuccessAt: '2026-09-01T00:00:00Z', stationRevision: '1', versionSupported: true, sourceOnline: true, cached: false, stale: false, portEnabled: true, portAppliedEnabled: true, portOpen: true, deviceReadEnabled: true, appliedDeviceReadEnabled: true, communicationOK: true, controlPending: false, pendingCommands: 0 },
  { sourceId: 'lower-a', sourceName: '下级 A', sourceRevision: 7, rcdSoftwareVersion: '0.2.0', rcdBuildCommit: 'abc12345', portId: '/dev/ttyWCH0', portName: 'ttyWCH0', deviceId: '14', deviceName: '站点 14', configuredModuleType: 'unknown', detectedModuleType: 'unknown', typeMismatch: false, versionState: 'never_queried', stationRevision: '1', versionSupported: true, sourceOnline: true, cached: false, stale: false, portEnabled: true, portAppliedEnabled: true, portOpen: true, deviceReadEnabled: true, appliedDeviceReadEnabled: true, communicationOK: true, controlPending: false, pendingCommands: 0 },
];
const versionPage: DeviceVersionPage = { items: rows, page: 1, pageSize: 50, total: 2, summary: { total: 2, domestic: 1, legacyRussian: 0, unknown: 1, mismatch: 0, failed: 0, offlineCached: 0, lowerSoftwareVersions: [{ softwareVersion: '0.2.0', buildCommit: 'abc12345', sourceCount: 1 }] } };
let client: QueryClient;

function setup(page = versionPage) {
  client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
  vi.spyOn(api, 'deviceVersions').mockResolvedValue(page);
  vi.spyOn(api, 'sources').mockResolvedValue([source]);
  vi.spyOn(api, 'sourceTopology').mockResolvedValue({ sourceId: source.id, groupId: 'g1', supported: true, catalogState: 'Ready', revision: 1, schemaVersion: 1, ports: [{ portId: '/dev/ttyWCH7', portName: '另一页的串口', sendNodeId: '', sendMethodId: '', pointCount: 1, devices: [] }], calculationCount: 0, crossDeviceCalculationCount: 0, unassignedPointCount: 0 });
  render(<QueryClientProvider client={client}><MemoryRouter initialEntries={['/device-versions']}><DeviceVersionsPage /></MemoryRouter></QueryClientProvider>);
  return userEvent.setup();
}

afterEach(() => { client?.clear(); vi.restoreAllMocks(); vi.unstubAllGlobals(); });

describe('device version inventory', () => {
  it('keeps a failed-refresh snapshot visible and locks every station action until a successful refresh', async () => {
    const fetchMock = vi.fn(); vi.stubGlobal('fetch', fetchMock);
    const user = setup();
    await screen.findByRole('row', { name: /站点 12/ });
    await user.click(screen.getByRole('checkbox', { name: '选择当前页全部站点' }));
    expect(screen.getByRole('button', { name: '批量设置类型' })).toBeEnabled();
    vi.mocked(api.deviceVersions).mockRejectedValue(new Error('版本读取中断'));
    await user.click(screen.getByRole('button', { name: '刷新' }));
    await screen.findByText('版本列表刷新失败，保留上次成功快照');
    const row = within(screen.getByRole('row', { name: /站点 12/ }));
    expect(row.getByText('V1.4')).toBeInTheDocument();
    expect(row.getByText('版本有效')).toBeInTheDocument();
    expect(screen.getByText(/版本列表最近成功读取/)).toHaveTextContent('上次成功快照，不代表当前在线状态');
    expect(screen.getByRole('checkbox', { name: '选择当前页全部站点' })).toBeDisabled();
    expect(row.getByRole('checkbox')).toBeDisabled();
    expect(row.getByRole('button', { name: '设置类型' })).toBeDisabled();
    expect(row.getByRole('button', { name: '查询版本' })).toBeDisabled();
    expect(screen.getByRole('button', { name: '批量设置类型' })).toBeDisabled();
    expect(screen.getByRole('button', { name: '查询国产版本' })).toBeDisabled();
    expect(screen.getByRole('button', { name: '导出当前页 CSV' })).toBeEnabled();
    expect(fetchMock).not.toHaveBeenCalled();
    vi.mocked(api.deviceVersions).mockResolvedValue(versionPage);
    await user.click(screen.getByRole('button', { name: '刷新' }));
    await waitFor(() => expect(row.getByRole('button', { name: '查询版本' })).toBeEnabled());
    expect(screen.getByRole('checkbox', { name: '选择当前页全部站点' })).toBeEnabled();
    await waitFor(() => expect(screen.queryByText('版本列表刷新失败，保留上次成功快照')).not.toBeInTheDocument());
    expect(screen.getByText(/版本列表最近成功读取/)).not.toHaveTextContent('上次成功快照');
  });

  it.each(['query', 'set_type'] as const)('invalidates an open %s confirmation after a failed read and requires reopening the latest target', async (action) => {
    const result = { source_id: source.id, source_revision: source.revision, schema_version: 1, revision: 'runtime-2', station_revision: '3', ports: [{ port_id: rows[0].portId, port_name: rows[0].portName, enabled: true, applied_enabled: true, open: true, devices: [{ device_id: rows[0].deviceId, name: rows[0].deviceName, configured_module_type: 'domestic' as const, read_enabled: true, applied_read_enabled: true, communication_ok: true, version_state: 'success' }] }] };
    const write = action === 'query' ? vi.spyOn(operationsApi, 'queryDeviceVersion').mockResolvedValue(result) : vi.spyOn(operationsApi, 'deviceModuleType').mockResolvedValue(result);
    const user = setup();
    const row = within(await screen.findByRole('row', { name: /站点 12/ }));
    const open = async () => {
      await user.click(row.getByRole('button', { name: action === 'query' ? '查询版本' : '设置类型' }));
      await user.click(screen.getByRole('checkbox', { name: action === 'query' ? '我确认对所选国产站点发送版本查询' : '我确认这些站点为国产模块，并允许下级发送一次版本请求' }));
    };
    const submitName = action === 'query' ? '开始查询' : '确认保存';
    await open(); expect(screen.getByRole('button', { name: submitName })).toBeEnabled();
    vi.mocked(api.deviceVersions).mockRejectedValue(new Error('版本列表暂不可用'));
    await act(async () => { await client.invalidateQueries({ queryKey: queryKeys.allDeviceVersions }); });
    await waitFor(() => expect(screen.getByRole('button', { name: submitName })).toBeDisabled());
    expect(screen.getByText(/原确认已失效/)).toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: submitName }));
    expect(write).not.toHaveBeenCalled();
    vi.mocked(api.deviceVersions).mockResolvedValue({ ...versionPage, items: rows.map((entry) => ({ ...entry, stationRevision: '2' })) });
    await act(async () => { await client.invalidateQueries({ queryKey: queryKeys.allDeviceVersions }); });
    await waitFor(() => expect(screen.getByRole('button', { name: submitName })).toBeDisabled());
    await user.click(screen.getByRole('button', { name: '取消' }));
    await open(); await user.click(screen.getByRole('button', { name: submitName }));
    await waitFor(() => expect(write).toHaveBeenCalledTimes(1));
    expect(write.mock.calls[0].slice(0, 4)).toEqual([{ id: source.id, revision: source.revision }, '2', rows[0].portId, rows[0].deviceId]);
  });

  it.each(['query', 'set_type'] as const)('never revives an invalidated %s batch after reads recover before its first request completes', async (action) => {
    const inventory = { ...versionPage, items: rows.map((row) => ({ ...row, configuredModuleType: 'domestic' as const })) };
    const result: AcquisitionSnapshot = { source_id: source.id, source_revision: source.revision, schema_version: 1, revision: 'runtime-2', station_revision: '2', ports: [{ port_id: rows[0].portId, port_name: rows[0].portName, enabled: true, applied_enabled: true, open: true, devices: rows.map((row) => ({ device_id: row.deviceId, name: row.deviceName, configured_module_type: 'domestic' as const, read_enabled: true, applied_read_enabled: true, communication_ok: true, version_state: 'success' })) }] };
    let finishFirst!: (value: AcquisitionSnapshot) => void;
    const write = action === 'query' ? vi.spyOn(operationsApi, 'queryDeviceVersion') : vi.spyOn(operationsApi, 'deviceModuleType');
    write.mockImplementationOnce(() => new Promise<AcquisitionSnapshot>((resolve) => { finishFirst = resolve; })).mockResolvedValue({ ...result, station_revision: '10' });
    const user = setup(inventory);
    await screen.findByRole('row', { name: /站点 12/ });
    const startBatch = async () => {
      await user.click(screen.getByRole('checkbox', { name: '选择当前页全部站点' }));
      await user.click(screen.getByRole('button', { name: action === 'query' ? '查询国产版本 (2)' : '批量设置类型' }));
      if (action === 'query') await user.click(screen.getByRole('checkbox', { name: '我确认对所选国产站点发送版本查询' }));
      else await user.selectOptions(screen.getByRole('combobox', { name: '模块类型' }), 'legacy_russian');
      await user.click(screen.getByRole('button', { name: action === 'query' ? '开始查询' : '确认保存' }));
    };
    await startBatch();
    await waitFor(() => expect(write).toHaveBeenCalledTimes(1));
    vi.mocked(api.deviceVersions).mockRejectedValue(new Error('批次核对读取失败'));
    await act(async () => { await client.invalidateQueries({ queryKey: queryKeys.allDeviceVersions }); });
    await screen.findByText('版本列表刷新失败，保留上次成功快照');
    vi.mocked(api.deviceVersions).mockResolvedValue({ ...inventory, items: inventory.items.map((row) => ({ ...row, stationRevision: '9' })) });
    await act(async () => { await client.invalidateQueries({ queryKey: queryKeys.allDeviceVersions }); });
    await waitFor(() => expect(screen.queryByText('版本列表刷新失败，保留上次成功快照')).not.toBeInTheDocument());
    await act(async () => { finishFirst(result); });
    await screen.findByText('版本列表读取失败，未继续提交；请刷新后重新核对目标');
    await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument());
    expect(write).toHaveBeenCalledTimes(1);
    expect(within(screen.getByRole('row', { name: /站点 14/ })).getByText('版本列表读取失败，未继续提交；请刷新后重新核对目标')).toBeInTheDocument();
    await startBatch();
    await waitFor(() => expect(write).toHaveBeenCalledTimes(3));
    expect(write.mock.calls[1][1]).toBe('9');
  });

  it('does not rebase and repeat a confirmed station write after a revision conflict', async () => {
    const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } });
    const snapshot = { source_id: 'lower-a', source_revision: 7, schema_version: 1, revision: '1', station_revision: '2', status: 'Applied', ports: [{ port_id: '/dev/ttyWCH0', devices: [{ device_id: '14', configured_module_type: 'legacy_russian' }] }] };
    let writes = 0;
    const fetchMock = vi.fn().mockImplementation((_url: string, init?: RequestInit) => {
      if (init?.method === 'PUT' && ++writes === 1) return Promise.resolve(json({ error: { code: 'revision_conflict', message: 'station revision changed' } }, 409));
      return Promise.resolve(json(snapshot));
    });
    vi.stubGlobal('fetch', fetchMock);
    const user = setup();
    const row = within(await screen.findByRole('row', { name: /站点 14/ }));
    await user.click(row.getByRole('button', { name: '设置类型' }));
    await user.selectOptions(screen.getByRole('combobox', { name: '模块类型' }), 'domestic');
    await user.click(screen.getByText('我确认这些站点为国产模块，并允许下级发送一次版本请求'));
    await user.click(screen.getByRole('button', { name: '确认保存' }));
    await screen.findByText(/操作冲突，请刷新并重新核对目标；未自动重试/);
    expect(fetchMock).toHaveBeenCalledOnce();
    expect(writes).toBe(1);
  });

  it('uses only the previous confirmed batch result revision for the next station', async () => {
    let revision = 1;
    const fetchMock = vi.fn().mockImplementation(() => Promise.resolve(new Response(JSON.stringify({ source_id: 'lower-a', source_revision: 7, schema_version: 1, revision: '1', station_revision: String(++revision), status: 'Applied', ports: [{ port_id: '/dev/ttyWCH0', devices: rows.map((row) => ({ device_id: row.deviceId, configured_module_type: 'legacy_russian' })) }] }), { status: 200, headers: { 'Content-Type': 'application/json' } })));
    vi.stubGlobal('fetch', fetchMock);
    const user = setup();
    await screen.findByRole('row', { name: /站点 14/ });
    await user.click(screen.getByRole('checkbox', { name: '选择当前页全部站点' }));
    await user.click(screen.getByRole('button', { name: '批量设置类型' }));
    await user.selectOptions(screen.getByRole('combobox', { name: '模块类型' }), 'legacy_russian');
    await user.click(screen.getByRole('button', { name: '确认保存' }));
    await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2));
    expect(fetchMock.mock.calls.map(([, init]) => JSON.parse(String((init as RequestInit).body)))).toMatchObject([
      { device_id: '12', station_revision: '1', module_type: 'legacy_russian' },
      { device_id: '14', station_revision: '2', module_type: 'legacy_russian' },
    ]);
  });

  it('does not claim version success when the response omits the target station', async () => {
    const fetchMock = vi.fn().mockResolvedValue(new Response(JSON.stringify({ source_id: 'lower-a', source_revision: 7, schema_version: 1, revision: '1', station_revision: '2', status: 'Applied', ports: [] }), { status: 200, headers: { 'Content-Type': 'application/json' } }));
    vi.stubGlobal('fetch', fetchMock);
    const user = setup();
    const row = within(await screen.findByRole('row', { name: /站点 12/ }));
    await user.click(row.getByRole('button', { name: '查询版本' }));
    await user.click(screen.getByRole('checkbox', { name: '我确认对所选国产站点发送版本查询' }));
    await user.click(screen.getByRole('button', { name: '开始查询' }));
    expect(await screen.findByText(/下级响应缺少目标站点，结果待确认/)).toBeInTheDocument();
    expect(screen.queryByText('版本查询完成')).not.toBeInTheDocument();
    expect(fetchMock).toHaveBeenCalledOnce();
  });

  it('does not leave writable rows from a previous filter visible while the next inventory loads', async () => {
    const user = setup();
    await screen.findByRole('row', { name: /站点 12/ });
    vi.mocked(api.deviceVersions).mockReturnValue(new Promise<DeviceVersionPage>(() => undefined));
    await user.selectOptions(screen.getByRole('combobox', { name: /^状态/ }), 'failed');
    await screen.findByText('正在读取全部下级设备版本…');
    expect(screen.queryByRole('row', { name: /站点 12/ })).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '设置类型' })).not.toBeInTheDocument();
  });

  it('shows raw versions, configured type, and summary independently from OPC routing', async () => {
    setup();
    await screen.findByRole('table');
    expect(await screen.findByRole('option', { name: '另一页的串口' })).toBeInTheDocument();
    expect(screen.getByText('设备总数').parentElement).toHaveTextContent('2');
    const row = within(screen.getByRole('row', { name: /站点 12/ }));
    expect(row.getByText('V1.4')).toBeInTheDocument();
    expect(row.getByText('0x0104')).toBeInTheDocument();
    expect(row.getByText('V0.5')).toBeInTheDocument();
    expect(row.getByText('版本有效')).toBeInTheDocument();
    const softwareSummary = screen.getByRole('region', { name: '下级软件版本' });
    expect(softwareSummary).toHaveTextContent('0.2.0');
    expect(softwareSummary).toHaveTextContent('1 个来源');
  });

  it('requires explicit domestic confirmation and sends both revision scopes', async () => {
    const fetchMock = vi.fn().mockResolvedValue(new Response(JSON.stringify({ source_id: 'lower-a', source_revision: 7, schema_version: 1, revision: '2', station_revision: '2', status: 'Applied', station_operation_revision: '2', ports: [{ port_id: '/dev/ttyWCH0', devices: [{ device_id: '14', configured_module_type: 'domestic', detected_module_type: 'unknown', version_state: 'waiting' }] }] }), { status: 200, headers: { 'Content-Type': 'application/json' } }));
    vi.stubGlobal('fetch', fetchMock);
    const user = setup();
    const row = within(await screen.findByRole('row', { name: /站点 14/ }));
    expect(row.getByRole('button', { name: '查询版本' })).toBeDisabled();
    await user.click(row.getByRole('button', { name: '设置类型' }));
    await user.selectOptions(screen.getByRole('combobox', { name: '模块类型' }), 'domestic');
    expect(screen.getByRole('button', { name: '确认保存' })).toBeDisabled();
    await user.click(screen.getByText('我确认这些站点为国产模块，并允许下级发送一次版本请求'));
    await user.click(screen.getByRole('button', { name: '确认保存' }));
    await waitFor(() => expect(fetchMock).toHaveBeenCalledOnce());
    const [url, init] = fetchMock.mock.calls[0] as [string, RequestInit];
    expect(url).toBe('/api/v1/sources/lower-a/operations/device-module-type');
    expect(init.headers).toMatchObject({ 'If-Match': '"1"' });
    expect(JSON.parse(String(init.body))).toEqual({ source_revision: 7, station_revision: '1', port_id: '/dev/ttyWCH0', device_id: '14', module_type: 'domestic' });
  });

  it('shows old lower servers as unsupported and never opens a write dialog', async () => {
    const unsupported = { ...rows[1], stationRevision: '', versionSupported: false, versionState: 'unsupported' };
    setup({ items: [unsupported], page: 1, pageSize: 50, total: 1, summary: { ...versionPage.summary, total: 1, unknown: 1, domestic: 0 } });
    const row = within(await screen.findByRole('row', { name: /站点 14/ }));
    expect(row.getByText('下级版本功能不支持')).toBeInTheDocument();
    expect(row.getByRole('checkbox')).toBeDisabled();
    expect(row.getByRole('button', { name: '设置类型' })).toBeDisabled();
    expect(row.getByRole('button', { name: '查询版本' })).toBeDisabled();
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
  });

  it('distinguishes a supported lower waiting for its first revision from an unsupported lower', async () => {
    const waiting = { ...rows[1], stationRevision: '', versionSupported: true, versionState: 'waiting' };
    setup({ items: [waiting], page: 1, pageSize: 50, total: 1, summary: { ...versionPage.summary, total: 1, unknown: 1, domestic: 0 } });
    const row = within(await screen.findByRole('row', { name: /站点 14/ }));
    expect(row.getByText('等待版本状态')).toBeInTheDocument();
    expect(row.queryByText('下级版本功能不支持')).not.toBeInTheDocument();
    expect(row.getByRole('button', { name: '设置类型' })).toHaveAttribute('title', '等待下级返回站点版本状态');
  });

  it('disables batch selection for offline sources and exports detected unknown as 未检测 in CSV', async () => {
    const offlineRow = { ...rows[1], deviceId: '15', deviceName: '离线站点 15', sourceOnline: false, cached: true };
    const csvSpy = vi.spyOn(downloadLib, 'downloadCsv').mockImplementation(() => undefined);
    const user = setup({ items: [rows[0], rows[1], offlineRow], page: 1, pageSize: 50, total: 3, summary: { ...versionPage.summary, total: 3, offlineCached: 1 } });
    const offlineTr = within(await screen.findByRole('row', { name: /离线站点 15/ }));
    expect(offlineTr.getByRole('checkbox')).toBeDisabled();
    expect(offlineTr.getByRole('checkbox')).toHaveAttribute('title', '下级来源离线');
    await user.click(screen.getByRole('checkbox', { name: '选择当前页全部站点' }));
    expect(screen.getByText(/已选择/)).toHaveTextContent('2');
    await user.click(screen.getByRole('button', { name: '导出当前页 CSV' }));
    expect(csvSpy).toHaveBeenCalledOnce();
    const [, exportedRows] = csvSpy.mock.calls[0];
    // row[1] has configured='unknown', detected='unknown' -> '未配置', '未检测'
    expect(exportedRows[2][5]).toBe('未配置');
    expect(exportedRows[2][6]).toBe('未检测');
  });

  it('blocks batch submit when selected rows of the same source have mismatched stationRevision', async () => {
    const page1: DeviceVersionPage = { items: [rows[0]], page: 1, pageSize: 50, total: 100, summary: versionPage.summary };
    const page2: DeviceVersionPage = { items: [{ ...rows[1], stationRevision: '2' }], page: 2, pageSize: 50, total: 100, summary: versionPage.summary };
    client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
    vi.spyOn(api, 'deviceVersions').mockImplementation(async (params) => (params.page === 2 ? page2 : page1));
    vi.spyOn(api, 'sources').mockResolvedValue([source]);
    vi.spyOn(api, 'sourceTopology').mockResolvedValue({ sourceId: source.id, groupId: 'g1', supported: true, catalogState: 'Ready', revision: 1, schemaVersion: 1, ports: [], calculationCount: 0, crossDeviceCalculationCount: 0, unassignedPointCount: 0 });
    const write = vi.spyOn(operationsApi, 'deviceModuleType');
    render(<QueryClientProvider client={client}><MemoryRouter initialEntries={['/device-versions']}><DeviceVersionsPage /></MemoryRouter></QueryClientProvider>);
    const user = userEvent.setup();
    await user.click(within(await screen.findByRole('row', { name: /站点 12/ })).getByRole('checkbox'));
    await user.click(screen.getByRole('button', { name: '下一页' }));
    await user.click(within(await screen.findByRole('row', { name: /站点 14/ })).getByRole('checkbox'));
    await user.click(screen.getByRole('button', { name: '批量设置类型' }));
    await user.selectOptions(screen.getByRole('combobox', { name: '模块类型' }), 'legacy_russian');
    expect(screen.getByText(/对应不同配置版本，无法合并批量提交/)).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '确认保存' })).toBeDisabled();
    expect(write).not.toHaveBeenCalled();
  });

  it('adds a contextual operations link for abnormal device versions', async () => {
    const failedRow: DeviceVersion = { ...rows[0], deviceId: '16', deviceName: '异常站点 16', versionState: 'failed', lastVersionError: 'timeout' };
    setup({ items: [rows[0], failedRow], page: 1, pageSize: 50, total: 2, summary: { ...versionPage.summary, failed: 1 } });
    const healthyTr = within(await screen.findByRole('row', { name: /站点 12/ }));
    expect(healthyTr.queryByRole('link', { name: '下级运维' })).not.toBeInTheDocument();
    const failedTr = within(screen.getByRole('row', { name: /异常站点 16/ }));
    expect(failedTr.getByRole('link', { name: '下级运维' })).toHaveAttribute('href', '/sources?operations=lower-a');
  });

  it('toggles filters via KPI summary buttons and disables them when snapshot refresh fails', async () => {
    const user = setup();
    await screen.findByRole('row', { name: /站点 12/ });
    const domesticBtn = screen.getByRole('button', { name: /国产配置/ });
    expect(domesticBtn).toHaveAttribute('aria-pressed', 'false');
    await user.click(domesticBtn);
    await waitFor(() => expect(domesticBtn).toHaveAttribute('aria-pressed', 'true'));
    await waitFor(() => expect(vi.mocked(api.deviceVersions)).toHaveBeenLastCalledWith(
      expect.objectContaining({ moduleType: 'domestic' }),
      expect.any(AbortSignal),
    ));
    vi.mocked(api.deviceVersions).mockRejectedValue(new Error('刷新中断'));
    await user.click(screen.getByRole('button', { name: '刷新' }));
    await screen.findByText('版本列表刷新失败，保留上次成功快照');
    expect(screen.getByRole('button', { name: /国产配置/ })).toBeDisabled();
    expect(screen.getByRole('button', { name: /设备总数/ })).toBeDisabled();
  });

  it('keeps non-domestic rows quiet without inline disabled reason while showing runtime serial blockers on domestic online rows', async () => {
    const russianRow: DeviceVersion = { ...rows[1], deviceId: '18', deviceName: '俄供站点 18', configuredModuleType: 'legacy_russian', versionState: 'never_queried' };
    const blockedDomestic: DeviceVersion = { ...rows[0], deviceId: '19', deviceName: '停用串口站点 19', portEnabled: false };
    setup({ items: [russianRow, blockedDomestic], page: 1, pageSize: 50, total: 2, summary: { ...versionPage.summary, total: 2, domestic: 1, legacyRussian: 1, unknown: 0 } });
    const russianTr = within(await screen.findByRole('row', { name: /俄供站点 18/ }));
    expect(russianTr.getByRole('button', { name: '查询版本' })).toHaveAttribute('title', '必须先将站点明确配置为国产模块');
    expect(russianTr.queryByText('必须先将站点明确配置为国产模块')).not.toBeInTheDocument();
    const blockedTr = within(screen.getByRole('row', { name: /停用串口站点 19/ }));
    expect(blockedTr.getByText('串口已停用')).toBeInTheDocument();
  });

  it('applies bad/warning row severity classes accurately without flagging unsupported legacy lowers', async () => {
    const mismatchRow: DeviceVersion = { ...rows[0], deviceId: '20', deviceName: '不一致站点 20', typeMismatch: true };
    const commWarningRow: DeviceVersion = { ...rows[0], deviceId: '21', deviceName: '通信未确认站点 21', communicationOK: false };
    const unsupportedRow: DeviceVersion = { ...rows[1], deviceId: '22', deviceName: '旧版不支持站点 22', stationRevision: '', versionSupported: false, communicationOK: false, versionState: 'unsupported' };
    setup({ items: [mismatchRow, commWarningRow, unsupportedRow], page: 1, pageSize: 50, total: 3, summary: { ...versionPage.summary, total: 3, mismatch: 1 } });
    const mismatchTr = await screen.findByRole('row', { name: /不一致站点 20/ });
    expect(mismatchTr).toHaveClass('health-row-bad');
    const commTr = screen.getByRole('row', { name: /通信未确认站点 21/ });
    expect(commTr).toHaveClass('health-row-warning');
    const unsupportedTr = screen.getByRole('row', { name: /旧版不支持站点 22/ });
    expect(unsupportedTr).not.toHaveClass('health-row-warning');
    expect(unsupportedTr).not.toHaveClass('health-row-bad');
  });
});
