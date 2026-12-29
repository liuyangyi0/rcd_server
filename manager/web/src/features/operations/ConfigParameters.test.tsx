import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { useRef, useState } from 'react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { operationsApi, type ConfigForm } from '../../api/operations';
import { ConfigParameters, type ConfigParametersHandle } from './ConfigParameters';

const target = { id: 'a', revision: 5 };
const content = '# comment\n[settings]\ncommand_retry_count=3\n';
const form: ConfigForm = { source_id: 'a', source_revision: 5, content, fields: [{ path: ['settings', 'command_retry_count'], key: 'settings.command_retry_count', label: '命令最大下发次数（含首次）', hint: '收到 ACK 后立即停止', kind: 'integer', value: 3, options: [], inherited: false, readonly: false }] };
afterEach(() => vi.restoreAllMocks());

function CommunicationHarness({ onApplied }: { onApplied: (content: string) => void }) {
  const ref = useRef<ConfigParametersHandle>(null);
  return <><ConfigParameters name="configuration-set.toml" preparationRef={ref} target={target} content="paired config" disabled={false} onApplied={onApplied} onDirtyChange={() => {}} onBusyChange={() => {}} /><button type="button" onClick={() => void ref.current?.prepare().catch(() => {})}>校验角色与串口</button></>;
}
it('shows independent communication switches in common settings and warns before role reset', async () => {
  const control = (path: (string | number)[]): ConfigForm['fields'][number] => ({ ...form.fields[0], path, key: path.join('.'), label: '启用', hint: '', kind: 'boolean', value: false, options: [] });
  const role = { ...form.fields[0], path: ['communication_role'], key: 'communication_role', label: '本方通信角色', kind: 'string', value: 'unit1', options: ['unit1', 'unit9'] } as ConfigForm['fields'][number];
  const prepare = vi.spyOn(operationsApi, 'prepare').mockResolvedValue({ ...form, fields: [
    control(['ports', 0, 'tasks', 0, 'enabled']), control(['ports', 0, 'enabled']),
    control(['ports', 0, 'synchronization', 'transmit_enabled']), role,
  ] });
  const save = vi.spyOn(operationsApi, 'save');
  render(<CommunicationHarness onApplied={vi.fn()} />);
  const port = await screen.findByLabelText('串口总开关');
  expect(screen.getByLabelText('参数显示范围')).toHaveValue('常用参数');
  const receive = screen.getByLabelText('接收数据');
  const transmit = screen.getByLabelText('发送数据');
  expect(screen.getByText(/串口总开关关闭，接收和发送都不会运行/)).toBeInTheDocument();
  for (const input of [port, receive, transmit]) await userEvent.selectOptions(input, 'true');
  expect(receive).toHaveValue('true'); expect(transmit).toHaveValue('true');
  await userEvent.selectOptions(screen.getByLabelText('本方通信角色'), 'unit9');
  expect(screen.getByText('校验后查看新角色的收发配置')).toBeInTheDocument();
  for (const input of [port, receive, transmit]) expect(input).not.toBeInTheDocument();
  await userEvent.selectOptions(screen.getByLabelText('本方通信角色'), 'unit1');
  for (const label of ['串口总开关', '接收数据', '发送数据']) expect(screen.getByLabelText(label)).toHaveValue('false');
  expect(prepare).toHaveBeenCalledTimes(1); expect(save).not.toHaveBeenCalled();
});
it('prepares role and serial edits against the same paired document and retains them on failure', async () => {
  const roleForm: ConfigForm = { ...form, content: 'paired config', fields: [
    { ...form.fields[0], path: ['communication_role'], key: 'communication_role', label: '本方通信角色', kind: 'string', value: 'unit1', options: ['unit1','unit9','unit2'], disabled_options:['unit2'] },
    { ...form.fields[0], path: ['ports',0,'device'], key: 'ports.0.device', label: '串口设备路径', kind: 'string', value: '/dev/unassigned', options: [] },
  ] };
  const prepare = vi.spyOn(operationsApi, 'prepare').mockResolvedValue(roleForm);
  const onApplied = vi.fn(); render(<CommunicationHarness onApplied={onApplied} />);
  expect(await screen.findByRole('option', {name:/2号侧.*布局待确认/})).toBeDisabled();
  await userEvent.selectOptions(await screen.findByLabelText('本方通信角色'), 'unit9');
  fireEvent.change(screen.getByLabelText('串口设备路径'), { target: { value: '/dev/ttyS8' } });
  prepare.mockRejectedValueOnce(new Error('来源版本冲突'));
  await userEvent.click(screen.getByRole('button', {name:'校验角色与串口'}));
  expect(await screen.findByRole('alert')).toHaveTextContent('来源版本冲突');
  expect(screen.getByLabelText('本方通信角色')).toHaveValue('unit9');
  expect(screen.getByLabelText('串口设备路径')).toHaveValue('/dev/ttyS8');
  expect(onApplied).not.toHaveBeenCalled();
  prepare.mockResolvedValue({...roleForm,content:'generated paired config and matched CSV'});
  await userEvent.click(screen.getByRole('button', {name:'校验角色与串口'}));
  expect(prepare).toHaveBeenLastCalledWith(target,'configuration-set.toml','paired config',[
    {path:['communication_role'],value:'unit9'},{path:['ports',0,'device'],value:'/dev/ttyS8'},
  ]);
  expect(onApplied).toHaveBeenCalledWith('generated paired config and matched CSV');
});

