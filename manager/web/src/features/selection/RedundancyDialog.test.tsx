import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, expect, it, vi } from 'vitest';
import * as api from '../../api/redundancy';
import type { Group, Source, UaSession } from '../../api/types';
import { RedundancyDialog } from './RedundancyDialog';

afterEach(() => vi.restoreAllMocks());
const group: Group = { id: 'g', name: '组', defaultSourceId: 'a', selectionRevision: 1, sourceCount: 2, goodPoints: 1, badPoints: 0, totalPoints: 1, pendingCommandCount: 0, status: 'good' };
const sources = ['a', 'b'].map((id) => ({ id, groupId: 'g', name: id })) as Source[];
const sessions: UaSession[] = [{ id: 's', clientName: 'Test', remoteAddress: '127.0.0.1', selectionRevision: 3, selectedSources: { g: 'a' }, routeRevisions: { g: 3 } }];
function setup() {
  const view: api.RedundancyView = { policy: { group_id: 'g', revision: 2, enabled: false, default_automatic: false, priority: ['a', 'b'], failure_seconds: 5, healthy_seconds: 5, cooldown_seconds: 30, compare_enabled: false, left_source_id: 'a', right_source_id: 'b', difference_seconds: 5, absolute_tolerance: 0, relative_tolerance: 0, max_skew_ms: 2000 }, routes: { s: { source_id: 'a', revision: 3, automatic: false } }, health: [], comparison_state: 'Disabled', compared_count: 0, skipped_count: 0, difference_count: 0, differences: [], last_error: '', last_switch_reason: '' };
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity }, mutations: { retry: false } } });
  client.setQueryData(api.redundancyKey('g'), view);
  vi.spyOn(api, 'getRedundancy').mockImplementation(async () => client.getQueryData<api.RedundancyView>(api.redundancyKey('g'))!);
  const save = vi.spyOn(api, 'saveRedundancy').mockImplementation(async (p) => p);
  const mode = vi.spyOn(api, 'setSessionAutomatic').mockResolvedValue(undefined);
  render(<QueryClientProvider client={client}><RedundancyDialog group={group} sources={sources} sessions={sessions} onClose={() => {}} /></QueryClientProvider>);
  return { client, view, save, mode, user: userEvent.setup() };
}

it('keeps both features off by default in separate policy cards and requires explicit confirmation', async () => {
  const { user, save } = setup();
  expect(screen.getByRole('tab', { name: '策略配置' })).toHaveAttribute('aria-selected', 'true');
  expect(screen.getByRole('heading', { name: '自动切源策略' })).toBeInTheDocument();
  expect(screen.getByRole('heading', { name: '差异告警策略' })).toBeInTheDocument();
  expect(screen.getByRole('checkbox', { name: /开启本组自动切源/ })).not.toBeChecked();
  expect(screen.getByRole('checkbox', { name: /开启后台持续差异告警/ })).not.toBeChecked();
  expect(screen.getByRole('button', { name: '保存策略' })).toBeDisabled();
  await user.click(screen.getByRole('checkbox', { name: /开启本组自动切源/ }));
  await user.click(screen.getByRole('checkbox', { name: /开启后台持续差异告警/ }));
  await user.click(screen.getByRole('checkbox', { name: /已确认本组物理设备/ }));
  await user.click(screen.getByRole('button', { name: '保存策略' }));
  await waitFor(() => expect(save).toHaveBeenCalledWith(expect.objectContaining({ revision: 2, enabled: true, compare_enabled: true, default_automatic: false }), expect.anything()));
});

it('does not silently replace dirty policy when a newer revision arrives', async () => {
  const { client, view, user, save } = setup();
  await user.click(screen.getByRole('checkbox', { name: /开启本组自动切源/ }));
  act(() => client.setQueryData(api.redundancyKey('g'), { ...view, policy: { ...view.policy, revision: 3 } }));
  expect(await screen.findByText(/策略已被其他操作修改/)).toBeInTheDocument();
  expect(screen.getByRole('checkbox', { name: /开启本组自动切源/ })).toBeChecked();
  expect(screen.getByRole('button', { name: '保存策略' })).toBeDisabled();
  expect(save).not.toHaveBeenCalled();
});

