import { render, screen } from '@testing-library/react';
import { MemoryRouter } from 'react-router-dom';
import { expect, it } from 'vitest';
import { CommandTraceBody, commandRefreshInterval, type CommandTraceDetail } from './CommandTraceDrawer';
import golden from '../../../../../contracts/command-tracking/v1/ack-received.json';

it('describes a queued command as not yet sent rather than a missing audit', () => {
  render(<CommandTraceBody detail={{ command: { id: 'q', source_id: 's', port: 'p', state: 'Queued' } }} />);
  expect(screen.getByText('排队待发送')).toBeInTheDocument();
  expect(screen.getByText(/尚未发送给下级/)).toBeInTheDocument();
  expect(screen.queryByText(/旧协议或历史记录/)).not.toBeInTheDocument();
});

it('shows late ACK separately from the original timeout and keeps incomplete evidence explicit', () => {
  const detail: CommandTraceDetail = { command: { id: 'c', source_id: 's', port: 'p', state: 'TimedOut' },
    trace: { protocol: 'tracked', gateway_instance_id: 'g', boot_id: 'b', history_gap: false,
      snapshot: { phase: 'AckReceived', accepted: true, ack_id: '18446744073709551615', attempt_count: 3, sent_count: 3,
        audit_incomplete: true, error: '', updated_at: '2026-09-22T00:00:00Z', attempts: [
          { attempt: 1, sent: true, result: 'ack_timeout', at: '2026-09-22T00:00:00Z' },
          { attempt: 3, sent: true, result: 'AckReceived', at: '2026-09-22T00:00:00Z' }] } } };
  render(<CommandTraceBody detail={detail} />);
  expect(screen.getByText(/原超时结果保留/)).toBeInTheDocument();
  expect(screen.getByRole('alert')).toHaveTextContent('不完整');
  expect(screen.getByText(/补发 2 次/)).toBeInTheDocument();
  expect(screen.getByText('18446744073709551615')).toBeInTheDocument();
});

it('keeps snapshot counts when an older source returns no individual attempts', () => {
  render(<CommandTraceBody detail={{
    command: { id: golden.command_id, source_id: 's', port: golden.port_id, state: 'Received' },
    trace: { protocol: 'tracked', gateway_instance_id: golden.gateway_instance_id, boot_id: golden.boot_id,
      history_gap: false, snapshot: { ...golden, attempts: null } },
  }} />);
  expect(screen.getByText(/调用发送 2 次/)).toBeInTheDocument();
  expect(screen.queryByText(/^第 \d+ 次/)).toBeNull();
  expect(screen.getByText(/仅取得 0 条逐次记录/)).toBeVisible();
});

it('does not invent counts for legacy or missing evidence', () => {
  render(<CommandTraceBody detail={{ command: { id: 'old', source_id: 's', port: 'p', state: 'Received' } }} />);
  expect(screen.getByText('旧协议或历史记录，无法精确关联')).toBeInTheDocument();
  expect(screen.queryByText(/完整写出 0 次/)).not.toBeInTheDocument();
});

it('renders the Rust and Go shared wire contract without rounding the lower ID', () => {
  render(<CommandTraceBody detail={{command:{id:golden.command_id,source_id:'s',port:golden.port_id,state:'Received'},trace:{protocol:'tracked',gateway_instance_id:golden.gateway_instance_id,boot_id:golden.boot_id,history_gap:false,snapshot:golden}}} />);
  expect(screen.getByText('18446744073709551615')).toBeInTheDocument();
  expect(screen.getByText(/调用发送 2 次/)).toBeInTheDocument();
});

it('distinguishes a recovered lower snapshot from missing intermediate sync events', () => {
  render(<CommandTraceBody detail={{command:{id:golden.command_id,source_id:'s',port:golden.port_id,state:'Received'},trace:{protocol:'tracked',gateway_instance_id:golden.gateway_instance_id,boot_id:golden.boot_id,history_gap:true,snapshot:{...golden,audit_incomplete:false}}}} />);
  expect(screen.getByRole('status')).toHaveTextContent('已取得下级执行快照');
  expect(screen.queryByRole('alert')).not.toBeInTheDocument();
  expect(screen.getByText(/调用发送 2 次/)).toBeInTheDocument();
});

it('clears a transient persistence notice without hiding a real history gap', () => {
  const detail: CommandTraceDetail = { command: { id: golden.command_id, source_id: 's', port: golden.port_id, state: 'Received' },
    trace: { protocol: 'tracked', gateway_instance_id: golden.gateway_instance_id, boot_id: golden.boot_id,
      history_gap: true, persistence_pending: true, snapshot: { ...golden, audit_incomplete: false } } };
  const { rerender } = render(<CommandTraceBody detail={detail} />);
  expect(screen.getByText(/管理端审计等待补存/)).toBeInTheDocument();
  rerender(<CommandTraceBody detail={{ ...detail, trace: { ...detail.trace!, persistence_pending: false } }} />);
  expect(screen.queryByText(/管理端审计等待补存/)).not.toBeInTheDocument();
  expect(screen.getByText(/历史记录尚未核对完整/)).toBeInTheDocument();
  rerender(<CommandTraceBody detail={{ ...detail, trace: { ...detail.trace!, persistence_pending: false, history_gap: false } }} />);
  expect(screen.queryByText(/历史记录尚未核对完整/)).not.toBeInTheDocument();
  expect(screen.getByText(/调用发送 2 次/)).toBeInTheDocument();
});

