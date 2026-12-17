import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, describe, expect, it, vi } from 'vitest';
import type { Group, Source, UaSession } from '../../api/types';
import { SourceSwitchDialog } from './SourceSwitchDialog';

const group: Group = {
  id: 'fire',
  name: '一号机消防',
  defaultSourceId: 'rcd-1',
  selectionRevision: 4,
  memberSourceIds: ['rcd-1', 'rcd-2'],
  sourceCount: 2,
  goodPoints: 10,
  badPoints: 0,
  totalPoints: 10,
  pendingCommandCount: 0,
  status: 'good',
  rawStatus: 'Healthy',
};

const baseSource: Source = {
  id: 'rcd-1',
  name: '主采集网关 A',
  groupId: 'fire',
  endpoint: 'opc.tcp://10.0.0.1:4840/',
  securityPolicy: 'None',
  securityMode: 'None',
  hasPassword: false,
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
  qualityKnown: true,
  revision: 1,
};

const sources: Source[] = [
  baseSource,
  { ...baseSource, id: 'rcd-2', name: '备采集网关 B', endpoint: 'opc.tcp://10.0.0.2:4840/' },
];

const sessions: UaSession[] = [{
  id: 'session-1',
  clientName: 'SCADA-1',
  remoteAddress: '10.0.1.1',
  attached: true,
  subscriptionCount: 1,
  monitoredItemCount: 10,
  selectionRevision: 9,
  selectedSources: { fire: 'rcd-1' },
  routeRevisions: { fire: 9 },
}];

afterEach(() => vi.unstubAllGlobals());

