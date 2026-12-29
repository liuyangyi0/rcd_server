import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router-dom';
import { afterEach, expect, it, vi } from 'vitest';
import { api, type FleetStatusResponse } from '../api/client';
import { queryKeys } from '../api/queries';
import type { Group, Source } from '../api/types';
import SourcesPage from './SourcesPage';

vi.mock('../features/operations/SourceOperationsDrawer', () => ({
  default: ({ source, loggingRevision, initialTab, onClose }: { source: Source; loggingRevision?: string; initialTab?: string; onClose: () => void }) =>
    <button type="button" onClick={onClose}>{source.id} · {loggingRevision ?? initialTab ?? '默认标签'}</button>,
}));

const source: Source = { id: 'rcd-46', name: 'RCD 46 (192.168.10.46)', groupId: 'serial-acquisition', endpoint: 'opc.tcp://192.168.10.46:4841',
  securityPolicy: 'None', securityMode: 'None', hasPassword: false, enabled: true, connectionState: 'Connected', sessionState: 'Active', subscriptionState: 'Active',
  catalogState: 'Ready', reconnectCount: 3, monitoredCount: 1, goodPoints: 1, badPoints: 0, totalPoints: 1, revision: 2 };
const defaultGroup: Group = { id: 'serial-acquisition', name: '串口采集', defaultSourceId: '', selectionRevision: 1, sourceCount: 1, goodPoints: 1, badPoints: 0, totalPoints: 1, pendingCommandCount: 0, status: 'good' };
const emptyFleet: FleetStatusResponse = { enabled: false, platform_url: '', sources: [] };
let client: QueryClient;
afterEach(() => { client?.clear(); vi.restoreAllMocks(); });
function setup(
  value: Source | Source[] = source,
  entry = '/sources',
  groups: Group[] = [],
  fleet: FleetStatusResponse = emptyFleet,
) {
  const list = Array.isArray(value) ? value : [value];
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  vi.spyOn(api, 'sources').mockResolvedValue(list);
  vi.spyOn(api, 'groups').mockResolvedValue(groups);
  vi.spyOn(api, 'fleetStatus').mockResolvedValue(fleet);
  render(<QueryClientProvider client={client}><MemoryRouter initialEntries={[entry]}><SourcesPage /></MemoryRouter></QueryClientProvider>);
  return { client };
}

it('shows the machine display name, stable ID, folded endpoint/reconnect info, and contextual links', async () => {
  setup();
  expect(await screen.findByText(source.name)).toBeInTheDocument();
  expect(screen.getByText(source.id, { exact: true })).toBeInTheDocument();
  expect(screen.getByText(source.endpoint)).toBeInTheDocument();
  expect(screen.getByRole('button', { name: '复制地址' })).toBeInTheDocument();
  expect(screen.getByText(/本次重连 3 次/)).toBeInTheDocument();
  expect(screen.getByRole('link', { name: '下级日志' })).toHaveAttribute('href', '/lower-logs?source=rcd-46');
  expect(screen.getByRole('link', { name: '串口通信' })).toHaveAttribute('href', '/communication?source=rcd-46');

  const user = userEvent.setup();
  await user.type(screen.getByPlaceholderText('搜索名称、Source ID、Endpoint 或分组'), 'RCD 46');
  expect(screen.getByText(source.name)).toBeInTheDocument();
  expect(screen.getByRole('button', { name: '编辑 rcd-46' })).toBeInTheDocument();
  await user.click(screen.getByRole('button', { name: '清除搜索' }));
  expect(screen.getByPlaceholderText('搜索名称、Source ID、Endpoint 或分组')).toHaveValue('');
});

it('falls back to the stable ID when no display name is configured', async () => {
  setup({ ...source, name: '' });
  expect(await screen.findByText(source.id, { exact: true })).toBeInTheDocument();
});