it('retains full OPC evidence and session copy in the detail view', () => {
  const command = { id: 'c', source_id: 'gateway', group_id: 'g', port: 'p', state: 'Failed',
    session_id: 'ns=1;s=session', request: 'ABCDEF', status_code: 0x800a0000, error: 'ack_timeout' };
  render(<CommandTraceBody detail={{ command }} />);
  expect(screen.getByText('ABCDEF')).toBeVisible();
  expect(screen.getByText('ack_timeout')).toBeVisible();
  expect(screen.getByText(/BadTimeout/)).toBeVisible();
  expect(screen.getByRole('button',{name:'复制 Session ID'})).toHaveAttribute('title',expect.stringContaining(command.session_id));
});

it('keeps clocks separate, preserves observed sub-second timestamps and physical routing', () => {
  render(<CommandTraceBody detail={{
    command: { id: golden.command_id, source_id: 's', port: 'logical', state: 'Received',
      started_at: '2026-09-22T00:00:00.002Z', finished_at: '2026-09-22T00:00:00.072Z' },
    trace: { protocol: 'tracked', gateway_instance_id: golden.gateway_instance_id, boot_id: golden.boot_id,
      physical_port: golden.port_id, history_gap: false, snapshot: golden },
  }} />);
  expect(screen.getByText('s · ' + golden.port_id)).toBeVisible();
  expect(screen.getByRole('list', { name: '管理端记录' }).querySelectorAll('time')).toHaveLength(2);
  const lower = screen.getByRole('list', { name: '下级记录' });
  expect([...lower.querySelectorAll('time')].map((time) => time.dateTime))
    .toEqual([golden.started_at, ...golden.attempts.map((attempt) => attempt.at), golden.updated_at]);
  expect(lower).toHaveTextContent('第 2 次 · 完整写出');
  expect(lower).toHaveTextContent('等待 ACK 超时');
  expect(lower.querySelectorAll('.command-attempt-time')).toHaveLength(golden.attempts.length);
  expect(lower.querySelector('.command-attempt-time')).toHaveTextContent('本次发送开始');
});

it('does not infer zero calls from a missing count or infer ACK from a legacy write', () => {
  render(<CommandTraceBody detail={{
    command: { id: 'old', source_id: 's', port: 'p', state: 'Received' },
    trace: { protocol: 'tracked', gateway_instance_id: 'g', boot_id: 'b', history_gap: false,
      snapshot: { ...golden, phase: 'SentUnconfirmed', attempt_count: undefined, attempts: null } },
  }} />);
  expect(screen.getByText('下级发送次数未知。')).toBeVisible();
  expect(screen.getByText(/旧接口不等待设备 ACK/)).toBeVisible();
  expect(screen.queryByText(/补发 \d+ 次/)).toBeNull();
});

it.each(['Unknown', 'Expired'])('stops polling a terminal %s unless records need reconciliation', (phase) => {
  const command = { id: golden.command_id, source_id: 's', port: golden.port_id, state: 'TimedOut' };
  const trace = { protocol: 'tracked', gateway_instance_id: 'g', boot_id: 'b', history_gap: false,
    snapshot: { ...golden, phase, audit_incomplete: false } };
  expect(commandRefreshInterval({ command, trace })).toBe(false);
  expect(commandRefreshInterval({ command, trace: { ...trace, persistence_pending: true } })).toBe(10000);
  expect(commandRefreshInterval({ command, trace: { ...trace, history_gap: true } })).toBe(10000);
  expect(commandRefreshInterval({ command: { ...command, state: 'Waiting' }, trace })).toBe(2000);
});

it('renders contextual drill-down links and ID copy buttons inside the trace drawer', () => {
  render(
    <MemoryRouter>
      <CommandTraceBody
        detail={{
          command: { id: 'cmd-99', source_id: 'lower-x', port: 'ttyWCH0', state: 'Failed' },
          trace: { protocol: 'tracked', gateway_instance_id: 'gw-1', boot_id: 'boot-1', history_gap: false, snapshot: { ...golden, ack_id: '778899' } },
        }}
      />
    </MemoryRouter>,
  );
  expect(screen.getByRole('button', { name: '复制命令编号' })).toHaveAttribute('title', expect.stringContaining('cmd-99'));
  expect(screen.getByRole('button', { name: '复制下级编号' })).toHaveAttribute('title', expect.stringContaining('778899'));
  expect(screen.getByRole('link', { name: '异常点位' })).toHaveAttribute('href', '/points?source=lower-x&quality=bad');
  expect(screen.getByRole('link', { name: '下级日志' })).toHaveAttribute('href', '/lower-logs?source=lower-x');
  expect(screen.getByRole('link', { name: '下级运维' })).toHaveAttribute('href', '/sources?operations=lower-x');
  expect(screen.getByRole('link', { name: '串口通信' })).toHaveAttribute('href', '/communication?source=lower-x');
});

it('downgrades the verdict card to warning when a received command is unconfirmed on a legacy interface', () => {
  const { container } = render(
    <CommandTraceBody
      detail={{
        command: { id: 'legacy-unconfirmed', source_id: 's', port: 'p', state: 'Received' },
        trace: {
          protocol: 'tracked',
          gateway_instance_id: 'g',
          boot_id: 'b',
          history_gap: false,
          snapshot: { ...golden, phase: 'SentUnconfirmed', audit_incomplete: false },
        },
      }}
    />,
  );
  const verdict = container.querySelector('.command-verdict-card');
  expect(verdict).toHaveClass('verdict-warning');
  expect(verdict).not.toHaveClass('verdict-good');
});