describe('SourceSwitchDialog', () => {
  it('defaults to batch switch (all sessions + default) with NO mandatory checkbox when target is healthy', async () => {
    const fetchMock = vi.fn().mockResolvedValue(new Response(JSON.stringify({
      group: { id: 'fire', name: '一号机消防', default_source_id: 'rcd-2', revision: 5, status: 'Healthy' },
      updated_default: true,
      switched_sessions: 1,
      session_ids: ['session-1'],
    }), { status: 200, headers: { 'Content-Type': 'application/json' } }));
    vi.stubGlobal('fetch', fetchMock);
    const onSuccess = vi.fn();
    const onClose = vi.fn();

    render(
      <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } })}>
        <SourceSwitchDialog open group={group} sources={sources} sessions={sessions} onClose={onClose} onSuccess={onSuccess} />
      </QueryClientProvider>,
    );

    // No mandatory confirmation checkbox when healthy rcd-2 is preselected
    expect(screen.queryByRole('checkbox')).not.toBeInTheDocument();
    const submitBtn = screen.getByRole('button', { name: '确认切换' });
    expect(submitBtn).toBeEnabled();

    const user = userEvent.setup();
    await user.click(submitBtn);

    await waitFor(() => expect(fetchMock).toHaveBeenCalledOnce());
    const [url, init] = fetchMock.mock.calls[0] as [string, RequestInit];
    expect(url).toBe('/api/v1/groups/fire/switch');
    expect(init.headers).toMatchObject({ 'If-Match': '"4"' });
    expect(JSON.parse(String(init.body))).toEqual({
      source_id: 'rcd-2',
      update_default: true,
      apply_all_sessions: true,
      session_ids: [],
    });
    expect(onSuccess).toHaveBeenCalledWith(expect.stringContaining('同步切换 1 台在线上位机'));
    expect(onClose).toHaveBeenCalledOnce();
  });

  it('requires risk confirmation checkbox ONLY when target source has badPoints > 0 or is degraded', async () => {
    const degradedTarget: Source = { ...sources[1], goodPoints: 7, badPoints: 3, totalPoints: 10 };
    const fetchMock = vi.fn().mockResolvedValue(new Response(JSON.stringify({
      group: { id: 'fire', name: '一号机消防', default_source_id: 'rcd-2', revision: 5, status: 'Degraded' },
      updated_default: true,
      switched_sessions: 1,
      session_ids: ['session-1'],
    }), { status: 200, headers: { 'Content-Type': 'application/json' } }));
    vi.stubGlobal('fetch', fetchMock);

    render(
      <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } })}>
        <SourceSwitchDialog open group={group} sources={[sources[0], degradedTarget]} sessions={sessions} onClose={() => undefined} />
      </QueryClientProvider>,
    );

    const riskCheckbox = screen.getByRole('checkbox', { name: /已知晓目标采集源存在异常或点位降级/ });
    expect(riskCheckbox).not.toBeChecked();
    expect(screen.getByRole('button', { name: '确认切换' })).toBeDisabled();

    const user = userEvent.setup();
    await user.click(riskCheckbox);
    expect(screen.getByRole('button', { name: '确认切换' })).toBeEnabled();
  });

  it('shows accurate copy in default-only mode and places 清除分组默认源 as a subtle bottom action', async () => {
    const fetchMock = vi.fn().mockResolvedValue(new Response(JSON.stringify({
      id: 'fire', name: '一号机消防', default_source_id: '', revision: 5, status: 'Healthy',
    }), { status: 200, headers: { 'Content-Type': 'application/json' } }));
    vi.stubGlobal('fetch', fetchMock);
    const onSuccess = vi.fn();

    render(
      <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } })}>
        <SourceSwitchDialog open group={group} sources={sources} sessions={sessions} initialScope="default_only" onClose={() => undefined} onSuccess={onSuccess} />
      </QueryClientProvider>,
    );

    expect(screen.getByText('仅影响之后新接入的上位机连接，不会改变当前已在线上位机的选源。')).toBeInTheDocument();

    const user = userEvent.setup();
    await user.click(screen.getByRole('button', { name: '清除分组默认源' }));

    await waitFor(() => expect(fetchMock).toHaveBeenCalledOnce());
    const [url, init] = fetchMock.mock.calls[0] as [string, RequestInit];
    expect(url).toBe('/api/v1/groups/fire/default-source');
    expect(init.headers).toMatchObject({ 'If-Match': '"4"' });
    expect(JSON.parse(String(init.body))).toEqual({ source_id: '' });
    expect(onSuccess).toHaveBeenCalledWith('分组“一号机消防”的默认源已清除');
  });

  it('supports single-session switch with session If-Match and disables submit when that session ends', async () => {
    const fetchMock = vi.fn().mockResolvedValue(new Response(JSON.stringify({
      group_id: 'fire', source_id: 'rcd-2', revision: 10,
    }), { status: 200, headers: { 'Content-Type': 'application/json' } }));
    vi.stubGlobal('fetch', fetchMock);
    const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });

    const view = render(
      <QueryClientProvider client={client}>
        <SourceSwitchDialog open group={group} sources={sources} sessions={sessions} initialScope="single_session" initialSessionId="session-1" onClose={() => undefined} />
      </QueryClientProvider>,
    );

    // If session disconnects while open, disable submit and warn
    view.rerender(
      <QueryClientProvider client={client}>
        <SourceSwitchDialog open group={group} sources={sources} sessions={[]} initialScope="single_session" initialSessionId="session-1" onClose={() => undefined} />
      </QueryClientProvider>,
    );
    expect(screen.getByText(/原目标上位机连接已断开/)).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '确认切换' })).toBeDisabled();

    // Restore session and submit
    view.rerender(
      <QueryClientProvider client={client}>
        <SourceSwitchDialog open group={group} sources={sources} sessions={sessions} initialScope="single_session" initialSessionId="session-1" onClose={() => undefined} />
      </QueryClientProvider>,
    );

    const user = userEvent.setup();
    await user.click(screen.getByRole('button', { name: '确认切换' }));

    await waitFor(() => expect(fetchMock).toHaveBeenCalledOnce());
    const [url, init] = fetchMock.mock.calls[0] as [string, RequestInit];
    expect(url).toBe('/api/v1/sessions/session-1/groups/fire/selection');
    expect(init.headers).toMatchObject({ 'If-Match': '"9"' });
    expect(JSON.parse(String(init.body))).toEqual({ source_id: 'rcd-2' });
  });

  it('disables sources whose catalog is not ready and renders Chinese reason', () => {
    const discovering: Source = { ...sources[1], catalogState: 'Discovering', selectable: false, connectionState: 'Disconnected' };
    render(
      <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } })}>
        <SourceSwitchDialog open group={group} sources={[sources[0], discovering]} sessions={sessions} onClose={() => undefined} />
      </QueryClientProvider>,
    );
    expect(screen.getByRole('radio', { name: /备采集网关 B/ })).toBeDisabled();
    expect(screen.getByText(/不可选 · 点表扫描中/)).toBeInTheDocument();
  });

  it('offers inline 刷新最新版本 on 409 revision_conflict and retries cleanly', async () => {
    const fetchMock = vi.fn()
      .mockResolvedValueOnce(new Response(JSON.stringify({ error: { code: 'revision_conflict', message: 'revision conflict' } }), { status: 409, headers: { 'Content-Type': 'application/json' } }))
      .mockResolvedValueOnce(new Response(JSON.stringify([{ id: 'fire', name: '一号机消防', default_source_id: 'rcd-1', revision: 12, status: 'Healthy' }]), { status: 200, headers: { 'Content-Type': 'application/json' } }))
      .mockResolvedValueOnce(new Response(JSON.stringify([]), { status: 200, headers: { 'Content-Type': 'application/json' } }))
      .mockResolvedValueOnce(new Response(JSON.stringify({
        group: { id: 'fire', name: '一号机消防', default_source_id: 'rcd-2', revision: 13, status: 'Healthy' },
        updated_default: true,
        switched_sessions: 0,
        session_ids: [],
      }), { status: 200, headers: { 'Content-Type': 'application/json' } }));
    vi.stubGlobal('fetch', fetchMock);
    const onClose = vi.fn();

    const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
    render(
      <QueryClientProvider client={client}>
        <SourceSwitchDialog open group={group} sources={sources} sessions={sessions} onClose={onClose} />
      </QueryClientProvider>,
    );

    const user = userEvent.setup();
    await user.click(screen.getByRole('button', { name: '确认切换' }));
    expect(await screen.findByRole('alert')).toHaveTextContent('版本冲突');

    await user.click(screen.getByRole('button', { name: '刷新最新版本' }));
    await waitFor(() => expect(screen.queryByRole('alert')).not.toBeInTheDocument());

    await user.click(screen.getByRole('button', { name: '确认切换' }));
    await waitFor(() => expect(onClose).toHaveBeenCalledOnce());

    const switchCalls = fetchMock.mock.calls.filter(([url]) => String(url) === '/api/v1/groups/fire/switch');
    expect(switchCalls).toHaveLength(2);
    expect((switchCalls[0][1] as RequestInit).headers).toMatchObject({ 'If-Match': '"4"' });
    expect((switchCalls[1][1] as RequestInit).headers).toMatchObject({ 'If-Match': '"12"' });
  });

  it('shows 未选源 for empty-string session selection, friendly source names, and no double-prefixed 点表冲突 with clear-default notice', () => {
    const conflictedSources: Source[] = [
      { ...sources[0], catalogState: 'CatalogConflict', selectable: false },
      { ...sources[1], catalogState: 'CatalogConflict', selectable: false },
    ];
    const emptySession: UaSession[] = [{
      ...sessions[0],
      selectedSources: { fire: '' },
    }];

    render(
      <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } })}>
        <SourceSwitchDialog open group={group} sources={conflictedSources} sessions={emptySession} initialScope="single_session" onClose={() => undefined} />
      </QueryClientProvider>,
    );

    // Friendly name in dialog description
    expect(screen.getByText(/当前默认源：主采集网关 A/)).toBeInTheDocument();
    // Empty-string session selection renders 未选源 (not default source!)
    expect(screen.getByRole('option', { name: /当前：未选源/ })).toBeInTheDocument();
    // No duplicated 点表点表冲突
    expect(screen.getAllByText('不可选 · 点表冲突')).toHaveLength(2);
    expect(screen.queryByText(/点表点表冲突/)).not.toBeInTheDocument();
    // Clear-default guidance when no target source is selectable
    expect(screen.getByText(/清除分组默认源/)).toBeInTheDocument();
  });
});