it('guards reconnecting an online/enabled source behind a confirmation modal and uses live revision', async () => {
  const restart = vi.spyOn(api, 'restartSource').mockResolvedValue(source);
  const user = userEvent.setup();
  const { client: queryClient } = setup();
  await user.click(await screen.findByRole('button', { name: '重新连接并发现目录 rcd-46' }));
  const dialog = screen.getByRole('dialog');
  expect(within(dialog).getByText(/将断开并重新建立下级来源/)).toBeInTheDocument();
  expect(restart).not.toHaveBeenCalled();

  await user.click(within(dialog).getByRole('button', { name: '取消' }));
  expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
  expect(restart).not.toHaveBeenCalled();

  await user.click(screen.getByRole('button', { name: '重新连接并发现目录 rcd-46' }));
  // Live SSE update increments source revision while modal is open.
  act(() => {
    queryClient.setQueryData(queryKeys.sources(), [{ ...source, revision: 5 }]);
  });
  await user.click(within(screen.getByRole('dialog')).getByRole('button', { name: '确认重连' }));
  await waitFor(() => expect(restart).toHaveBeenCalledWith('rcd-46', 5, true));
});

it('hides communication jump and disables reconnect button with tooltip for a disabled source', async () => {
  const disabledSource = { ...source, enabled: false, connectionState: 'Disconnected' };
  const restart = vi.spyOn(api, 'restartSource').mockResolvedValue(disabledSource);
  setup(disabledSource);
  await screen.findByText(disabledSource.name);
  expect(screen.queryByRole('link', { name: '串口通信' })).not.toBeInTheDocument();
  expect(screen.getByRole('link', { name: '下级日志' })).toHaveAttribute('href', '/lower-logs?source=rcd-46');
  const reconnectButton = screen.getByRole('button', { name: '重新连接并发现目录 rcd-46' });
  expect(reconnectButton).toBeDisabled();
  expect(reconnectButton).toHaveAttribute('title', expect.stringContaining('已停用的来源无法重连'));
  expect(restart).not.toHaveBeenCalled();
});

it('shows setup wizard and create-group CTAs in empty state when no groups exist', async () => {
  const user = userEvent.setup();
  setup([], '/sources', []);
  expect(await screen.findByText('尚未配置下级来源')).toBeInTheDocument();
  const wizardButtons = screen.getAllByRole('button', { name: '首次配置向导' });
  expect(wizardButtons.length).toBeGreaterThan(0);
  const groupButtons = screen.getAllByRole('button', { name: '新建分组' });
  expect(groupButtons.length).toBeGreaterThan(0);

  await user.click(wizardButtons[0]);
  expect(await screen.findByRole('dialog', { name: '首次配置向导' })).toBeInTheDocument();
});

it('resolves diagnostics modal live from sources query cache', async () => {
  const conflicted: Source = {
    ...source,
    catalogState: 'CatalogConflict',
    catalogConflicts: [],
    lastError: 'initial quarantine reason',
  };
  const user = userEvent.setup();
  const { client: queryClient } = setup(conflicted);
  await user.click(await screen.findByRole('button', { name: /目录冲突/ }));
  expect(within(await screen.findByRole('dialog')).getByText('initial quarantine reason')).toBeInTheDocument();

  act(() => {
    queryClient.setQueryData(queryKeys.sources(), [{ ...conflicted, lastError: 'updated quarantine reason' }]);
  });
  await waitFor(() => {
    expect(within(screen.getByRole('dialog')).getByText('updated quarantine reason')).toBeInTheDocument();
  });
});

it('locks Name and Endpoint in SourceFormModal when source is fleet-managed', async () => {
  const user = userEvent.setup();
  setup(source, '/sources', [defaultGroup], {
    enabled: true,
    platform_url: 'http://fleet',
    sources: [{ source_id: 'rcd-46', device_id: 'dev-46', machine: { name: source.name, address: '192.168.10.46', agent_url: 'http://192.168.10.46:8090', opc_endpoint: source.endpoint } }],
  });
  await user.click(await screen.findByRole('button', { name: '编辑 rcd-46' }));
  expect(await screen.findByText(/由发布平台统一台账管理/)).toBeInTheDocument();
  expect(screen.getByLabelText('显示名称')).toBeDisabled();
  expect(screen.getByLabelText('OPC UA Endpoint')).toBeDisabled();
});