it('stages Session participation changes until the explicit save button is clicked', async () => {
  const { client, view, mode, user } = setup();
  act(() => client.setQueryData(api.redundancyKey('g'), { ...view, policy: { ...view.policy, enabled: true } }));
  await user.click(screen.getByRole('tab', { name: /会话参与与实时比对/ }));
  await waitFor(() => expect(screen.getByRole('option', { name: '跟随自动' })).not.toBeDisabled());
  const saveButton = screen.getByRole('button', { name: '保存会话参与设置' });
  expect(saveButton).toBeDisabled();

  await user.selectOptions(screen.getByRole('combobox', { name: 's 参与方式' }), 'auto');
  expect(mode).not.toHaveBeenCalled();
  expect(screen.getByText(/已暂存 1 个会话修改/)).toBeInTheDocument();
  expect(saveButton).toBeEnabled();

  await user.click(saveButton);
  await waitFor(() => expect(mode).toHaveBeenCalledWith('g', 's', true, 3));
  expect(await screen.findByText(/已保存 1 个会话的自动切源参与设置/)).toBeInTheDocument();
});

it('preserves unsaved drafts across tabs and allows resetting staged session changes', async () => {
  const { client, view, mode, user } = setup();
  act(() => client.setQueryData(api.redundancyKey('g'), { ...view, policy: { ...view.policy, enabled: true } }));
  await user.click(screen.getByRole('checkbox', { name: /组默认来源也自动切换/ }));
  await user.click(screen.getByRole('tab', { name: /会话参与与实时比对/ }));
  await user.selectOptions(screen.getByRole('combobox', { name: 's 参与方式' }), 'auto');
  expect(mode).not.toHaveBeenCalled();

  await user.click(screen.getByRole('tab', { name: '策略配置' }));
  expect(screen.getByRole('checkbox', { name: /组默认来源也自动切换/ })).toBeChecked();

  await user.click(screen.getByRole('tab', { name: /会话参与与实时比对/ }));
  expect(screen.getByRole('combobox', { name: 's 参与方式' })).toHaveValue('auto');
  await user.click(screen.getByRole('button', { name: '重置修改' }));
  expect(screen.getByRole('combobox', { name: 's 参与方式' })).toHaveValue('manual');
  expect(screen.getByRole('button', { name: '保存会话参与设置' })).toBeDisabled();
  expect(mode).not.toHaveBeenCalled();
});

it('updates cached policy revision immediately on save so stale alert does not flash before refetch finishes', async () => {
  const { view, save, user } = setup();
  let finishRefetch!: (next: api.RedundancyView) => void;
  vi.spyOn(api, 'getRedundancy').mockImplementation(() => new Promise<api.RedundancyView>((resolve) => { finishRefetch = resolve; }));
  const savedPolicy = { ...view.policy, enabled: true, revision: 3 };
  save.mockResolvedValueOnce(savedPolicy);
  await user.click(screen.getByRole('checkbox', { name: /开启本组自动切源/ }));
  await user.click(screen.getByRole('checkbox', { name: /已确认本组物理设备/ }));
  await user.click(screen.getByRole('button', { name: '保存策略' }));
  expect(await screen.findByText(/策略已保存/)).toBeInTheDocument();
  expect(screen.queryByText(/策略已被其他操作修改/)).not.toBeInTheDocument();
  await act(async () => { finishRefetch({ ...view, policy: savedPolicy }); });
  expect(screen.queryByText(/策略已被其他操作修改/)).not.toBeInTheDocument();
});

