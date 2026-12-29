import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router-dom';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { queryKeys, useSources } from '../../api/queries';
import type { Group, Source, SourceTopology } from '../../api/types';
import SourceTopologyDrawer from './SourceTopologyDrawer';

const groups: Group[] = ['fallback', 'device-a', 'device-b'].map((id) => ({ id, name: id, defaultSourceId: '', selectionRevision: 1, sourceCount: 1, goodPoints: 0, badPoints: 0, totalPoints: 2, pendingCommandCount: 0, status: 'good' }));
const source: Source = { id: 'lower-1', name: '下级 1', groupId: 'fallback', groupBindings: [{ groupId: 'device-a', portId: '/dev/ttyS0', deviceId: '1' }], endpoint: 'opc.tcp://lower:4840', securityPolicy: 'None', securityMode: 'None', username: 'operator', hasPassword: true, enabled: true, connectionState: 'Connected', sessionState: 'Active', subscriptionState: 'Active', catalogState: 'Ready', reconnectCount: 0, monitoredCount: 4, goodPoints: 4, badPoints: 0, totalPoints: 4, revision: 2 };
const topology = { source_id: 'lower-1', group_id: 'fallback', revision: 2, supported: true, schema_version: 1, catalog_state: 'Ready', calculation_count: 2, cross_device_calculation_count: 1, unassigned_point_count: 1, ports: ['/dev/ttyS0', '/dev/ttyS1'].map((port, index) => ({ port_id: port, port_name: port, point_count: 2, devices: [{ device_id: '1', device_address: 1, name: `设备 ${index + 1}`, point_count: 2, calculation_count: 1, group_id: index === 0 ? 'device-a' : 'fallback', bound: index === 0 }] })) };

function json(body: unknown, status = 200) { return new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } }); }
function setupFetch(online = false, conflict = false) {
  const fetchMock = vi.fn().mockImplementation((url: string, init?: RequestInit) => {
    if (init?.method === 'PUT') return Promise.resolve(conflict ? json({ error: { code: 'conflict', message: 'online session exists' } }, 409) : json({ ...source, revision: 3 }));
    if (url.endsWith('/topology')) return Promise.resolve(json(topology));
    if (url.endsWith('/sessions')) return Promise.resolve(json({ items: online ? [{ id: 's-1', routes: {} }] : [] }));
    return Promise.resolve(json({ items: [] }));
  });
  vi.stubGlobal('fetch', fetchMock);
  return fetchMock;
}
function mount() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
  return render(<MemoryRouter><QueryClientProvider client={client}><SourceTopologyDrawer source={source} groups={groups} onClose={() => undefined} onSaved={() => undefined} /></QueryClientProvider></MemoryRouter>);
}
afterEach(() => vi.unstubAllGlobals());