it('forwards ?operations=<id>&tab=logs deep-link to SourceOperationsDrawer initialTab', async () => {
  setup(source, '/sources?operations=rcd-46&tab=logs');
  expect(await screen.findByRole('button', { name: 'rcd-46 · logs' })).toBeVisible();
});

it('pins a logging shortcut to its source and drops its config revision after closing', async () => {
  const user = userEvent.setup();
  setup(source, '/sources?operations=rcd-46&tab=process&source_revision=2&config_revision=cfg-1');
  await user.click(await screen.findByRole('button', { name: 'rcd-46 · cfg-1' }));
  await user.click(screen.getByRole('button', { name: '运维 rcd-46' }));
  expect(await screen.findByRole('button', { name: 'rcd-46 · 默认标签' })).toBeInTheDocument();
});

it('still opens existing operations links', async () => {
  setup(source, '/sources?operations=rcd-46');
  expect(await screen.findByRole('button', { name: 'rcd-46 · 默认标签' })).toBeVisible();
});

it.each([
  'operations=deleted&source_revision=2',
  'operations=rcd-46&source_revision=1',
  'operations=rcd-46&source_revision=2&operations=other',
  'operations=rcd-46',
])('does not fall back to another target for stale or ambiguous process links (%s)', async (params) => {
  setup(source, '/sources?tab=process&config_revision=cfg-1&' + params);
  expect(await screen.findByRole('alert')).toHaveTextContent('运维链接已失效');
  expect(screen.queryByRole('button', { name: /· (cfg-1|默认标签)/ })).toBeNull();
});

it('shows real quality and split connecting/disabled counts in summary strip and expands 5th cell only when fleet is active or errored', async () => {
  const knownSource: Source = { ...source, id: 'rcd-known', name: 'Known', qualityKnown: true, goodPoints: 10, badPoints: 2, totalPoints: 12 };
  const unknownSource: Source = { ...source, id: 'rcd-unknown', name: 'Unknown', qualityKnown: false, goodPoints: 0, badPoints: 0, totalPoints: 5 };
  const disabledSource: Source = { ...source, id: 'rcd-off', name: 'Disabled', enabled: false, connectionState: 'Disconnected' };
  setup([knownSource, unknownSource, disabledSource], '/sources', [defaultGroup], emptyFleet);
  const strip = await screen.findByRole('region', { name: '下级来源态势' });
  expect(strip).not.toHaveClass('has-fleet');
  expect(within(strip).getByText(/Good 10/)).toBeInTheDocument();
  expect(within(strip).getByText(/Bad 2/)).toBeInTheDocument();
  expect(within(strip).getByText(/质量未提供 1 台/)).toBeInTheDocument();
  expect(within(strip).getByText(/连接中 0 · 已停用 1/)).toBeInTheDocument();
  expect(within(strip).queryByText('统一台账')).not.toBeInTheDocument();
});

it('expands fleet summary cell with explicit non-OPC error text when fleet status fails', async () => {
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  vi.spyOn(api, 'sources').mockResolvedValue([source]);
  vi.spyOn(api, 'groups').mockResolvedValue([defaultGroup]);
  vi.spyOn(api, 'fleetStatus').mockRejectedValue(new Error('fleet offline'));
  render(<QueryClientProvider client={client}><MemoryRouter initialEntries={['/sources']}><SourcesPage /></MemoryRouter></QueryClientProvider>);
  const strip = await screen.findByRole('region', { name: '下级来源态势' });
  await waitFor(() => expect(strip).toHaveClass('has-fleet'));
  expect(within(strip).getByText('仅台账同步失败（不影响 OPC）')).toBeInTheDocument();
});
