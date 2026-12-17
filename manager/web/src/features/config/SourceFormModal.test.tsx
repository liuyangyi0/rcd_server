import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { useSources } from '../../api/queries';
import type { Group, Source } from '../../api/types';
import { SourceFormModal, validOpcEndpoint } from './SourceFormModal';

const group: Group = {
  id: 'fire',
  name: '一号机消防',
  defaultSourceId: '',
  selectionRevision: 1,
  memberSourceIds: ['rcd-1'],
  sourceCount: 1,
  goodPoints: 0,
  badPoints: 0,
  totalPoints: 0,
  pendingCommandCount: 0,
  status: 'good',
  rawStatus: 'Healthy',
};

const source: Source = {
  id: 'rcd-1',
  name: '主采集网关 A',
  groupId: 'fire',
  endpoint: 'opc.tcp://127.0.0.1:4841',
  securityPolicy: 'Basic256Sha256',
  securityMode: 'SignAndEncrypt',
  username: 'operator',
  hasPassword: true,
  enabled: true,
  connectionState: 'Connected',
  sessionState: 'Active',
  subscriptionState: 'Active',
  catalogState: 'Ready',
  selectable: true,
  catalogConflicts: [],
  variableCount: 10,
  methodCount: 1,
  statusCodeCounts: {},
  reconnectCount: 0,
  monitoredCount: 10,
  goodPoints: 10,
  badPoints: 0,
  totalPoints: 10,
  revision: 2,
};

afterEach(() => vi.unstubAllGlobals());

