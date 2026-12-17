import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, describe, expect, it, vi } from 'vitest';
import type { Source } from '../../api/types';
import { SourceDiagnosticsModal } from './SourceDiagnosticsModal';

function makeSource(id: string, overrides: Partial<Source> = {}): Source {
  return {
    id,
    name: id,
    groupId: 'fire',
    endpoint: `opc.tcp://127.0.0.1:4841/${id}`,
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
    variableCount: 1,
    methodCount: 0,
    statusCodeCounts: {},
    reconnectCount: 0,
    monitoredCount: 1,
    goodPoints: 1,
    badPoints: 0,
    totalPoints: 1,
    revision: 1,
    ...overrides,
  };
}

function deferredResponse() {
  let resolve!: (response: Response) => void;
  const promise = new Promise<Response>((res) => {
    resolve = res;
  });
  return { promise, resolve };
}

afterEach(() => vi.unstubAllGlobals());

describe('SourceDiagnosticsModal', () => {
  it('ignores slow probe responses from a previous source and supports 重新测试', async () => {
    const probeA = deferredResponse();
    const probeB = deferredResponse();
    let probeBCount = 0;
    const fetchMock = vi.fn((url: string) => {
      if (url.includes('/source-a/probe')) return probeA.promise;
      probeBCount += 1;
      if (probeBCount === 1) return probeB.promise;
      return Promise.resolve(new Response(JSON.stringify({
        source_id: 'source-b', endpoint: 'opc.tcp://127.0.0.1:4841/source-b', ok: true,
        endpoint_count: 1, namespace_count: 2, variable_count: 55, method_count: 2,
        duration_ms: 19, tested_at: '2026-08-25T01:05:00Z',
        stages: [{ name: 'DiscoverEndpoints', ok: true, duration_ms: 5 }],
      }), { status: 200, headers: { 'Content-Type': 'application/json' } }));
    });
    vi.stubGlobal('fetch', fetchMock);

    const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
    const view = render(
      <QueryClientProvider client={client}>
        <SourceDiagnosticsModal source={makeSource('source-a')} mode="probe" onClose={() => undefined} />
      </QueryClientProvider>,
    );

    view.rerender(
      <QueryClientProvider client={client}>
        <SourceDiagnosticsModal source={makeSource('source-b')} mode="probe" onClose={() => undefined} />
      </QueryClientProvider>,
    );

    probeB.resolve(new Response(JSON.stringify({
      source_id: 'source-b', endpoint: 'opc.tcp://127.0.0.1:4841/source-b', ok: true,
      endpoint_count: 1, namespace_count: 2, variable_count: 42, method_count: 1,
      duration_ms: 25, tested_at: '2026-08-25T01:00:00Z',
      stages: [{ name: 'ConnectAndActivateSession', ok: true, duration_ms: 12 }],
    }), { status: 200, headers: { 'Content-Type': 'application/json' } }));

    expect(await screen.findByText(/发现 42 个点位/)).toBeInTheDocument();
    expect(screen.getByText('建立连接与认证')).toBeInTheDocument();

    probeA.resolve(new Response(JSON.stringify({
      source_id: 'source-a', endpoint: 'opc.tcp://127.0.0.1:4841/source-a', ok: false, error: 'stale source A error',
      endpoint_count: 0, namespace_count: 0, variable_count: 0, method_count: 0,
      duration_ms: 900, tested_at: '2026-08-25T01:00:00Z', stages: [],
    }), { status: 200, headers: { 'Content-Type': 'application/json' } }));

    await waitFor(() => expect(screen.getByText(/发现 42 个点位/)).toBeInTheDocument());
    expect(screen.queryByText(/stale source A error/)).not.toBeInTheDocument();

    const user = userEvent.setup();
    await user.click(screen.getByRole('button', { name: '重新测试' }));
    expect(await screen.findByText(/发现 55 个点位/)).toBeInTheDocument();
  });

  it('translates conflict kinds to Chinese and preserves whitespace identifiers', () => {
    const source = makeSource('source-a', {
      catalogState: 'CatalogConflict',
      catalogConflicts: [{
        kind: 'TypeMismatch',
        groupId: 'fire',
        identifier: 'KKS-001 ',
        sourceIds: ['source-a', 'source-b'],
        message: 'data type differs',
      }],
    });
    render(
      <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
        <SourceDiagnosticsModal source={source} mode="conflicts" onClose={() => undefined} />
      </QueryClientProvider>,
    );

    const identifierEl = screen.getByTitle(/\"KKS-001 \"/);
    expect(identifierEl).toHaveClass('node-id-exact', 'node-id-whitespace');
    expect(identifierEl.textContent).toBe('KKS-001 ');
    expect(screen.getByText(/数据类型不一致/)).toBeInTheDocument();
  });

  it('shows lastError or quarantine fallback when catalogConflicts is empty on a conflicted source', () => {
    const source = makeSource('source-q2', {
      catalogState: 'CatalogConflict',
      catalogConflicts: [],
      lastError: undefined,
    });
    render(
      <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
        <SourceDiagnosticsModal source={source} mode="conflicts" onClose={() => undefined} />
      </QueryClientProvider>,
    );

    expect(screen.queryByText('该采集源当前没有点表冲突。')).not.toBeInTheDocument();
    expect(screen.getByText(/点表冲突隔离状态/)).toBeInTheDocument();
  });
});