it('edits synchronization send policies with Chinese choices and preserves the inactive expiry value', async () => {
  const field = (key: string, kind: 'string' | 'integer' | 'boolean', value: string | number | boolean, label: string, options: (string | number | boolean)[] = []) => ({
    ...form.fields[0], path: ['ports', 0, 'synchronization', key], key: `ports.1.synchronization.${key}`, kind, value, label, options,
  });
  const policyForm: ConfigForm = { ...form, content: 'paired config', fields: [
    field('send_on_change', 'boolean', false, '值变化触发发送'),
    field('missing_input_policy', 'string', 'fill_normal', '缺失或过期输入处理', ['require_complete', 'fill_normal']),
    field('input_expiry_enabled', 'boolean', true, '检查发送输入有效期'),
    field('snapshot_max_age_ms', 'integer', 15000, 'OPC输入有效期（ms）'),
  ] };
  const prepare = vi.spyOn(operationsApi, 'prepare').mockResolvedValue(policyForm);
  const save = vi.spyOn(operationsApi, 'save');
  const onApplied = vi.fn();
  render(<CommunicationHarness onApplied={onApplied} />);
  const mode = await screen.findByLabelText('值变化触发发送');
  expect(screen.getByRole('option', { name: '按发送方向补齐默认数据' })).toBeInTheDocument();
  const expiry = screen.getByLabelText('OPC输入有效期（ms）');
  fireEvent.change(expiry, { target: { value: '20000' } });
  await userEvent.selectOptions(mode, 'true');
  await userEvent.selectOptions(screen.getByLabelText('缺失或过期输入处理'), 'require_complete');
  await userEvent.selectOptions(screen.getByLabelText('检查发送输入有效期'), 'false');
  expect(expiry).toBeDisabled();
  expect(expiry).toHaveValue(20000);
  expect(screen.getByText('已关闭输入有效期检查，此数值暂不生效。')).toBeInTheDocument();
  expect(screen.getByRole('option', { name: '同步发送' })).toBeInTheDocument();
  await userEvent.selectOptions(screen.getByLabelText('检查发送输入有效期'), 'true');
  expect(expiry).toBeEnabled();
  await userEvent.selectOptions(screen.getByLabelText('检查发送输入有效期'), 'false');
  prepare.mockResolvedValue({ ...policyForm, content: 'policy draft' });
  await userEvent.click(screen.getByRole('button', { name: '校验角色与串口' }));
  expect(prepare).toHaveBeenLastCalledWith(target, 'configuration-set.toml', 'paired config', [
    { path: ['ports', 0, 'synchronization', 'send_on_change'], value: true },
    { path: ['ports', 0, 'synchronization', 'missing_input_policy'], value: 'require_complete' },
    { path: ['ports', 0, 'synchronization', 'input_expiry_enabled'], value: false },
    { path: ['ports', 0, 'synchronization', 'snapshot_max_age_ms'], value: 20000 },
  ]);
  expect(onApplied).toHaveBeenCalledWith('policy draft');
  expect(save).not.toHaveBeenCalled();
});

