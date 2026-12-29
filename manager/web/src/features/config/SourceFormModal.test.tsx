import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, describe, expect, it, vi } from 'vitest';
import type { Group, Source, SourceProbeResult } from '../../api/types';
import { parseOpcEndpoint, SourceFormModal, validExistingIdentifier, validOpcEndpoint } from './SourceFormModal';
import { api, ApiError } from '../../api/client';

const group: Group = { id: 'fire', name: 'Fire', defaultSourceId: '', selectionRevision: 1, sourceCount: 1, goodPoints: 0, badPoints: 0, totalPoints: 0, pendingCommandCount: 0, status: 'good' };
const source: Source = {
  id: 'rcd-1', name: 'RCD 1', groupId: 'fire', endpoint: 'opc.tcp://127.0.0.1:4841',
  securityPolicy: 'Basic256Sha256', securityMode: 'SignAndEncrypt', username: 'operator', hasPassword: true,
  enabled: true, connectionState: 'Connected', sessionState: 'Active', subscriptionState: 'Active',
  catalogState: 'Ready', reconnectCount: 0, monitoredCount: 1, goodPoints: 1, badPoints: 0, totalPoints: 1, revision: 2,
};

afterEach(() => { vi.unstubAllGlobals(); vi.restoreAllMocks(); });

