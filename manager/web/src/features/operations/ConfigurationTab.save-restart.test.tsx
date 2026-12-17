import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { useState } from 'react';
import { MemoryRouter } from 'react-router-dom';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { operationKeys, operationsApi, type ConfigDocument } from '../../api/operations';
import { ConfigurationTab } from './ConfigurationTab';
import { readConfigurationDraft, rememberConfigurationDraft } from './configurationDrafts';

const target = { id: 'sync-isolated', revision: 7 };
const filename = 'configuration-set.toml';
const baseline: ConfigDocument = { source_id: target.id, source_revision: target.revision, name: filename,
  kind: 'toml', revision: 'file-old', active_revision: 'file-old', restart_required: false,
  size_bytes: 19, content: 'send_on_change=false\n', backups: [] };

function fixture() {
  let current = baseline;
  const files = vi.spyOn(operationsApi, 'configs').mockImplementation(async () => ({ source_id: target.id, source_revision: target.revision, items: [current] }));
  const config = vi.spyOn(operationsApi, 'config').mockImplementation(async () => current);
  vi.spyOn(operationsApi, 'validate').mockResolvedValue({ valid: true, errors: [], warnings: [], restart_required: true });
  const save = vi.spyOn(operationsApi, 'save').mockImplementation(async (_target, _revision, _name, content) => {
    current = { ...baseline, revision: 'file-saved', content, restart_required: true };
    return current;
  });
  const restarted = vi.fn();
  function Harness() {
    const [configuration, setConfiguration] = useState(true);
    return configuration ? <><ConfigurationTab target={target} writable maxBytes={2_097_152} communicationProfiles acquisition={false}
      onDirtyChange={() => {}} onBusyChange={() => {}} onRestartRequested={(intent) => { restarted(intent); setConfiguration(false); }} />
      <button onClick={() => setConfiguration(false)}>离开配置</button></>
      : <><p>隔离进程页</p><button onClick={() => setConfiguration(true)}>返回配置</button></>;
  }
  const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
  const view = render(<QueryClientProvider client={client}><MemoryRouter><Harness /></MemoryRouter></QueryClientProvider>);
  return { ...view, client, files, config, save, restarted };
}

it('checks only the latest typed text against the captured source, without saving or restarting', async () => {
  const { save, restarted } = fixture();
  const editor = await screen.findByLabelText(`配置内容 ${filename}`);
  const validation = vi.mocked(operationsApi.validate);
  let resolveFirst!: (x: Awaited<ReturnType<typeof operationsApi.validate>>) => void;
  validation.mockImplementationOnce(() => new Promise(resolve => { resolveFirst = resolve; }));
  fireEvent.change(editor, { target: { value: 'send_on_change=tr' } });
  fireEvent.change(editor, { target: { value: 'send_on_change=true' } });
  await waitFor(() => expect(validation).toHaveBeenCalledTimes(1), { timeout: 3000 });
  expect(validation).toHaveBeenCalledWith(target.id, filename, 'send_on_change=true', target.revision, expect.any(AbortSignal));
  fireEvent.change(editor, { target: { value: 'send_on_change=false # edited' } });
  expect(validation.mock.calls[0][4]?.aborted).toBe(true);
  await act(async () => resolveFirst({ valid: true, errors: [], warnings: [], restart_required: true }));
  expect(screen.getByRole('button', { name: '保存到下级' })).toBeDisabled();
  await waitFor(() => expect(screen.getByRole('button', { name: '保存到下级' })).toBeEnabled(), { timeout: 3000 });
  expect(validation).toHaveBeenCalledTimes(2);
  expect(save).not.toHaveBeenCalled();
  expect(restarted).not.toHaveBeenCalled();
});

async function prepareDraft() {
  const user = userEvent.setup();
  const editor = await screen.findByLabelText(`配置内容 ${filename}`);
  await user.clear(editor); await user.type(editor, 'send_on_change=true\n');
  await user.click(screen.getByRole('button', { name: '校验当前草稿' }));
  await waitFor(() => expect(screen.getByRole('button', { name: '保存并申请重启通信程序' })).toBeEnabled());
  return user;
}

afterEach(() => vi.restoreAllMocks());

