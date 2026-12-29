import { act, render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { api } from '../../api/client';
import type { Source, SourceProbeResult } from '../../api/types';
import { SourceDiagnosticsModal } from './SourceDiagnosticsModal';

const baseSource: Omit<Source, 'id' | 'name' | 'endpoint'> = {
  groupId: 'fire',
  securityPolicy: 'None',
  securityMode: 'None',
  hasPassword: false,
  enabled: true,
  connectionState: 'Connected',
  sessionState: 'Active',
  subscriptionState: 'Active',
  catalogState: 'Ready',
  reconnectCount: 0,
  monitoredCount: 1,
  goodPoints: 1,
  badPoints: 0,
  totalPoints: 1,
  revision: 1,
};

const sourceA: Source = { ...baseSource, id: 'rcd-a', name: 'RCD A', endpoint: 'opc.tcp://10.0.0.1:4841' };
const sourceB: Source = { ...baseSource, id: 'rcd-b', name: 'RCD B', endpoint: 'opc.tcp://10.0.0.2:4841' };

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (reason: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

afterEach(() => vi.restoreAllMocks());

describe('SourceDiagnosticsModal', () => {
  it('ignores a slow probe response from a previous source after switching sources', async () => {
    const probeA = deferred<SourceProbeResult>();
    const probeB = deferred<SourceProbeResult>();
    vi.spyOn(api, 'probeSource').mockImplementation((id) => (id === 'rcd-a' ? probeA.promise : probeB.promise));

    const view = render(<SourceDiagnosticsModal source={sourceA} mode="probe" onClose={() => undefined} />);
    expect(screen.getByText(/正在发现 Endpoint/)).toBeInTheDocument();

    view.rerender(<SourceDiagnosticsModal source={sourceB} mode="probe" onClose={() => undefined} />);
    await act(async () => {
      probeB.resolve({
        sourceId: 'rcd-b',
        endpoint: sourceB.endpoint,
        ok: true,
        variableCount: 12,
        methodCount: 2,
        endpointCount: 1,
        namespaceCount: 3,
        durationMs: 25,
        testedAt: '2026-04-01T00:00:00Z',
        stages: [{ name: 'DiscoverEndpoints', ok: true, durationMs: 10 }],
      });
      await probeB.promise;
    });
    expect(await screen.findByText(/发现 12 个变量和 2 个方法/)).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '打开下级运维' })).not.toBeInTheDocument();

    await act(async () => {
      probeA.resolve({
        sourceId: 'rcd-a',
        endpoint: sourceA.endpoint,
        ok: false,
        error: 'stale error from source A',
        variableCount: 99,
        methodCount: 9,
        endpointCount: 1,
        namespaceCount: 2,
        durationMs: 500,
        testedAt: '2026-04-01T00:00:00Z',
        stages: [],
      });
      await probeA.promise;
    });
    expect(screen.getByText(/发现 12 个变量和 2 个方法/)).toBeInTheDocument();
    expect(screen.queryByText(/stale error from source A/)).not.toBeInTheDocument();
  });

  it('ignores a late probe rejection from a previous source', async () => {
    const probeA = deferred<SourceProbeResult>();
    const probeB = deferred<SourceProbeResult>();
    vi.spyOn(api, 'probeSource').mockImplementation((id) => (id === 'rcd-a' ? probeA.promise : probeB.promise));

    const view = render(<SourceDiagnosticsModal source={sourceA} mode="probe" onClose={() => undefined} />);
    view.rerender(<SourceDiagnosticsModal source={sourceB} mode="probe" onClose={() => undefined} />);

    await act(async () => {
      probeB.resolve({
        sourceId: 'rcd-b',
        endpoint: sourceB.endpoint,
        ok: true,
        variableCount: 7,
        methodCount: 1,
        endpointCount: 1,
        namespaceCount: 2,
        durationMs: 18,
        testedAt: '2026-04-01T00:00:00Z',
        stages: [],
      });
      await probeB.promise;
    });
    expect(await screen.findByText(/发现 7 个变量和 1 个方法/)).toBeInTheDocument();

    await act(async () => {
      probeA.reject(new Error('source A timeout'));
      await probeA.promise.catch(() => undefined);
    });
    expect(screen.getByText(/发现 7 个变量和 1 个方法/)).toBeInTheDocument();
    expect(screen.queryByText(/source A timeout/)).not.toBeInTheDocument();
  });

  it('renders contextual recovery actions in footer when probe fails', async () => {
    vi.spyOn(api, 'probeSource').mockResolvedValue({
      sourceId: 'rcd-a',
      endpoint: sourceA.endpoint,
      ok: false,
      error: 'connection refused',
      variableCount: 0,
      methodCount: 0,
      endpointCount: 0,
      namespaceCount: 0,
      durationMs: 32,
      testedAt: '2026-04-01T00:00:00Z',
      stages: [{ name: 'DiscoverEndpoints', ok: false, durationMs: 32, message: 'connection refused' }],
    });
    const onOpenOperations = vi.fn();
    const onViewLogs = vi.fn();
    const onEditSource = vi.fn();
    const user = userEvent.setup();

    render(
      <SourceDiagnosticsModal
        source={sourceA}
        mode="probe"
        onClose={() => undefined}
        onOpenOperations={onOpenOperations}
        onViewLogs={onViewLogs}
        onEditSource={onEditSource}
      />,
    );

    expect(await screen.findByText(/连接测试失败/)).toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: '打开下级运维' }));
    await user.click(screen.getByRole('button', { name: '查看下级日志' }));
    await user.click(screen.getByRole('button', { name: '编辑连接' }));
    expect(onOpenOperations).toHaveBeenCalledWith(sourceA);
    expect(onViewLogs).toHaveBeenCalledWith(sourceA);
    expect(onEditSource).toHaveBeenCalledWith(sourceA);
    expect(screen.getByRole('button', { name: '关闭' })).toBeInTheDocument();
  });

  it('renders fallback navigation links when probe rejects without callback handlers', async () => {
    vi.spyOn(api, 'probeSource').mockRejectedValue(new Error('network timeout'));
    render(<SourceDiagnosticsModal source={sourceA} mode="probe" onClose={() => undefined} />);
    expect(await screen.findByText(/network timeout/)).toBeInTheDocument();
    expect(screen.getByRole('link', { name: '打开下级运维' })).toHaveAttribute('href', '#/sources?operations=rcd-a');
    expect(screen.getByRole('link', { name: '查看下级日志' })).toHaveAttribute('href', '#/lower-logs?source=rcd-a');
  });

  it('displays quarantine lastError and recovery actions when catalogState is CatalogConflict with empty catalogConflicts', async () => {
    const quarantined: Source = {
      ...sourceA,
      catalogState: 'CatalogConflict',
      catalogConflicts: [],
      lastError: 'topology quarantined: duplicate KKS across bound groups',
    };
    const onOpenOperations = vi.fn();
    const onViewLogs = vi.fn();
    const onEditSource = vi.fn();
    const user = userEvent.setup();

    render(
      <SourceDiagnosticsModal
        source={quarantined}
        mode="conflicts"
        onClose={() => undefined}
        onOpenOperations={onOpenOperations}
        onViewLogs={onViewLogs}
        onEditSource={onEditSource}
      />,
    );

    expect(screen.queryByText('该来源当前没有点位目录冲突。')).not.toBeInTheDocument();
    expect(screen.getByText(/点位目录已隔离/)).toBeInTheDocument();
    expect(screen.getByText('topology quarantined: duplicate KKS across bound groups')).toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: '打开下级运维' }));
    await user.click(screen.getByRole('button', { name: '查看下级日志' }));
    await user.click(screen.getByRole('button', { name: '编辑连接' }));
    expect(onOpenOperations).toHaveBeenCalledWith(quarantined);
    expect(onViewLogs).toHaveBeenCalledWith(quarantined);
    expect(onEditSource).toHaveBeenCalledWith(quarantined);
  });
});