describe('SourceFormModal', () => {
  it('does not close a new editor when an earlier closed editor finishes saving', async () => {
    let finish!: (saved: Source) => void;
    const pending = new Promise<Source>((resolve) => { finish = resolve; });
    const update = vi.spyOn(api, 'updateSource').mockReturnValue(pending);
    const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
    const invalidate = vi.spyOn(client, 'invalidateQueries');
    const onClose = vi.fn();
    const onSaved = vi.fn();
    const form = (open: boolean, target: Source) => <QueryClientProvider client={client}><SourceFormModal open={open} source={target} groups={[group]} onClose={onClose} onSaved={onSaved} /></QueryClientProvider>;
    const view = render(form(true, source));
    const user = userEvent.setup();
    await user.click(screen.getByRole('button', { name: '保存并应用' }));
    await waitFor(() => expect(update).toHaveBeenCalledOnce());
    expect(screen.getByLabelText('显示名称')).toBeDisabled();
    expect(screen.getByRole('button', { name: '关闭（请求继续执行）' })).toBeEnabled();
    view.rerender(form(false, source));
    view.rerender(form(true, { ...source, id: 'rcd-2', name: 'RCD 2' }));
    await user.clear(screen.getByLabelText('显示名称'));
    await user.type(screen.getByLabelText('显示名称'), '新的未保存草稿');
    await act(async () => { finish(source); await pending; });
    await waitFor(() => expect(invalidate).toHaveBeenCalledTimes(5));
    expect(onClose).not.toHaveBeenCalled();
    expect(onSaved).not.toHaveBeenCalled();
    expect(screen.getByRole('dialog')).toBeInTheDocument();
    expect(screen.getByLabelText('显示名称')).toHaveValue('新的未保存草稿');
  });

  it('validates OPC endpoint ports, legacy hostnames, IPv6 zones, credentials, and flags port 4840 or omitted port', () => {
    expect(validOpcEndpoint('opc.tcp://10.0.0.5:4840/UA/RcdServer')).toBe(true);
    expect(parseOpcEndpoint('opc.tcp://10.0.0.5:4840/UA/RcdServer')).toMatchObject({ valid: true, port: 4840, isManagerPort: true });
    expect(validOpcEndpoint('opc.tcp://[::1]:4841/')).toBe(true);
    expect(validOpcEndpoint('opc.tcp://rcd_host_01:4841')).toBe(true);
    expect(validOpcEndpoint('opc.tcp://node_1.corp.local.:4841/UA')).toBe(true);
    expect(validOpcEndpoint('opc.tcp://[fe80::1%eth0]:4841')).toBe(true);
    expect(validOpcEndpoint('opc.tcp://[fe80::1%25eth0]')).toBe(true);
    expect(parseOpcEndpoint('opc.tcp://10.0.0.5')).toMatchObject({ valid: true, host: '10.0.0.5', portOmitted: true });
    expect(parseOpcEndpoint('opc.tcp://10.0.0.5').warning).toContain('未显式填写端口号');
    expect(parseOpcEndpoint('opc.tcp://[::1]')).toMatchObject({ valid: true, host: '::1', portOmitted: true });
    expect(validOpcEndpoint('opc.tcp://10.0.0.5:')).toBe(false);
    expect(validOpcEndpoint('opc.tcp://10.0.0.5:0')).toBe(false);
    expect(validOpcEndpoint('opc.tcp://10.0.0.5:65536')).toBe(false);
    expect(validOpcEndpoint('opc.tcp://0.0.0.0:4841')).toBe(false);
    expect(validOpcEndpoint('opc.tcp://[::]:4841')).toBe(false);
    expect(validOpcEndpoint('opc.tcp://user:pass@10.0.0.5:4841')).toBe(false);
    expect(validOpcEndpoint(`opc.tcp://10.0.0.5:4841/${'a'.repeat(500)}`)).toBe(false);
    expect(validExistingIdentifier('_legacy-1')).toBe(true);
    expect(validExistingIdentifier('-migrated.01')).toBe(true);
  });

  it('does not erase edits when background group data refreshes', async () => {
    const view = render(
      <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } })}>
        <SourceFormModal open source={source} groups={[group]} onClose={() => undefined} onSaved={() => undefined} />
      </QueryClientProvider>,
    );
    const user = userEvent.setup();
    const endpoint = screen.getByLabelText('OPC UA Endpoint');
    const password = screen.getByLabelText('新密码（留空不修改）');
    await user.clear(endpoint);
    await user.type(endpoint, 'opc.tcp://10.0.0.5:4840/UA/RcdServer');
    await user.type(password, 'temporary-secret');
    expect(screen.getByText(/端口 4840 是管理端自身的 OPC UA 服务端口/)).toBeInTheDocument();
    view.rerender(
      <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } })}>
        <SourceFormModal open source={{ ...source }} groups={[{ ...group }]} onClose={() => undefined} onSaved={() => undefined} />
      </QueryClientProvider>,
    );
    expect(endpoint).toHaveValue('opc.tcp://10.0.0.5:4840/UA/RcdServer');
    expect(password).toHaveValue('temporary-secret');
  });

  it('keeps the stored username and sends an explicit password clear', async () => {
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

    expect(screen.getByLabelText('用户名')).toHaveValue('operator');
    expect(screen.getByText(/Windows DPAPI \/ Linux 本机密钥文件/)).toBeInTheDocument();
    const user = userEvent.setup();
    await user.click(screen.getByRole('checkbox', { name: '清除已保存的下级密码' }));
    await user.click(screen.getByRole('button', { name: '保存并应用' }));

    await waitFor(() => expect(fetchMock).toHaveBeenCalledOnce());
    const [, init] = fetchMock.mock.calls[0] as [string, RequestInit];
    expect(JSON.parse(String(init.body))).toMatchObject({ username: 'operator', password: '' });
  });

  it('preserves mappings on same-revision refresh and guards stale revision behind 载入最新', async () => {
    const fetchMock = vi.fn().mockResolvedValue(new Response(JSON.stringify({ ...source, revision: 4 }), { status: 200, headers: { 'Content-Type': 'application/json' } }));
    vi.stubGlobal('fetch', fetchMock);
    const mapped = { ...source, groupBindings: [{ portId: '/dev/ttyS0', deviceId: '1', groupId: 'fire' }] };
    const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
    const view = render(<QueryClientProvider client={client}><SourceFormModal open source={mapped} groups={[group]} onClose={() => undefined} onSaved={() => undefined} /></QueryClientProvider>);

    // Same-revision telemetry refresh keeps mappings and allows saving with If-Match: "2".
    view.rerender(<QueryClientProvider client={client}><SourceFormModal open source={{ ...mapped, goodPoints: 10 }} groups={[group]} onClose={() => undefined} onSaved={() => undefined} /></QueryClientProvider>);
    expect(screen.getByRole('button', { name: '保存并应用' })).toBeEnabled();

    // Newer-revision refresh locks saving until 载入最新 is clicked.
    view.rerender(<QueryClientProvider client={client}><SourceFormModal open source={{ ...mapped, revision: 3, name: 'RCD 1 New', groupBindings: [] }} groups={[group]} onClose={() => undefined} onSaved={() => undefined} /></QueryClientProvider>);
    expect(screen.getByText(/来源配置已被其他操作更新至版本 3/)).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '保存并应用' })).toBeDisabled();
    expect(screen.getByLabelText('显示名称')).toHaveValue('RCD 1');

    const user = userEvent.setup();
    await user.click(screen.getByRole('button', { name: '载入最新' }));
    expect(screen.getByLabelText('显示名称')).toHaveValue('RCD 1 New');
    expect(screen.getByRole('button', { name: '保存并应用' })).toBeEnabled();

    await user.click(screen.getByRole('button', { name: '保存并应用' }));
    await waitFor(() => expect(fetchMock).toHaveBeenCalledOnce());
    const [, init] = fetchMock.mock.calls[0] as [string, RequestInit];
    expect(init.headers).toMatchObject({ 'If-Match': '"3"' });
    expect(JSON.parse(String(init.body))).toHaveProperty('group_bindings', []);
  });

  it('clears credentials and sends password="" when downgrading a secure source to None, and enforces non-empty username under credentials auth', async () => {
    const update = vi.spyOn(api, 'updateSource').mockResolvedValue({ ...source, securityPolicy: 'None', securityMode: 'None', username: undefined, hasPassword: false, revision: 3 });
    const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
    render(<QueryClientProvider client={client}><SourceFormModal open source={source} groups={[group]} onClose={() => undefined} onSaved={() => undefined} /></QueryClientProvider>);
    const user = userEvent.setup();

    // Clearing username under credentials auth blocks Save and Probe.
    await user.clear(screen.getByLabelText('用户名'));
    expect(screen.getByText(/必须填写用户名/)).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '保存并应用' })).toBeDisabled();
    expect(screen.getByRole('button', { name: '测试连接' })).toBeDisabled();

    // Switching security mode to None hides credentials and sets clearPassword.
    await user.selectOptions(screen.getByLabelText('安全模式'), 'none');
    expect(screen.queryByLabelText('用户名')).not.toBeInTheDocument();
    expect(screen.queryByLabelText('身份认证')).not.toBeInTheDocument();
    expect(screen.getByRole('button', { name: '保存并应用' })).toBeEnabled();
    await user.click(screen.getByRole('button', { name: '保存并应用' }));
    await waitFor(() => expect(update).toHaveBeenCalledWith('rcd-1', expect.objectContaining({
      securityPolicy: 'None',
      securityMode: 'None',
      username: undefined,
      password: '',
    })));
  });

  it('runs pre-save draft probe and displays 4-stage probe feedback inline', async () => {
    const probeResult: SourceProbeResult = {
      sourceId: 'rcd-1',
      endpoint: source.endpoint,
      ok: true,
      endpointCount: 2,
      namespaceCount: 3,
      variableCount: 24,
      methodCount: 3,
      durationMs: 38,
      testedAt: '2026-04-01T00:00:00Z',
      stages: [
        { name: 'DiscoverEndpoints', ok: true, durationMs: 8 },
        { name: 'ConnectAndActivateSession', ok: true, durationMs: 10 },
        { name: 'ResolveNamespaceArray', ok: true, durationMs: 5 },
        { name: 'BrowseAndValidateCatalog', ok: true, durationMs: 15 },
      ],
    };
    const probeDraft = vi.spyOn(api, 'probeSourceDraft').mockResolvedValue(probeResult);
    const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
    render(<QueryClientProvider client={client}><SourceFormModal open source={source} groups={[group]} onClose={() => undefined} onSaved={() => undefined} /></QueryClientProvider>);
    const user = userEvent.setup();

    await user.click(screen.getByRole('button', { name: '测试连接' }));
    await waitFor(() => expect(probeDraft).toHaveBeenCalledWith({
      sourceId: 'rcd-1',
      endpoint: 'opc.tcp://127.0.0.1:4841',
      securityPolicy: 'Basic256Sha256',
      securityMode: 'SignAndEncrypt',
      username: 'operator',
      password: undefined,
      clearPassword: false,
    }));
    expect(await screen.findByText(/连接测试通过/)).toBeInTheDocument();
    expect(screen.getByText(/发现 24 个变量、3 个串口命令方法/)).toBeInTheDocument();
    expect(screen.getByText('发现服务端 Endpoint')).toBeInTheDocument();
    expect(screen.getByText('浏览并校验点表')).toBeInTheDocument();
  });

  it('allows leading underscore/hyphen on existing source IDs, locks fleet-managed Name/Endpoint, and warns when editing a default source', async () => {
    const legacyDefault: Source = { ...source, id: '_legacy-1', securityPolicy: 'None', securityMode: 'None', username: undefined, hasPassword: false };
    const defaultGroup: Group = { ...group, defaultSourceId: '_legacy-1' };
    const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
    render(<QueryClientProvider client={client}><SourceFormModal open source={legacyDefault} groups={[defaultGroup]} fleetManaged onClose={() => undefined} onSaved={() => undefined} /></QueryClientProvider>);
    const user = userEvent.setup();

    expect(screen.getByLabelText('显示名称')).toBeDisabled();
    expect(screen.getByLabelText('OPC UA Endpoint')).toBeDisabled();
    expect(screen.getByText(/由发布平台统一台账管理/)).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '保存并应用' })).toBeEnabled();

    await user.click(screen.getByRole('checkbox', { name: '启用该下级连接' }));
    expect(screen.getByText(/当前是逻辑组 Fire 的默认来源/)).toBeInTheDocument();
  });

  it('shows a visible validation error for an invalid Source ID in create mode', async () => {
    render(
      <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } })}>
        <SourceFormModal open groups={[group]} onClose={() => undefined} onSaved={() => undefined} />
      </QueryClientProvider>,
    );
    const user = userEvent.setup();
    const idInput = screen.getByLabelText('Source ID');
    const endpointInput = screen.getByLabelText('OPC UA Endpoint');
    const submit = screen.getByRole('button', { name: '保存并应用' });
    await user.type(idInput, '-bad');
    expect(screen.getByText(/Source ID 仅允许/)).toBeInTheDocument();
    expect(submit).toBeDisabled();

    await user.clear(idInput);
    await user.type(idInput, 'rcd_01');
    await user.clear(endpointInput);
    await user.type(endpointInput, 'opc.tcp://10.0.0.1:4841');
    expect(screen.queryByText(/Source ID 仅允许/)).not.toBeInTheDocument();
    expect(submit).toBeEnabled();
  });

  it('never blocks saving an existing or fleet-managed source when its legacy endpoint is unchanged', async () => {
    const legacyFleetSource: Source = {
      ...source,
      id: 'fleet-legacy',
      endpoint: 'opc.tcp://legacy_host:badport',
      securityPolicy: 'None',
      securityMode: 'None',
      username: undefined,
      hasPassword: false,
    };
    const update = vi.spyOn(api, 'updateSource').mockResolvedValue({ ...legacyFleetSource, enabled: false, revision: 3 });
    const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
    render(
      <QueryClientProvider client={client}>
        <SourceFormModal open source={legacyFleetSource} groups={[group]} fleetManaged onClose={() => undefined} onSaved={() => undefined} />
      </QueryClientProvider>,
    );
    const user = userEvent.setup();
    expect(screen.getByLabelText('OPC UA Endpoint')).toBeDisabled();
    expect(screen.getByText(/保留了历史 Endpoint 格式/)).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '保存并应用' })).toBeEnabled();

    await user.click(screen.getByRole('checkbox', { name: '启用该下级连接' }));
    await user.click(screen.getByRole('button', { name: '保存并应用' }));
    await waitFor(() => expect(update).toHaveBeenCalledWith('fleet-legacy', expect.objectContaining({
      endpoint: 'opc.tcp://legacy_host:badport',
      enabled: false,
    })));
  });

  it('preserves legacy None/None credentials and orphaned password on unrelated edits without silent wipe', async () => {
    const legacyNoneCreds: Source = {
      ...source,
      id: 'legacy-none-creds',
      endpoint: 'opc.tcp://legacy_node.local./',
      securityPolicy: 'None',
      securityMode: 'None',
      username: 'legacy_op',
      hasPassword: true,
    };
    const update = vi.spyOn(api, 'updateSource').mockResolvedValue({ ...legacyNoneCreds, name: 'Renamed', revision: 3 });
    const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
    const view = render(
      <QueryClientProvider client={client}>
        <SourceFormModal open source={legacyNoneCreds} groups={[group]} onClose={() => undefined} onSaved={() => undefined} />
      </QueryClientProvider>,
    );
    const user = userEvent.setup();

    expect(screen.getByLabelText('安全模式')).toHaveValue('none_credentials');
    expect(screen.getByLabelText('用户名')).toHaveValue('legacy_op');
    expect(screen.getByRole('checkbox', { name: '清除已保存的下级密码' })).not.toBeChecked();
    expect(screen.getByText(/保留了历史用户名或密码凭据/)).toBeInTheDocument();
    expect(screen.getByText(/未显式填写端口号/)).toBeInTheDocument();

    await user.clear(screen.getByLabelText('显示名称'));
    await user.type(screen.getByLabelText('显示名称'), 'Renamed');
    await user.click(screen.getByRole('button', { name: '保存并应用' }));
    await waitFor(() => expect(update).toHaveBeenCalledWith('legacy-none-creds', expect.objectContaining({
      name: 'Renamed',
      securityPolicy: 'None',
      securityMode: 'None',
      username: 'legacy_op',
      password: undefined,
    })));

    // Existing source with orphaned saved password (empty username + hasPassword=true) still allows unrelated edits and explicit clear.
    update.mockClear();
    const orphanSource: Source = { ...legacyNoneCreds, id: 'legacy-orphan', username: '', hasPassword: true };
    view.rerender(
      <QueryClientProvider client={client}>
        <SourceFormModal open source={orphanSource} groups={[group]} onClose={() => undefined} onSaved={() => undefined} />
      </QueryClientProvider>,
    );
    expect(screen.getByText(/未关联用户名的历史已保存密码/)).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '保存并应用' })).toBeEnabled();
    await user.click(screen.getByRole('button', { name: '保存并应用' }));
    await waitFor(() => expect(update).toHaveBeenCalledWith('legacy-orphan', expect.objectContaining({
      securityPolicy: 'None',
      securityMode: 'None',
      username: undefined,
      password: undefined,
    })));
    await waitFor(() => expect(screen.getByRole('checkbox', { name: '清除已保存的下级密码' })).toBeEnabled());

    update.mockClear();
    await user.click(screen.getByRole('checkbox', { name: '清除已保存的下级密码' }));
    expect(screen.getByRole('button', { name: '保存并应用' })).toBeEnabled();
    await user.click(screen.getByRole('button', { name: '保存并应用' }));
    await waitFor(() => expect(update).toHaveBeenCalledWith('legacy-orphan', expect.objectContaining({
      username: undefined,
      password: '',
    })));
  });

  it('preserves non-Basic256Sha256 legacy securityPolicy/securityMode on unrelated edits and allows voluntary upgrade', async () => {
    const legacyPolicySource: Source = {
      ...source,
      id: 'legacy-basic256',
      securityPolicy: 'Basic256',
      securityMode: 'Sign',
      username: 'sec_user',
      hasPassword: true,
    };
    const defaultGroup: Group = { ...group, defaultSourceId: 'legacy-basic256' };
    const update = vi.spyOn(api, 'updateSource').mockResolvedValue({ ...legacyPolicySource, name: 'Updated', revision: 3 });
    const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
    render(
      <QueryClientProvider client={client}>
        <SourceFormModal open source={legacyPolicySource} groups={[defaultGroup]} onClose={() => undefined} onSaved={() => undefined} />
      </QueryClientProvider>,
    );
    const user = userEvent.setup();

    expect(screen.getByLabelText('安全模式')).toHaveValue('legacy');
    expect(screen.getByText(/历史安全配置（Basic256 \/ Sign）/)).toBeInTheDocument();
    expect(screen.queryByText(/当前是逻辑组 Fire 的默认来源/)).not.toBeInTheDocument();
    expect(screen.getByLabelText('用户名')).toHaveValue('sec_user');

    await user.clear(screen.getByLabelText('显示名称'));
    await user.type(screen.getByLabelText('显示名称'), 'Updated');
    await user.click(screen.getByRole('button', { name: '保存并应用' }));
    await waitFor(() => expect(update).toHaveBeenCalledWith('legacy-basic256', expect.objectContaining({
      name: 'Updated',
      securityPolicy: 'Basic256',
      securityMode: 'Sign',
      username: 'sec_user',
      password: undefined,
    })));
    await waitFor(() => expect(screen.getByLabelText('安全模式')).toBeEnabled());

    // Voluntarily switching to standard secure mode preserves username and switches to Basic256Sha256/SignAndEncrypt.
    update.mockClear();
    await user.selectOptions(screen.getByLabelText('安全模式'), 'secure');
    expect(screen.getByLabelText('用户名')).toHaveValue('sec_user');
    await user.click(screen.getByRole('button', { name: '保存并应用' }));
    await waitFor(() => expect(update).toHaveBeenCalledWith('legacy-basic256', expect.objectContaining({
      securityPolicy: 'Basic256Sha256',
      securityMode: 'SignAndEncrypt',
      username: 'sec_user',
      password: undefined,
    })));
  });

  it.each([404, 405])('shows a friendly non-blocking message when draft probe returns HTTP %s against an older manager', async (status) => {
    vi.spyOn(api, 'probeSourceDraft').mockRejectedValue(new ApiError(status, { message: 'Not Found' }, `管理 API 返回 ${status}`));
    const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
    render(
      <QueryClientProvider client={client}>
        <SourceFormModal open source={source} groups={[group]} onClose={() => undefined} onSaved={() => undefined} />
      </QueryClientProvider>,
    );
    const user = userEvent.setup();
    await user.click(screen.getByRole('button', { name: '测试连接' }));
    expect(await screen.findByText('当前管理端版本不支持保存前测连，可直接保存')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '保存并应用' })).toBeEnabled();
  });
});
