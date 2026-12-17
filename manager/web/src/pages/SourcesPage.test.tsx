import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router-dom';
import { afterEach, expect, it, vi } from 'vitest';
import { api } from '../api/client';
import type { Source } from '../api/types';
import SourcesPage from './SourcesPage';

vi.mock('../features/operations/SourceOperationsDrawer', () => ({
  default: ({ source, loggingRevision, onClose }: { source: Source; loggingRevision?: string; onClose: () => void }) =>
    <button type="button" onClick={onClose}>{source.id} · {loggingRevision ?? '默认标签'}</button>,
}));

const source: Source = { id: 'rcd-46', name: 'RCD 46 (192.168.10.46)', groupId: 'serial-acquisition', endpoint: 'opc.tcp://192.168.10.46:4841',
  securityPolicy: 'None', securityMode: 'None', hasPassword: false, enabled: true, connectionState: 'Connected', sessionState: 'Active', subscriptionState: 'Active',
  catalogState: 'Ready', reconnectCount: 0, monitoredCount: 1, goodPoints: 1, badPoints: 0, totalPoints: 1, revision: 2 };
let client: QueryClient;
afterEach(() => { client?.clear(); vi.restoreAllMocks(); });
function setup(value = source, entry = '/sources') {
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  vi.spyOn(api, 'sources').mockResolvedValue([value]);
  vi.spyOn(api, 'groups').mockResolvedValue([]);
  render(<QueryClientProvider client={client}><MemoryRouter initialEntries={[entry]}><SourcesPage /></MemoryRouter></QueryClientProvider>);
}
it('shows the machine display name and stable ID together and supports name search', async () => {
  setup();
  expect(await screen.findByText(source.name)).toBeInTheDocument();
  expect(screen.getByText(source.id, { exact: true })).toBeInTheDocument();
  const user = userEvent.setup();
  await user.type(screen.getByPlaceholderText('搜索名称、Source ID、Endpoint 或分组'), 'RCD 46');
  expect(screen.getByText(source.name)).toBeInTheDocument();
  expect(screen.getByRole('button', { name: '编辑 rcd-46' })).toBeInTheDocument();
});
it('falls back to the stable ID when no display name is configured', async () => {
  setup({ ...source, name: '' });
  expect(await screen.findByText(source.id, { exact: true })).toBeInTheDocument();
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
