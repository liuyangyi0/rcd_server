import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, renderHook, waitFor } from '@testing-library/react';
import type { ReactNode } from 'react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { useLowerLogs, type LowerLogParams } from './lowerLogs';

afterEach(() => vi.unstubAllGlobals());

function response(message: string, sourceId = 'source-a') {
  return new Response(JSON.stringify({ items: [{ source_id: sourceId, boot_id: 'boot', sequence: 1, timestamp: '2026-11-01T01:00:00Z', received_at: '2026-11-01T01:00:00Z', level: 'INFO', component: 'serial', message }], total: 1, limit: 50, offset: 0, push_state: 'stored' }), { headers: { 'Content-Type': 'application/json' } });
}

describe('lower log placeholder scope', () => {
  const changes: Array<[string, Partial<LowerLogParams>]> = [
    ['source', { sourceId: 'source-b' }],
    ['search', { query: 'new' }],
    ['level', { level: 'ERROR' }],
    ['port', { portId: '/dev/ttyWCH1' }],
    ['time window', { from: '2026-11-01T01:00:00Z' }],
  ];
  it.each(changes)('does not present old logs as the new %s result', async (_label, change) => {
    let resolve!: (value: Response) => void;
    const pending = new Promise<Response>((done) => { resolve = done; });
    const fetchMock = vi.fn().mockResolvedValueOnce(response('OLD')).mockReturnValueOnce(pending);
    vi.stubGlobal('fetch', fetchMock);
    const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
    const wrapper = ({ children }: { children: ReactNode }) => <QueryClientProvider client={client}>{children}</QueryClientProvider>;
    const params: LowerLogParams = { sourceId: 'source-a', page: 1, pageSize: 50 };
    const view = renderHook(({ input }) => useLowerLogs(input), { wrapper, initialProps: { input: params } });
    await waitFor(() => expect(view.result.current.data?.items[0].message).toBe('OLD'));
    view.rerender({ input: { ...params, ...change } });
    await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2));
    expect(view.result.current.data).toBeUndefined();
    await act(async () => { resolve(response('NEW', change.sourceId ?? params.sourceId)); });
    await waitFor(() => expect(view.result.current.data?.items[0].message).toBe('NEW'));
  });
});