describe('configuration save before an immediate restart-tab unmount', () => {
  it('retains the editor and read-only draft after a background refresh fails, and restores saving only after reading recovers', async () => {
    const view = fixture(); const user = await prepareDraft();
    const editor = screen.getByLabelText(`配置内容 ${filename}`);
    view.files.mockRejectedValue(new Error('列表刷新中断')); view.config.mockRejectedValue(new Error('文件刷新中断'));
    await act(async () => { await view.client.invalidateQueries({ queryKey: operationKeys.source(target) }); });
    await screen.findByText('无法刷新配置文件列表');
    expect(screen.getByText('文件刷新失败，草稿保持不变')).toBeInTheDocument();
    expect(editor).toHaveValue('send_on_change=true\n'); expect(editor).toBeDisabled();
    const actionbar = within(screen.getByRole('region', { name: '配置校验与保存' }));
    expect(actionbar.getByRole('button', { name: '校验当前草稿' })).toBeDisabled();
    expect(actionbar.getByRole('button', { name: '保存到下级' })).toBeDisabled();
    expect(actionbar.getByRole('button', { name: '保存并申请重启通信程序' })).toBeDisabled();
    await user.click(screen.getByText('导入、下载与备份（可选）'));
    expect(screen.getByRole('button', { name: '下载完整编辑记录（JSON）' })).toBeEnabled();
    expect(view.save).not.toHaveBeenCalled(); expect(view.restarted).not.toHaveBeenCalled();
    view.files.mockResolvedValue({ source_id: target.id, source_revision: target.revision, items: [baseline] });
    view.config.mockResolvedValue(baseline);
    await act(async () => { await view.client.invalidateQueries({ queryKey: operationKeys.source(target) }); });
    expect(editor).toHaveValue('send_on_change=true\n'); await waitFor(() => expect(editor).toBeEnabled());
    expect(actionbar.getByRole('button', { name: '保存到下级' })).toBeEnabled();
    view.client.clear();
  });

  it('keeps validation, saving and explicit restart together while optional file tools stay collapsed', async () => {
    const view = fixture(); const user = userEvent.setup();
    const editor = await screen.findByLabelText(`配置内容 ${filename}`);
    const actionbar = within(screen.getByRole('region', { name: '配置校验与保存' }));
    const steps = within(screen.getByRole('list', { name: '配置更新步骤' })).getAllByRole('listitem');
    expect(steps).toHaveLength(3); expect(steps[0]).toHaveAttribute('aria-current', 'step');
    expect(screen.getByText('导入、下载与备份（可选）').closest('details')).not.toHaveAttribute('open');
    expect(screen.getByText('文件版本与放弃更改').closest('details')).not.toHaveAttribute('open');
    expect(actionbar.getByRole('button', { name: '保存到下级' })).toBeDisabled();
    expect(actionbar.getByRole('button', { name: '保存并申请重启通信程序' })).toBeDisabled();
    await user.clear(editor); await user.type(editor, 'send_on_change=true\n');
    expect(steps[1]).toHaveAttribute('aria-current', 'step');
    await user.click(actionbar.getByRole('button', { name: '校验当前草稿' }));
    await waitFor(() => expect(actionbar.getByRole('button', { name: '保存到下级' })).toBeEnabled());
    expect(steps[2]).toHaveAttribute('aria-current', 'step');
    await user.click(actionbar.getByRole('button', { name: '保存到下级' }));
    await waitFor(() => expect(actionbar.getByRole('button', { name: '前往进程页应用已保存配置' })).toBeEnabled());
    expect(view.save).toHaveBeenCalledTimes(1); expect(view.restarted).not.toHaveBeenCalled();
    view.client.clear();
  });

  it('retires the saved in-memory draft before switching tabs and returns to the accepted revision', async () => {
    const view = fixture(); const user = await prepareDraft();
    expect(readConfigurationDraft(view.client, target, filename)?.content).toBe('send_on_change=true\n');
    await user.click(screen.getByRole('button', { name: '保存并申请重启通信程序' }));
    await screen.findByText('隔离进程页');
    expect(view.restarted).toHaveBeenCalledWith({ name: filename, revision: 'file-saved' });
    expect(readConfigurationDraft(view.client, target, filename)).toBeUndefined();
    await user.click(screen.getByRole('button', { name: '返回配置' }));
    const editor = await screen.findByLabelText(`配置内容 ${filename}`);
    await waitFor(() => expect(editor).toBeEnabled());
    expect(editor).toHaveValue('send_on_change=true\n');
    expect(screen.queryByText(/已恢复本次网页登录期间离开页面前的未保存草稿/)).not.toBeInTheDocument();
    expect(screen.queryByText(/下级文件已被其他操作修改/)).not.toBeInTheDocument();
    await user.type(editor, '# next edit\n');
    await user.click(screen.getByRole('button', { name: '校验当前草稿' }));
    await waitFor(() => expect(screen.getByRole('button', { name: '保存到下级' })).toBeEnabled());
    await user.click(screen.getByRole('button', { name: '保存到下级' }));
    await waitFor(() => expect(view.save).toHaveBeenCalledTimes(2));
    expect(view.save.mock.calls[1][1]).toBe('file-saved');
    view.client.clear();
  });

  it('keeps a failed save draft and does not request restart', async () => {
    const view = fixture(); const user = await prepareDraft();
    view.save.mockRejectedValueOnce(new Error('隔离保存失败'));
    await user.click(screen.getByRole('button', { name: '保存并申请重启通信程序' }));
    await screen.findByText(/隔离保存失败.*草稿已保留/);
    expect(view.restarted).not.toHaveBeenCalled();
    expect(readConfigurationDraft(view.client, target, filename)).toMatchObject({
      baseline: { revision: 'file-old' }, content: 'send_on_change=true\n',
    });
    view.client.clear();
  });

  it('does not delete a newer draft when a save completes after navigation', async () => {
    const view = fixture(); const user = await prepareDraft();
    let finish!: (value: ConfigDocument) => void;
    view.save.mockImplementationOnce(() => new Promise((resolve) => { finish = resolve; }));
    await user.click(screen.getByRole('button', { name: '保存并申请重启通信程序' }));
    await user.click(screen.getByRole('button', { name: '离开配置' }));
    const newer = { baseline, content: '# newer work\nsend_on_change=true\n', loadedBackup: '', parameterEdits: {} };
    rememberConfigurationDraft(view.client, target, newer);
    await act(async () => { finish({ ...baseline, revision: 'file-saved', content: 'send_on_change=true\n' }); });
    expect(readConfigurationDraft(view.client, target, filename)).toEqual(newer);
    expect(view.restarted).not.toHaveBeenCalled();
    view.client.clear();
  });
});
