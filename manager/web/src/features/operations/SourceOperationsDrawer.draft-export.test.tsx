import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router-dom';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { operationKeys, operationsApi, type ConfigDocument, type OperationsCapabilities } from '../../api/operations';
import { processApi } from '../../api/process';
import type { Source } from '../../api/types';
import { downloadText } from '../../lib/download';
import SourceOperationsDrawer from './SourceOperationsDrawer';

vi.mock('../../lib/download', async (importOriginal) => ({ ...await importOriginal<typeof import('../../lib/download')>(), downloadText: vi.fn() }));

const source: Source = { id: 'lower-export', name: '下级', groupId: 'group-1', endpoint: 'opc.tcp://lower:4840', securityPolicy: 'None', securityMode: 'None', hasPassword: false, enabled: true, connectionState: 'Connected', sessionState: 'Active', subscriptionState: 'Active', catalogState: 'Ready', reconnectCount: 0, monitoredCount: 1, goodPoints: 1, badPoints: 0, totalPoints: 1, revision: 2 };
const target = { id: source.id, revision: source.revision };

function fixture() {
  const baseline: ConfigDocument = { source_id: source.id, source_revision: 2, name: 'config.toml', kind: 'toml', revision: 'original-file', active_revision: 'original-file', restart_required: false, size_bytes: 22, content: 'command_retry_count=3\n', backups: [] };
  const capabilities: OperationsCapabilities = { source_id: source.id, source_revision: 2, supported: true, schema_version: 1, features: ['configuration', 'configuration_forms', 'logs'], max_config_bytes: 2_097_152, max_log_bytes: 65_536, configuration_apply: 'restart' };
  vi.spyOn(operationsApi, 'capabilities').mockResolvedValue(capabilities);
  vi.spyOn(processApi, 'binding').mockResolvedValue({ source_id: source.id, source_revision: 2, revision: 0, agent_url: '', instance_id: '' });
  vi.spyOn(operationsApi, 'configs').mockResolvedValue({ source_id: source.id, source_revision: 2, items: [baseline] });
  vi.spyOn(operationsApi, 'config').mockResolvedValue(baseline);
  const prepare = vi.spyOn(operationsApi, 'prepare').mockImplementation(async (_target, _name, content) => ({
    source_id: source.id, source_revision: 2, content,
    fields: [{ path: ['command_retry_count'], key: 'command_retry_count', label: '命令下发次数', hint: '', kind: 'integer', value: 3, options: [], inherited: false, readonly: false }],
  }));
  const validate = vi.spyOn(operationsApi, 'validate').mockResolvedValue({ valid: true, errors: [], warnings: [], restart_required: true });
  const save = vi.spyOn(operationsApi, 'save').mockResolvedValue(baseline);
  const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
  const onClose = vi.fn();
  const content = (current: Source, sourceDeleted = false) => <QueryClientProvider client={client}><MemoryRouter><SourceOperationsDrawer source={current} sourceDeleted={sourceDeleted} onClose={onClose} /></MemoryRouter></QueryClientProvider>;
  const view = render(content(source));
  return { ...view, baseline, capabilities, prepare, validate, save, client, onClose, replaceSource: (current: Source, sourceDeleted = false) => view.rerender(content(current, sourceDeleted)) };
}

async function editParameter() {
  const user = userEvent.setup();
  const input = await screen.findByLabelText('命令下发次数', undefined, { timeout: 3000 });
  fireEvent.change(input, { target: { value: '5' } });
  return user;
}

async function exportRecord(user: ReturnType<typeof userEvent.setup>) {
  await user.click(screen.getByText('导入、下载与备份（可选）'));
  expect(screen.getByRole('button', { name: '下载草稿' })).toBeDisabled();
  const button = screen.getByRole('button', { name: '下载完整编辑记录（JSON）' });
  expect(button).toBeEnabled();
  await user.click(button);
  const calls = vi.mocked(downloadText).mock.calls;
  const [name, content, type] = calls[calls.length - 1]!;
  expect(name).toBe('lower-export-config.toml.edit-record.json');
  expect(type).toBe('application/json;charset=utf-8');
  return JSON.parse(content);
}

afterEach(() => { vi.restoreAllMocks(); vi.clearAllMocks(); });

