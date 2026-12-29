import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, fireEvent, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { api, ApiError } from '../../api/client';
import { queryKeys } from '../../api/queries';
import type { Group, Source } from '../../api/types';
import { SetupWizard } from './SetupWizard';

const group: Group = { id: 'fire', name: 'fire', defaultSourceId: '', selectionRevision: 1, sourceCount: 0, goodPoints: 0, badPoints: 0, totalPoints: 0, pendingCommandCount: 0, status: 'good' };
const source: Source = { id: 'lower-a', name: 'lower-a', groupId: 'fire', endpoint: 'opc.tcp://192.168.10.46:4841', securityPolicy: 'None', securityMode: 'None', hasPassword: false, enabled: true, connectionState: 'Disconnected', sessionState: 'Inactive', subscriptionState: 'Inactive', catalogState: 'Discovering', reconnectCount: 0, monitoredCount: 0, goodPoints: 0, badPoints: 0, totalPoints: 0, revision: 1 };

afterEach(() => vi.restoreAllMocks());

function setup() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
  const onClose = vi.fn();
  const onComplete = vi.fn();
  const view = render(<QueryClientProvider client={client}><SetupWizard open onClose={onClose} onComplete={onComplete} /></QueryClientProvider>);
  return { ...view, client, user: userEvent.setup(), onClose, onComplete };
}