describe('SourceFormModal', () => {
  it('validates both full opc.tcp URLs and bare IP addresses', () => {
    expect(validOpcEndpoint('opc.tcp://10.0.0.5:4840/UA/RcdServer')).toBe(true);
    expect(validOpcEndpoint('10.10.1.21')).toBe(true);
    expect(validOpcEndpoint('10.10.1.21:4841')).toBe(true);
    expect(validOpcEndpoint('http://10.10.1.21:8080')).toBe(false);
  });

  it('auto-normalizes bare IP, supports inline pre-save probe, hides credentials when unencrypted, and has no DPAPI or SecurityMode jargon', async () => {
    const fetchMock = vi.fn((url: string, _init?: RequestInit) => {
      if (url === '/api/v1/sources/probe') {
        return Promise.resolve(new Response(JSON.stringify({
          source_id: '',
          endpoint: 'opc.tcp://10.10.1.21:4840/',
          ok: true,
          endpoint_count: 1,
          namespace_count: 2,
          variable_count: 24,
          method_count: 2,
          duration_ms: 48,
          tested_at: '2026-08-25T01:00:00Z',
          stages: [
            { name: 'DiscoverEndpoints', ok: true, duration_ms: 10 },
            { name: 'BrowseAndValidateCatalog', ok: true, duration_ms: 38 },
          ],
        }), { status: 200, headers: { 'Content-Type': 'application/json' } }));
      }
      return Promise.resolve(new Response(JSON.stringify({
        id: 'source-1',
        name: '备采集网关 B',
        group_id: 'fire',
        endpoint: 'opc.tcp://10.10.1.21:4840/',
        security_policy: 'None',
        security_mode: 'None',
        enabled: true,
        revision: 1,
      }), { status: 201, headers: { 'Content-Type': 'application/json' } }));
    });
    vi.stubGlobal('fetch', fetchMock);

    render(
      <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } })}>
        <SourceFormModal open groups={[group]} existingSourceIds={[]} onClose={() => undefined} onSaved={() => undefined} />
      </QueryClientProvider>,
    );

    expect(screen.queryByText(/DPAPI/)).not.toBeInTheDocument();
    expect(screen.queryByLabelText('消息安全模式')).not.toBeInTheDocument();
    expect(screen.queryByLabelText('用户名（可选）')).not.toBeInTheDocument();

    const user = userEvent.setup();
    await user.type(screen.getByLabelText('采集源名称'), '备采集网关 B');
    await user.type(screen.getByLabelText('服务地址'), '10.10.1.21');

    expect(screen.getByText('opc.tcp://10.10.1.21:4840/')).toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: '测试连接' }));
    expect(await screen.findByText(/发现 24 个点位、2 个控制方法/)).toBeInTheDocument();
    expect(screen.getByText('发现服务端点')).toBeInTheDocument();
    expect(screen.getByText('浏览并校验点表')).toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: '保存并应用' }));
    await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2));

    const [probeUrl, probeInit] = fetchMock.mock.calls[0] as [string, RequestInit];
    expect(probeUrl).toBe('/api/v1/sources/probe');
    expect(JSON.parse(String(probeInit.body))).toMatchObject({
      endpoint: 'opc.tcp://10.10.1.21:4840/',
      security_policy: 'None',
      security_mode: 'None',
    });

    const [createUrl, createInit] = fetchMock.mock.calls[1] as [string, RequestInit];
    expect(createUrl).toBe('/api/v1/sources');
    expect(JSON.parse(String(createInit.body))).toMatchObject({
      id: 'source-b',
      name: '备采集网关 B',
      group_id: 'fire',
      endpoint: 'opc.tcp://10.10.1.21:4840/',
      security_policy: 'None',
      security_mode: 'None',
      enabled: true,
    });
  });

  it('shows inline validation error when manually entered Source ID is invalid', async () => {
    render(
      <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } })}>
        <SourceFormModal open groups={[group]} existingSourceIds={[]} onClose={() => undefined} onSaved={() => undefined} />
      </QueryClientProvider>,
    );

    const user = userEvent.setup();
    await user.type(screen.getByLabelText('采集源名称'), '测试源');
    await user.type(screen.getByLabelText('服务地址'), '10.10.1.21');
    await user.click(screen.getByText('高级设置'));
    const idInput = screen.getByLabelText('采集源标识 (ID)');
    await user.clear(idInput);
    await user.type(idInput, '错误 ID');

    expect(screen.getByText('仅支持英文字母、数字、点(.)、下划线(_)和连字符(-)，长度 1-64 位')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '保存并应用' })).toBeDisabled();
  });

  it('shows username/password only when encryption is enabled and warns when saved password will auto-clear', async () => {
    const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
    render(
      <QueryClientProvider client={client}>
        <SourceFormModal open source={source} groups={[group]} onClose={() => undefined} onSaved={() => undefined} />
      </QueryClientProvider>,
    );

    const user = userEvent.setup();
    expect(screen.getByLabelText('用户名（可选）')).toHaveValue('operator');
    expect(screen.queryByText(/保存时将自动清除已保存的密码/)).not.toBeInTheDocument();

    const endpointInput = screen.getByLabelText('服务地址');
    await user.clear(endpointInput);
    await user.type(endpointInput, '10.0.0.9:4841');
    expect(screen.getByText(/服务地址主机\/端口已变更.*保存时将自动清除已保存的密码/)).toBeInTheDocument();

    await user.clear(endpointInput);
    await user.type(endpointInput, source.endpoint);
    expect(screen.queryByText(/保存时将自动清除已保存的密码/)).not.toBeInTheDocument();

    // Unchecking encryption hides username/password and shows downgrade auto-clear warning
    await user.click(screen.getByRole('checkbox', { name: /启用加密通信/ }));
    expect(screen.queryByLabelText('用户名（可选）')).not.toBeInTheDocument();
    expect(screen.getByText(/已关闭加密通信.*保存时将自动清除已保存的密码/)).toBeInTheDocument();
  });

  it('keeps stored username and sends explicit empty password when 清除已保存密码 is checked', async () => {
    const fetchMock = vi.fn().mockResolvedValue(new Response(JSON.stringify({
      id: source.id, group_id: source.groupId, name: source.name, endpoint: source.endpoint,
      security_policy: source.securityPolicy, security_mode: source.securityMode, username: source.username,
      has_password: false, enabled: true, catalog_state: 'Ready', revision: 3,
    }), { status: 200, headers: { 'Content-Type': 'application/json' } }));
    vi.stubGlobal('fetch', fetchMock);

    render(
      <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } })}>
        <SourceFormModal open source={source} groups={[group]} onClose={() => undefined} onSaved={() => undefined} />
      </QueryClientProvider>,
    );

    const user = userEvent.setup();
    await user.click(screen.getByRole('checkbox', { name: '清除已保存密码' }));
    await user.click(screen.getByRole('button', { name: '保存并应用' }));

    await waitFor(() => expect(fetchMock).toHaveBeenCalledOnce());
    const [, init] = fetchMock.mock.calls[0] as [string, RequestInit];
    expect(JSON.parse(String(init.body))).toMatchObject({
      username: 'operator',
      password: '',
      security_policy: 'Basic256Sha256',
      security_mode: 'SignAndEncrypt',
    });
  });

  it('refreshes revision on 409 revision_conflict without discarding unsaved form edits', async () => {
    let sourceFetchCount = 0;
    let putCount = 0;
    const fetchMock = vi.fn((url: string, init?: RequestInit) => {
      if (url === '/api/v1/sources') {
        sourceFetchCount += 1;
        const rev = sourceFetchCount === 1 ? 2 : 7;
        return Promise.resolve(new Response(JSON.stringify([{
          id: 'rcd-1', name: '主采集网关 A', group_id: 'fire', endpoint: 'opc.tcp://127.0.0.1:4841',
          security_policy: 'Basic256Sha256', security_mode: 'SignAndEncrypt', username: 'operator',
          has_password: true, enabled: true, catalog_state: 'Ready', revision: rev,
        }]), { status: 200, headers: { 'Content-Type': 'application/json' } }));
      }
      if (url === '/api/v1/sources/rcd-1' && init?.method === 'PUT') {
        putCount += 1;
        if (putCount === 1) {
          return Promise.resolve(new Response(JSON.stringify({ error: { code: 'revision_conflict', message: 'revision conflict' } }), { status: 409, headers: { 'Content-Type': 'application/json' } }));
        }
        return Promise.resolve(new Response(JSON.stringify({
          id: 'rcd-1', name: '更新后的网关', group_id: 'fire', endpoint: 'opc.tcp://127.0.0.1:4841',
          security_policy: 'Basic256Sha256', security_mode: 'SignAndEncrypt', username: 'operator',
          has_password: true, enabled: true, catalog_state: 'Ready', revision: 8,
        }), { status: 200, headers: { 'Content-Type': 'application/json' } }));
      }
      return Promise.resolve(new Response(JSON.stringify([]), { status: 200, headers: { 'Content-Type': 'application/json' } }));
    });
    vi.stubGlobal('fetch', fetchMock);

    const onClose = vi.fn();
    function Harness() {
      const sourcesQuery = useSources();
      const loaded = sourcesQuery.data?.[0];
      if (!loaded) return null;
      return <SourceFormModal open source={loaded} groups={[group]} onClose={onClose} onSaved={() => undefined} />;
    }

    const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
    render(
      <QueryClientProvider client={client}>
        <Harness />
      </QueryClientProvider>,
    );

    const user = userEvent.setup();
    const nameInput = await screen.findByLabelText('采集源名称');
    await user.clear(nameInput);
    await user.type(nameInput, '更新后的网关');
    await user.click(screen.getByRole('button', { name: '保存并应用' }));

    expect(await screen.findByRole('alert')).toHaveTextContent('版本冲突');
    await user.click(screen.getByRole('button', { name: '刷新最新版本' }));

    await waitFor(() => expect(screen.queryByRole('alert')).not.toBeInTheDocument());
    expect(screen.getByLabelText('采集源名称')).toHaveValue('更新后的网关');

    await user.click(screen.getByRole('button', { name: '保存并应用' }));
    await waitFor(() => expect(onClose).toHaveBeenCalledOnce());

    const putCalls = fetchMock.mock.calls.filter(([url, init]) => url === '/api/v1/sources/rcd-1' && init?.method === 'PUT');
    expect(putCalls).toHaveLength(2);
    expect((putCalls[0][1] as RequestInit).headers).toMatchObject({ 'If-Match': '"2"' });
    expect((putCalls[1][1] as RequestInit).headers).toMatchObject({ 'If-Match': '"7"' });
  });

  it('keeps 高级设置 open after toggling state, falls back to auto ID when cleared, and passes source_id on edit pre-save probe', async () => {
    const fetchMock = vi.fn((url: string, _init?: RequestInit) => {
      if (url === '/api/v1/sources/probe') {
        return Promise.resolve(new Response(JSON.stringify({
          source_id: 'rcd-1', endpoint: source.endpoint, ok: true,
          endpoint_count: 1, namespace_count: 2, variable_count: 10, method_count: 1, duration_ms: 15,
          tested_at: '2026-08-25T01:00:00Z', stages: [],
        }), { status: 200, headers: { 'Content-Type': 'application/json' } }));
      }
      return Promise.resolve(new Response(JSON.stringify({
        id: 'source-b', name: '备源 B', group_id: 'fire', endpoint: 'opc.tcp://10.10.1.22:4840/',
        security_policy: 'None', security_mode: 'None', enabled: true, revision: 1,
      }), { status: 201, headers: { 'Content-Type': 'application/json' } }));
    });
    vi.stubGlobal('fetch', fetchMock);

    const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
    const view = render(
      <QueryClientProvider client={client}>
        <SourceFormModal open groups={[group]} existingSourceIds={[]} onClose={() => undefined} onSaved={() => undefined} />
      </QueryClientProvider>,
    );

    const user = userEvent.setup();
    const summary = screen.getByText('高级设置');
    const details = summary.closest('details') as HTMLDetailsElement;
    await user.click(summary);
    expect(details.open).toBe(true);

    // Typing name & clearing manual ID must NOT slam <details> shut or lock Save
    await user.type(screen.getByLabelText('采集源名称'), '备源 B');
    await user.type(screen.getByLabelText('服务地址'), '10.10.1.22');
    expect(details.open).toBe(true);

    const idInput = screen.getByLabelText('采集源标识 (ID)');
    await user.clear(idInput);
    await user.type(idInput, 'my-custom');
    await user.clear(idInput);
    expect(details.open).toBe(true);
    expect(screen.getByRole('button', { name: '保存并应用' })).toBeEnabled();

    await user.click(screen.getByRole('button', { name: '保存并应用' }));
    await waitFor(() => expect(fetchMock).toHaveBeenCalledOnce());
    expect(JSON.parse(String((fetchMock.mock.calls[0][1] as RequestInit).body))).toMatchObject({ id: 'source-b' });

    // Edit mode: toggling encryption off does not slam <details> shut; probe sends source_id
    view.rerender(
      <QueryClientProvider client={client}>
        <SourceFormModal open source={source} groups={[group]} onClose={() => undefined} onSaved={() => undefined} />
      </QueryClientProvider>,
    );
    const editDetails = screen.getByText('高级设置').closest('details') as HTMLDetailsElement;
    expect(editDetails.open).toBe(true);
    await user.click(screen.getByRole('checkbox', { name: /启用加密通信/ }));
    expect(editDetails.open).toBe(true);

    await user.click(screen.getByRole('button', { name: '测试连接' }));
    await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2));
    expect(JSON.parse(String((fetchMock.mock.calls[1][1] as RequestInit).body))).toMatchObject({ source_id: 'rcd-1' });
  });

  it('distinguishes name-only and disabled save toasts', async () => {
    const fetchMock = vi.fn((_url: string, init?: RequestInit) => {
      const parsed = JSON.parse(String(init?.body)) as { name: string; enabled: boolean };
      return Promise.resolve(new Response(JSON.stringify({
        id: source.id, group_id: source.groupId, name: parsed.name, endpoint: source.endpoint,
        security_policy: source.securityPolicy, security_mode: source.securityMode, username: source.username,
        has_password: true, enabled: parsed.enabled, catalog_state: 'Ready', revision: 3,
      }), { status: 200, headers: { 'Content-Type': 'application/json' } }));
    });
    vi.stubGlobal('fetch', fetchMock);
    const onSaved = vi.fn();

    render(
      <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } })}>
        <SourceFormModal open source={source} groups={[group]} onClose={() => undefined} onSaved={onSaved} />
      </QueryClientProvider>,
    );

    const user = userEvent.setup();
    const nameInput = screen.getByLabelText('采集源名称');
    await user.clear(nameInput);
    await user.type(nameInput, '仅改名网关');
    await user.click(screen.getByRole('button', { name: '保存并应用' }));
    await waitFor(() => expect(onSaved).toHaveBeenCalledWith('采集源“仅改名网关”已更新'));

    await user.click(screen.getByRole('checkbox', { name: '启用该采集源' }));
    await user.click(screen.getByRole('button', { name: '保存并应用' }));
    await waitFor(() => expect(onSaved).toHaveBeenCalledWith('采集源“仅改名网关”已停用'));
  });
});