function Harness({ onApplied = vi.fn(), onDirtyChange = vi.fn(), maxBytes }: { onApplied?: (content: string) => void; onDirtyChange?: (dirty: boolean) => void; maxBytes?: number }) {
  const ref = useRef<ConfigParametersHandle>(null);
  return <><ConfigParameters preparationRef={ref} maxBytes={maxBytes} target={target} content={content} disabled={false} onApplied={onApplied} onDirtyChange={onDirtyChange} onBusyChange={vi.fn()} /><button onClick={() => { void ref.current?.prepare().catch(() => undefined); }}>校验参数</button></>;
}

describe('configuration parameters', () => {
  it('keeps edits from different titled groups when the visible group changes', async () => {
    const groupedForm: ConfigForm = { ...form, fields: [...form.fields, {
      ...form.fields[0], path: ['logging', 'level'], key: 'logging.level', label: '日志详细程度', kind: 'string', value: 'info', options: ['info', 'debug'],
    }] };
    const prepare = vi.spyOn(operationsApi, 'prepare').mockResolvedValue(groupedForm);
    const user = userEvent.setup(); render(<Harness />);
    const commands = await screen.findByRole('group', { name: '控制命令' });
    fireEvent.change(within(commands).getByLabelText('命令最大下发次数（含首次）'), { target: { value: '5' } });
    await user.selectOptions(screen.getByLabelText('参数显示范围'), '日志');
    expect(screen.queryByRole('group', { name: '控制命令' })).not.toBeInTheDocument();
    const logging = screen.getByRole('group', { name: '日志' });
    expect(within(logging).getByText('日志等级、集中推送与本机缓存。')).toBeInTheDocument();
    await user.selectOptions(within(logging).getByLabelText('日志详细程度'), 'debug');
    await user.selectOptions(screen.getByLabelText('参数显示范围'), '全部参数');
    expect(screen.getByLabelText('命令最大下发次数（含首次）')).toHaveValue(5);
    expect(screen.getByLabelText('日志详细程度')).toHaveValue('debug');
    await user.click(screen.getByRole('button', { name: '校验参数' }));
    expect(prepare).toHaveBeenLastCalledWith(target, 'config.toml', content, [
      { path: ['settings', 'command_retry_count'], value: 5 }, { path: ['logging', 'level'], value: 'debug' },
    ]);
  });

  it('prepares an explicit typed draft and never saves or auto-restarts', async () => {
    const prepare = vi.spyOn(operationsApi, 'prepare').mockResolvedValue(form);
    const save = vi.spyOn(operationsApi, 'save');
    const onApplied = vi.fn(); const onDirtyChange = vi.fn();
    render(<Harness onApplied={onApplied} onDirtyChange={onDirtyChange} />);
    const input = await screen.findByLabelText('命令最大下发次数（含首次）');
    fireEvent.change(input, { target: { value: '5' } });
    expect(onApplied).not.toHaveBeenCalled();
    expect(onDirtyChange).toHaveBeenCalledWith(true);
    prepare.mockResolvedValue({ ...form, content: content.replace('=3', '=5') });
    await userEvent.click(screen.getByRole('button', { name: '校验参数' }));
    await waitFor(() => expect(onApplied).toHaveBeenCalledWith(content.replace('=3', '=5')));
    expect(prepare.mock.calls[prepare.mock.calls.length - 1]?.[3]).toEqual([{ path: ['settings', 'command_retry_count'], value: 5 }]);
    expect(save).not.toHaveBeenCalled();
  });
  it('retains parameters after a failed preparation and blocks fractional counts', async () => {
    const prepare = vi.spyOn(operationsApi, 'prepare').mockResolvedValue(form);
    render(<Harness />);
    const input = await screen.findByLabelText('命令最大下发次数（含首次）');
    fireEvent.change(input, { target: { value: '2.5' } });
    await userEvent.click(screen.getByRole('button', { name: '校验参数' }));
    expect(await screen.findByRole('alert')).toHaveTextContent('整数');
    expect(prepare).toHaveBeenCalledTimes(1);
    fireEvent.change(input, { target: { value: '5' } });
    prepare.mockRejectedValue(new Error('connection unavailable'));
    await userEvent.click(screen.getByRole('button', { name: '校验参数' }));
    await waitFor(() => expect(screen.getByRole('alert')).toHaveTextContent('connection unavailable'));
    expect(input).toHaveValue(5);
  });
  it('retains edits when the merged file exceeds the lower size limit', async () => {
    const prepare = vi.spyOn(operationsApi, 'prepare').mockResolvedValue(form);
    const onApplied = vi.fn();
    render(<Harness onApplied={onApplied} maxBytes={100} />);
    const input = await screen.findByLabelText('命令最大下发次数（含首次）');
    fireEvent.change(input, { target: { value: '5' } });
    prepare.mockResolvedValue({ ...form, content: 'x'.repeat(101) });
    await userEvent.click(screen.getByRole('button', { name: '校验参数' }));
    expect(await screen.findByRole('alert')).toHaveTextContent('超过允许大小');
    expect(input).toHaveValue(5); expect(onApplied).not.toHaveBeenCalled();
  });
  it('defaults to common parameters but searches and selects advanced logging settings', async () => {
    vi.spyOn(operationsApi, 'prepare').mockResolvedValue({ ...form, fields: [...form.fields, { ...form.fields[0], key: 'logging.http_push.queue_capacity', path: ['logging', 'http_push', 'queue_capacity'], label: 'logging.http_push.queue_capacity', value: 10000 }] });
    render(<Harness />);
    await screen.findByLabelText('命令最大下发次数（含首次）');
    expect(screen.queryByLabelText('日志内存队列容量（条）')).not.toBeInTheDocument();
    await userEvent.selectOptions(screen.getByLabelText('参数显示范围'), '日志');
    expect(screen.getByLabelText('日志内存队列容量（条）')).toHaveValue(10000);
    expect(screen.queryByLabelText('命令最大下发次数（含首次）')).not.toBeInTheDocument();
    await userEvent.type(screen.getByRole('searchbox'), '下发');
    expect(screen.getByLabelText('命令最大下发次数（含首次）')).toBeInTheDocument();
    expect(screen.getByText(/搜索范围为全部参数/)).toBeInTheDocument();
  });
  it('keeps the loaded parameter form mounted during debounced raw-text edits and clears on error or target switch', async () => {
    let rejectNext!: (reason: Error) => void;
    const nextPrepare = new Promise<ConfigForm>((_, reject) => { rejectNext = reject; });
    const prepare = vi.spyOn(operationsApi, 'prepare')
      .mockResolvedValueOnce(form)
      .mockReturnValueOnce(nextPrepare)
      .mockResolvedValueOnce({ ...form, source_id: 'b', source_revision: 1 });
    const view = render(<ConfigParameters target={target} content={content} disabled={false} onApplied={vi.fn()} onDirtyChange={vi.fn()} onBusyChange={vi.fn()} />);
    expect(await screen.findByLabelText('命令最大下发次数（含首次）')).toBeInTheDocument();

    view.rerender(<ConfigParameters target={target} content={`${content}# edit\n`} disabled={false} onApplied={vi.fn()} onDirtyChange={vi.fn()} onBusyChange={vi.fn()} />);
    expect(screen.getByRole('status')).toHaveTextContent('正在读取参数定义…');
    expect(screen.getByLabelText('命令最大下发次数（含首次）')).toBeInTheDocument();
    expect(screen.getByLabelText('命令最大下发次数（含首次）')).toBeDisabled();

    await waitFor(() => expect(prepare).toHaveBeenCalledTimes(2));
    rejectNext(new Error('TOML syntax error'));
    expect(await screen.findByRole('alert')).toHaveTextContent('TOML syntax error');
    expect(screen.queryByLabelText('命令最大下发次数（含首次）')).not.toBeInTheDocument();

    prepare.mockReset();
    prepare.mockResolvedValueOnce(form).mockImplementationOnce(() => new Promise<ConfigForm>(() => undefined));
    view.rerender(<ConfigParameters target={{ id: 'b', revision: 1 }} content={content} disabled={false} onApplied={vi.fn()} onDirtyChange={vi.fn()} onBusyChange={vi.fn()} />);
    expect(await screen.findByLabelText('命令最大下发次数（含首次）')).toBeInTheDocument();
    view.rerender(<ConfigParameters target={{ id: 'c', revision: 1 }} content={content} disabled={false} onApplied={vi.fn()} onDirtyChange={vi.fn()} onBusyChange={vi.fn()} />);
    expect(screen.queryByLabelText('命令最大下发次数（含首次）')).not.toBeInTheDocument();
  });

  it('skips redundant second prepare RPC after apply updates parent content and supports preview + Ctrl+S', async () => {
    const updatedContent = content.replace('=3', '=5');
    const updatedForm: ConfigForm = {
      ...form,
      content: updatedContent,
      fields: [{ ...form.fields[0], value: 5 }],
    };
    const prepare = vi.spyOn(operationsApi, 'prepare')
      .mockResolvedValueOnce(form)
      .mockResolvedValueOnce(updatedForm)
      .mockResolvedValueOnce(updatedForm);
    const onSaveShortcut = vi.fn();

    function StatefulHarness() {
      const ref = useRef<ConfigParametersHandle>(null);
      const [draft, setDraft] = useState(content);
      const [previewed, setPreviewed] = useState('');
      return (
        <>
          <ConfigParameters
            preparationRef={ref}
            target={target}
            content={draft}
            disabled={false}
            onApplied={setDraft}
            onDirtyChange={vi.fn()}
            onBusyChange={vi.fn()}
            onSaveShortcut={onSaveShortcut}
          />
          <button type="button" onClick={() => void ref.current?.preview().then(setPreviewed)}>预览合并</button>
          <button type="button" onClick={() => void ref.current?.prepare()}>合并参数</button>
          <output data-testid="preview-out">{previewed}</output>
        </>
      );
    }

    const user = userEvent.setup();
    render(<StatefulHarness />);
    const input = await screen.findByLabelText('命令最大下发次数（含首次）');
    fireEvent.change(input, { target: { value: '5' } });

    // Ctrl+S inside ConfigParameters invokes onSaveShortcut.
    fireEvent.keyDown(input, { key: 's', ctrlKey: true });
    expect(onSaveShortcut).toHaveBeenCalledOnce();

    // Preview returns merged content without clearing edits.
    await user.click(screen.getByRole('button', { name: '预览合并' }));
    await waitFor(() => expect(screen.getByTestId('preview-out')).toHaveTextContent('command_retry_count=5'));
    expect(screen.getByText(/已修改 1 项/)).toBeInTheDocument();

    // Apply updates form + parent draft without triggering a redundant debounced prepare call.
    await user.click(screen.getByRole('button', { name: '合并参数' }));
    await waitFor(() => expect(prepare).toHaveBeenCalledTimes(3));
    expect(screen.queryByText(/正在读取参数定义/)).not.toBeInTheDocument();
    await new Promise((resolve) => window.setTimeout(resolve, 400));
    expect(prepare).toHaveBeenCalledTimes(3);
  });

  it('keeps serial.baud_rate out of common parameters, labels legacy flush_interval_ms, and honors backend readonly', async () => {
    const compatForm: ConfigForm = {
      ...form,
      fields: [
        ...form.fields,
        {
          path: ['logging', 'http_push', 'flush_interval_ms'],
          key: 'logging.http_push.flush_interval_ms',
          label: 'logging.http_push.flush_interval_ms',
          hint: '',
          kind: 'integer',
          value: 500,
          options: [],
          inherited: true,
          readonly: false,
        },
        {
          path: ['serial', 'baud_rate'],
          key: 'serial.baud_rate',
          label: '全局默认波特率（兼容字段，未生效）',
          hint: '运行时始终使用各串口 rcd*.csv 中的波特率配置',
          kind: 'integer',
          value: 9600,
          options: [],
          inherited: false,
          readonly: false,
        },
      ],
    };
    vi.spyOn(operationsApi, 'prepare').mockResolvedValue(compatForm);
    const user = userEvent.setup();
    render(<Harness />);
    await screen.findByLabelText('命令最大下发次数（含首次）');
    expect(screen.queryByLabelText('全局默认波特率（兼容字段，未生效）')).not.toBeInTheDocument();

    await user.selectOptions(screen.getByLabelText('参数显示范围'), '全部参数');
    expect(screen.getByLabelText('日志上传间隔（ms）')).toHaveValue(500);
    const baudInput = screen.getByLabelText('全局默认波特率（兼容字段，未生效）');
    expect(baudInput).toHaveValue(9600);
    expect(baudInput).toBeEnabled();
  });
});