describe('first configuration transaction', () => {
  it('uses an explicit placeholder instead of pre-filling loopback and runs pre-save draft probe', async () => {
    const probeDraft = vi.spyOn(api, 'probeSourceDraft').mockResolvedValue({
      sourceId: '',
      endpoint: 'opc.tcp://192.168.10.46:4841',
      ok: true,
      endpointCount: 1,
      namespaceCount: 3,
      variableCount: 16,
      methodCount: 2,
      durationMs: 22,
      testedAt: '2026-04-01T00:00:00Z',
      stages: [
        { name: 'DiscoverEndpoints', ok: true, durationMs: 5 },
        { name: 'ConnectAndActivateSession', ok: true, durationMs: 7 },
        { name: 'ResolveNamespaceArray', ok: true, durationMs: 4 },
        { name: 'BrowseAndValidateCatalog', ok: true, durationMs: 6 },
      ],
    });
    const { user } = setup();
    const endpointInput = screen.getByLabelText('Endpoint');
    expect(endpointInput).toHaveValue('');
    expect(endpointInput).toHaveAttribute('placeholder', 'opc.tcp://192.168.x.x:4841');
    expect(screen.getByRole('button', { name: '测试连接' })).toBeDisabled();

    await user.type(endpointInput, 'opc.tcp://192.168.10.46:4840');
    expect(screen.getByText(/端口 4840 是管理端自身的 OPC UA 服务端口/)).toBeInTheDocument();

    await user.clear(endpointInput);
    await user.type(endpointInput, 'opc.tcp://192.168.10.46:4841');
    await user.click(screen.getByRole('button', { name: '测试连接' }));
    await waitFor(() => expect(probeDraft).toHaveBeenCalledWith({
      endpoint: 'opc.tcp://192.168.10.46:4841',
      securityPolicy: 'None',
      securityMode: 'None',
      username: undefined,
      password: undefined,
    }));
    expect(await screen.findByText(/连接测试通过/)).toBeInTheDocument();
    expect(screen.getByText(/发现 16 个变量、2 个串口命令方法/)).toBeInTheDocument();
  });

  it('freezes the confirmed parameters and prevents closing or resubmitting during creation', async () => {
    let finish!: (value: Group) => void;
    const pending = new Promise<Group>((resolve) => { finish = resolve; });
    const createGroup = vi.spyOn(api, 'createGroup').mockReturnValue(pending);
    const createSource = vi.spyOn(api, 'createSource').mockResolvedValue(source);
    const { user, onClose, onComplete } = setup();
    await user.type(screen.getByLabelText('Group ID'), 'fire');
    await user.type(screen.getByLabelText('Source ID'), 'lower-a');
    await user.type(screen.getByLabelText('Endpoint'), 'opc.tcp://192.168.10.46:4841');
    await user.click(screen.getByRole('button', { name: '创建并开始连接' }));
    await waitFor(() => expect(createGroup).toHaveBeenCalledOnce());
    expect(screen.getByLabelText('Group ID')).toBeDisabled();
    expect(screen.getByLabelText('Source ID')).toBeDisabled();
    expect(screen.getByLabelText('Endpoint')).toBeDisabled();
    expect(screen.getByRole('button', { name: '取消' })).toBeDisabled();
    await user.click(screen.getByRole('button', { name: '关闭弹窗' }));
    await user.keyboard('{Escape}');
    fireEvent.submit(document.getElementById('setup-wizard-form')!);
    expect(onClose).not.toHaveBeenCalled();
    expect(createGroup).toHaveBeenCalledOnce();
    await act(async () => { finish(group); await pending; });
    await waitFor(() => expect(onComplete).toHaveBeenCalledOnce());
    expect(createSource).toHaveBeenCalledOnce();
    expect(createSource).toHaveBeenCalledWith(expect.objectContaining({ id: 'lower-a', groupId: 'fire' }));
    expect(onClose).toHaveBeenCalledOnce();
  });

  it('invalidates groups immediately after createGroup succeeds even if createSource fails, and resets all state on close', async () => {
    const createGroup = vi.spyOn(api, 'createGroup').mockResolvedValue(group);
    const createSource = vi.spyOn(api, 'createSource').mockRejectedValueOnce(new Error('初次来源失败')).mockResolvedValueOnce({ ...source, id: 'lower-b' });
    const { client, user, onClose, onComplete } = setup();
    const invalidate = vi.spyOn(client, 'invalidateQueries');
    await user.type(screen.getByLabelText('Group ID'), 'fire');
    await user.type(screen.getByLabelText('Source ID'), 'lower-a');
    await user.type(screen.getByLabelText('Endpoint'), 'opc.tcp://192.168.10.46:4841');
    await user.click(screen.getByRole('button', { name: '创建并开始连接' }));
    await screen.findByText(/初次来源失败/);
    expect(invalidate).toHaveBeenCalledWith({ queryKey: queryKeys.groups });
    expect(screen.getByLabelText('Group ID')).toBeDisabled();
    expect(screen.getByLabelText('Source ID')).toBeEnabled();

    await user.clear(screen.getByLabelText('Source ID'));
    await user.type(screen.getByLabelText('Source ID'), 'lower-b');
    await user.click(screen.getByRole('button', { name: '创建并开始连接' }));
    await waitFor(() => expect(onComplete).toHaveBeenCalledOnce());
    expect(createGroup).toHaveBeenCalledOnce();
    expect(createSource).toHaveBeenCalledTimes(2);
    expect(createSource).toHaveBeenLastCalledWith(expect.objectContaining({ id: 'lower-b', groupId: 'fire' }));
    expect(onClose).toHaveBeenCalledOnce();
    // State is reset after completion.
    expect(screen.getByLabelText('Group ID')).toHaveValue('');
    expect(screen.getByLabelText('Source ID')).toHaveValue('');
    expect(screen.getByLabelText('Endpoint')).toHaveValue('');
  });

  it('resets credentials and errors when closed before completion', async () => {
    const { user, onClose } = setup();
    await user.type(screen.getByLabelText('Group ID'), 'fire');
    await user.type(screen.getByLabelText('Source ID'), 'lower-a');
    await user.type(screen.getByLabelText('Endpoint'), 'opc.tcp://192.168.10.46:4841');
    await user.selectOptions(screen.getByLabelText('安全模式'), 'secure');
    await user.selectOptions(screen.getByLabelText('身份认证'), 'credentials');
    await user.type(screen.getByLabelText('用户名'), 'user1');
    await user.type(screen.getByLabelText('密码'), 'secret123');
    await user.click(screen.getByRole('button', { name: '取消' }));
    expect(onClose).toHaveBeenCalledOnce();
    expect(screen.getByLabelText('Group ID')).toHaveValue('');
    expect(screen.getByLabelText('安全模式')).toHaveValue('none');
    expect(screen.queryByLabelText('密码')).not.toBeInTheDocument();
  });

  it('strips username and password when switching back to None security mode before submit', async () => {
    vi.spyOn(api, 'createGroup').mockResolvedValue(group);
    const createSource = vi.spyOn(api, 'createSource').mockResolvedValue(source);
    const { user, onComplete } = setup();
    await user.type(screen.getByLabelText('Group ID'), 'fire');
    await user.type(screen.getByLabelText('Source ID'), 'lower-a');
    await user.type(screen.getByLabelText('Endpoint'), 'opc.tcp://192.168.10.46:4841');
    await user.selectOptions(screen.getByLabelText('安全模式'), 'secure');
    await user.selectOptions(screen.getByLabelText('身份认证'), 'credentials');
    expect(screen.getByRole('button', { name: '创建并开始连接' })).toBeDisabled();
    await user.type(screen.getByLabelText('用户名'), 'operator');
    await user.type(screen.getByLabelText('密码'), 'secret123');
    await user.selectOptions(screen.getByLabelText('安全模式'), 'none');
    await user.click(screen.getByRole('button', { name: '创建并开始连接' }));
    await waitFor(() => expect(onComplete).toHaveBeenCalledOnce());
    expect(createSource).toHaveBeenCalledWith(expect.objectContaining({
      securityPolicy: 'None',
      securityMode: 'None',
      username: undefined,
      password: undefined,
    }));
  });

  it('validates Group ID, Source ID, and Endpoint before allowing submit', async () => {
    const { user } = setup();
    const submit = screen.getByRole('button', { name: '创建并开始连接' });
    await user.type(screen.getByLabelText('Group ID'), '-bad-group');
    expect(screen.getByText(/Group ID 仅允许/)).toBeInTheDocument();
    expect(submit).toBeDisabled();

    await user.clear(screen.getByLabelText('Group ID'));
    await user.type(screen.getByLabelText('Group ID'), 'fire');
    await user.type(screen.getByLabelText('Source ID'), 'bad id');
    expect(screen.getByText(/Source ID 仅允许/)).toBeInTheDocument();
    expect(submit).toBeDisabled();

    await user.clear(screen.getByLabelText('Source ID'));
    await user.type(screen.getByLabelText('Source ID'), 'lower-a');
    await user.type(screen.getByLabelText('Endpoint'), 'opc.tcp://192.168.10.46');
    expect(screen.getByText(/未显式填写端口号/)).toBeInTheDocument();
    expect(submit).toBeEnabled();

    await user.clear(screen.getByLabelText('Endpoint'));
    await user.type(screen.getByLabelText('Endpoint'), 'opc.tcp://192.168.10.46:0');
    expect(screen.getByText(/端口号必须为 1–65535/)).toBeInTheDocument();
    expect(submit).toBeDisabled();

    await user.clear(screen.getByLabelText('Endpoint'));
    await user.type(screen.getByLabelText('Endpoint'), 'http://127.0.0.1:4841');
    expect(screen.getByText(/请输入合法的 opc.tcp Endpoint/)).toBeInTheDocument();
    expect(submit).toBeDisabled();

    await user.clear(screen.getByLabelText('Endpoint'));
    await user.type(screen.getByLabelText('Endpoint'), 'opc.tcp://192.168.10.46:4841');
    expect(submit).toBeEnabled();
  });

  it('shows a non-blocking mixed-version fallback notice when probe returns 404 and supports legacy None with credentials', async () => {
    vi.spyOn(api, 'probeSourceDraft').mockRejectedValue(new ApiError(404, { message: 'not found' }, '管理 API 返回 404'));
    vi.spyOn(api, 'createGroup').mockResolvedValue(group);
    const createSource = vi.spyOn(api, 'createSource').mockResolvedValue(source);
    const { user, onComplete } = setup();

    await user.type(screen.getByLabelText('Group ID'), 'fire');
    await user.type(screen.getByLabelText('Source ID'), 'lower-legacy');
    await user.type(screen.getByLabelText('Endpoint'), 'opc.tcp://rcd_legacy_01.local.');
    await user.selectOptions(screen.getByLabelText('安全模式'), 'none_credentials');
    expect(screen.getByText(/用户名与密码将以明文传输/)).toBeInTheDocument();
    await user.type(screen.getByLabelText('用户名'), 'legacy_user');
    await user.type(screen.getByLabelText('密码'), 'legacy_pass');

    await user.click(screen.getByRole('button', { name: '测试连接' }));
    expect(await screen.findByText('当前管理端版本不支持保存前测连，可直接保存')).toBeInTheDocument();

    const submit = screen.getByRole('button', { name: '创建并开始连接' });
    expect(submit).toBeEnabled();
    await user.click(submit);
    await waitFor(() => expect(onComplete).toHaveBeenCalledOnce());
    expect(createSource).toHaveBeenCalledWith(expect.objectContaining({
      endpoint: 'opc.tcp://rcd_legacy_01.local.',
      securityPolicy: 'None',
      securityMode: 'None',
      username: 'legacy_user',
      password: 'legacy_pass',
    }));
  });
});