describe('configuration draft preservation when writes are locked', () => {
  it.each(['source-changed', 'offline', 'source-deleted', 'file-stale'] as const)('exports pending parameter edits without a lower request after %s', async (reason) => {
    const view = fixture();
    const user = await editParameter();
    if (reason === 'source-changed') view.replaceSource({ ...source, revision: 3, endpoint: 'opc.tcp://changed:4840' });
    else if (reason === 'offline') view.replaceSource({ ...source, connectionState: 'Disconnected' });
    else if (reason === 'source-deleted') view.replaceSource(source, true);
    else await act(async () => { view.client.setQueryData(operationKeys.config(target, 'config.toml'), { ...view.baseline, revision: 'other-file', content: '# external change' }); });
    await waitFor(() => expect(screen.getByLabelText('命令下发次数')).toBeDisabled());
    const prepareCalls = view.prepare.mock.calls.length;
    const record = await exportRecord(user);
    expect(record).toMatchObject({
      source: { id: source.id, revision: 2 }, file: { name: 'config.toml', revision: 'original-file' },
      baseline: { content: view.baseline.content, source_id: source.id, source_revision: 2 },
      draft: { content: view.baseline.content, parameter_edits: { command_retry_count: '5' } },
    });
    expect(record.notice).toContain('尚未合并为可下发配置');
    expect(view.prepare).toHaveBeenCalledTimes(prepareCalls);
    expect(view.validate).not.toHaveBeenCalled(); expect(view.save).not.toHaveBeenCalled();
    expect(screen.getByRole('button', { name: '保存到下级' })).toBeDisabled();
    await user.click(screen.getByRole('button', { name: '关闭详情' }));
    expect(screen.getByRole('dialog', { name: '放弃未保存的配置草稿？' })).toBeInTheDocument();
    expect(view.onClose).not.toHaveBeenCalled();
    view.client.clear();
  });

  it('keeps validated raw and unmerged parameter drafts dirty when form capability disappears and returns', async () => {
    const view = fixture(); const user = userEvent.setup();
    await screen.findByLabelText('命令下发次数', undefined, { timeout: 3000 });
    await user.click(screen.getByText('配置原文（高级编辑；点表 CSV 也在此编辑）'));
    const raw = screen.getByLabelText('配置内容 config.toml');
    const rawDraft = '# raw draft\ncommand_retry_count=3\n';
    fireEvent.change(raw, { target: { value: rawDraft } });
    await waitFor(() => expect(screen.getByLabelText('命令下发次数')).toBeEnabled(), { timeout: 3000 });
    await user.click(screen.getByRole('button', { name: '校验当前草稿' }));
    await waitFor(() => expect(screen.getByRole('button', { name: '保存到下级' })).toBeEnabled(), { timeout: 3000 });
    const input = screen.getByLabelText('命令下发次数');
    fireEvent.change(input, { target: { value: '5' } });
    expect(screen.getByRole('button', { name: '保存到下级' })).toBeDisabled();

    await act(async () => { view.client.setQueryData(operationKeys.capabilities(target), { ...view.capabilities, features: ['configuration', 'logs'] }); });
    expect(await screen.findByText(/参数表单能力已不可用/)).toBeInTheDocument();
    expect(screen.queryByLabelText('命令下发次数')).not.toBeInTheDocument();
    expect(screen.getByRole('button', { name: '保存到下级' })).toBeDisabled();
    expect(screen.getByRole('tab', { name: '日志' })).toBeDisabled();
    expect(screen.getByLabelText('配置文件')).toBeDisabled();
    const record = await exportRecord(user);
    expect(record.draft).toMatchObject({ content: rawDraft, parameter_edits: { command_retry_count: '5' } });
    expect(record.baseline.content).toBe(view.baseline.content);

    await act(async () => { view.client.setQueryData(operationKeys.capabilities(target), view.capabilities); });
    expect(await screen.findByLabelText('命令下发次数', undefined, { timeout: 3000 })).toHaveValue(5);
    expect(screen.getByRole('button', { name: '保存到下级' })).toBeDisabled();
    expect(view.validate).toHaveBeenCalledTimes(1); expect(view.save).not.toHaveBeenCalled();
    await user.click(screen.getByRole('button', { name: '关闭详情' }));
    const dialog = screen.getByRole('dialog', { name: '放弃未保存的配置草稿？' });
    await user.click(within(dialog).getByRole('button', { name: '保留草稿，继续编辑' }));
    expect(screen.getByLabelText('命令下发次数')).toHaveValue(5);
    view.client.clear();
  }, 10_000);
});