describe('SourceTopologyDrawer', () => {
  it('maps identical device addresses on different ports independently and preserves credentials', async () => {
    const fetchMock = setupFetch();
    mount();
    const first = await screen.findByLabelText('/dev/ttyS0 设备 1 逻辑组');
    const second = screen.getByLabelText('/dev/ttyS1 设备 1 逻辑组');
    expect(first).toHaveValue('device-a');
    expect(second).toHaveValue('');
    expect(screen.getByText(/分步保存第一个来源后/)).toBeInTheDocument();
    const user = userEvent.setup();
    await user.selectOptions(second, 'device-b');
    await user.click(screen.getByRole('button', { name: '保存设备映射' }));
    await waitFor(() => expect(fetchMock.mock.calls.some(([, init]) => init?.method === 'PUT')).toBe(true));
    const [, init] = fetchMock.mock.calls.find(([, options]) => options?.method === 'PUT')! as [string, RequestInit];
    expect(init.headers).toMatchObject({ 'If-Match': '"2"' });
    const body = JSON.parse(String(init.body));
    expect(body).toMatchObject({ group_id: 'fallback', username: 'operator', group_bindings: [{ group_id: 'device-a', port_id: '/dev/ttyS0', device_id: '1' }, { group_id: 'device-b', port_id: '/dev/ttyS1', device_id: '1' }] });
    expect(body).not.toHaveProperty('password');
    expect(fetchMock.mock.calls.every(([url]) => !String(url).includes('/points'))).toBe(true);
  });

  it('does not disconnect online sessions and blocks mapping saves while they exist', async () => {
    const fetchMock = setupFetch(true);
    mount();
    await userEvent.setup().selectOptions(await screen.findByLabelText('/dev/ttyS1 设备 1 逻辑组'), 'device-b');
    expect(screen.getByRole('button', { name: '保存设备映射' })).toBeDisabled();
    expect(screen.getByText(/映射保存已锁定：1 个在线 Session/)).toBeInTheDocument();
    expect(fetchMock.mock.calls.every(([, init]) => !init?.method)).toBe(true);
  });

  it('keeps the draft and explains HTTP 409 when a session starts during the save', async () => {
    setupFetch(false, true);
    mount();
    const select = await screen.findByLabelText('/dev/ttyS1 设备 1 逻辑组');
    const user = userEvent.setup();
    await user.selectOptions(select, 'device-b');
    await user.click(screen.getByRole('button', { name: '保存设备映射' }));
    expect(await screen.findByText(/保存冲突：可能存在在线 Session/)).toBeInTheDocument();
    expect(select).toHaveValue('device-b');
  });

  it('updates source and topology caches before refetching so saved revision does not flash stale error', async () => {
    let topologyCalls = 0;
    let resolveTopologyRefetch!: (response: Response) => void;
    let resolveSourcesRefetch!: (response: Response) => void;
    const rawSaved = {
      id: source.id, name: source.name, group_id: source.groupId, endpoint: source.endpoint,
      security_policy: source.securityPolicy, security_mode: source.securityMode, username: source.username,
      has_password: true, enabled: true, connection_state: 'Connected', session_state: 'Active',
      subscription_state: 'Active', catalog_state: 'Ready', reconnect_count: 0, monitored_count: 4,
      good_points: 4, bad_points: 0, total_points: 4, revision: 3,
      group_bindings: [
        { group_id: 'device-a', port_id: '/dev/ttyS0', device_id: '1' },
        { group_id: 'device-b', port_id: '/dev/ttyS1', device_id: '1' },
      ],
    };
    const fetchMock = vi.fn().mockImplementation((url: string, init?: RequestInit) => {
      if (init?.method === 'PUT') return Promise.resolve(json(rawSaved));
      if (url.endsWith('/topology')) {
        topologyCalls += 1;
        if (topologyCalls === 1) return Promise.resolve(json(topology));
        return new Promise<Response>((resolve) => { resolveTopologyRefetch = resolve; });
      }
      if (url.endsWith('/sessions')) return Promise.resolve(json({ items: [] }));
      if (url.includes('/sources')) return new Promise<Response>((resolve) => { resolveSourcesRefetch = resolve; });
      return Promise.resolve(json({ items: [] }));
    });
    vi.stubGlobal('fetch', fetchMock);

    const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity }, mutations: { retry: false } } });
    client.setQueryData(queryKeys.sources(), [source]);
    const onSaved = vi.fn();
    function LiveHost() {
      const sourcesQuery = useSources();
      const current = sourcesQuery.data?.find((item) => item.id === source.id) ?? source;
      return <SourceTopologyDrawer source={current} groups={groups} onClose={() => undefined} onSaved={onSaved} />;
    }
    render(<MemoryRouter><QueryClientProvider client={client}><LiveHost /></QueryClientProvider></MemoryRouter>);

    const second = await screen.findByLabelText('/dev/ttyS1 设备 1 逻辑组');
    const user = userEvent.setup();
    await user.selectOptions(second, 'device-b');
    await user.click(screen.getByRole('button', { name: '保存设备映射' }));

    await waitFor(() => expect(client.getQueryData<SourceTopology>(queryKeys.sourceTopology('lower-1'))?.revision).toBe(3));
    expect(client.getQueryData<Source[]>(queryKeys.sources())?.[0]?.revision).toBe(3);
    expect(screen.queryByText(/配置版本已变化/)).not.toBeInTheDocument();

    await act(async () => {
      resolveTopologyRefetch(json({ ...topology, revision: 3 }));
      resolveSourcesRefetch(json({ items: [rawSaved] }));
    });
    await waitFor(() => expect(onSaved).toHaveBeenCalledOnce());
    expect(screen.queryByText(/配置版本已变化/)).not.toBeInTheDocument();
  });
});