it('reports succeeded sessions alongside failures on partial batch save, prunes detached sessions, and blocks modal close while saving', async () => {
  const twoSessions: UaSession[] = [
    { id: 's1', clientName: 'Client 1', remoteAddress: '127.0.0.1', selectionRevision: 3, selectedSources: { g: 'a' }, routeRevisions: { g: 3 } },
    { id: 's2', clientName: 'Client 2', remoteAddress: '127.0.0.2', selectionRevision: 4, selectedSources: { g: 'a' }, routeRevisions: { g: 4 } },
  ];
  const view: api.RedundancyView = {
    policy: { group_id: 'g', revision: 2, enabled: true, default_automatic: false, priority: ['a', 'b'], failure_seconds: 5, healthy_seconds: 5, cooldown_seconds: 30, compare_enabled: false, left_source_id: 'a', right_source_id: 'b', difference_seconds: 5, absolute_tolerance: 0, relative_tolerance: 0, max_skew_ms: 2000 },
    routes: {
      s1: { source_id: 'a', revision: 3, automatic: false },
      s2: { source_id: 'a', revision: 4, automatic: false },
    },
    health: [],
    comparison_state: 'Disabled',
    compared_count: 0,
    skipped_count: 0,
    difference_count: 0,
    differences: [],
    last_error: '',
    last_switch_reason: '',
  };
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity }, mutations: { retry: false } } });
  client.setQueryData(api.redundancyKey('g'), view);
  vi.spyOn(api, 'getRedundancy').mockResolvedValue(view);
  let resolveFirst!: () => void;
  const firstPending = new Promise<void>((resolve) => { resolveFirst = resolve; });
  vi.spyOn(api, 'setSessionAutomatic')
    .mockImplementationOnce(() => firstPending)
    .mockRejectedValueOnce(new Error('session s2 conflict'));
  const onClose = vi.fn();
  const user = userEvent.setup();
  const renderDialog = (activeSessions: UaSession[]) => (
    <QueryClientProvider client={client}>
      <RedundancyDialog group={group} sources={sources} sessions={activeSessions} onClose={onClose} />
    </QueryClientProvider>
  );
  const rendered = render(renderDialog(twoSessions));

  await user.click(screen.getByRole('tab', { name: /会话参与与实时比对/ }));
  await user.selectOptions(screen.getByRole('combobox', { name: 's1 参与方式' }), 'auto');
  await user.selectOptions(screen.getByRole('combobox', { name: 's2 参与方式' }), 'auto');
  await user.click(screen.getByRole('button', { name: '保存会话参与设置' }));

  // Modal close is blocked while savingSessions is active.
  await user.click(screen.getByRole('button', { name: '关闭弹窗' }));
  await user.keyboard('{Escape}');
  expect(onClose).not.toHaveBeenCalled();

  await act(async () => { resolveFirst(); await firstPending; });
  expect(await screen.findByText(/部分保存成功：已保存 1 个会话/)).toBeInTheDocument();
  expect(screen.getByText(/其余 1 个会话保存失败.*session s2 conflict/)).toBeInTheDocument();

  // Detached session s2 is pruned from stagedSessions and does not resurrect when it reconnects.
  rendered.rerender(renderDialog([twoSessions[0]]));
  rendered.rerender(renderDialog(twoSessions));
  expect(screen.getByRole('combobox', { name: 's2 参与方式' })).toHaveValue('manual');
  expect(screen.getByRole('button', { name: '保存会话参与设置' })).toBeDisabled();

  // Closing works again after saving finishes.
  await user.click(screen.getByRole('button', { name: '关闭弹窗' }));
  expect(onClose).toHaveBeenCalledOnce();
});

it('shows explicit command-lock hint and client name in monitor tab when commands are pending', async () => {
  const lockedGroup: Group = { ...group, pendingCommandCount: 2 };
  const view: api.RedundancyView = {
    policy: { group_id: 'g', revision: 2, enabled: true, default_automatic: false, priority: ['a', 'b'], failure_seconds: 5, healthy_seconds: 5, cooldown_seconds: 30, compare_enabled: false, left_source_id: 'a', right_source_id: 'b', difference_seconds: 5, absolute_tolerance: 0, relative_tolerance: 0, max_skew_ms: 2000 },
    routes: { s: { source_id: 'a', revision: 3, automatic: false } },
    health: [],
    comparison_state: 'Disabled',
    compared_count: 0,
    skipped_count: 0,
    difference_count: 0,
    differences: [],
    last_error: '',
    last_switch_reason: '',
  };
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity }, mutations: { retry: false } } });
  client.setQueryData(api.redundancyKey('g'), view);
  vi.spyOn(api, 'getRedundancy').mockResolvedValue(view);
  const user = userEvent.setup();
  render(<QueryClientProvider client={client}><RedundancyDialog group={lockedGroup} sources={sources} sessions={sessions} onClose={() => {}} /></QueryClientProvider>);

  await user.click(screen.getByRole('tab', { name: /会话参与与实时比对/ }));
  expect(screen.getByText(/本组有 2 条待处理命令，会话参与方式设置已锁定/)).toBeInTheDocument();
  expect(screen.getByText('Test')).toBeInTheDocument();
  expect(screen.getByText('暂无来源资格检测记录。')).toBeInTheDocument();
  expect(screen.getByRole('combobox', { name: 's 参与方式' })).toBeDisabled();
});
