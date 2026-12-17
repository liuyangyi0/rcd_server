import { afterEach, describe, expect, it, vi } from 'vitest';
import { api, ApiError, apiErrorMessage } from './client';

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } });
}

afterEach(() => {
  vi.unstubAllGlobals();
});

describe('API client contract', () => {
  it('uses If-Match and omits ignored default_source_id on group mutations', async () => {
    const fetchMock = vi.fn().mockResolvedValue(jsonResponse({ id: 'fire', name: '一号机消防', default_source_id: 'rcd-1', revision: 8 }));
    vi.stubGlobal('fetch', fetchMock);
    await api.updateGroup('fire', { id: 'fire', name: '一号机消防', revision: 7 });

    const [url, init] = fetchMock.mock.calls[0] as [string, RequestInit];
    expect(url).toBe('/api/v1/groups/fire');
    expect(init.headers).toMatchObject({ 'If-Match': '"7"', 'X-RCD-Request': 'web' });
    expect(init.headers).not.toHaveProperty('X-RCD-Operator');
    const body = JSON.parse(String(init.body)) as Record<string, unknown>;
    expect(body).toEqual({ id: 'fire', name: '一号机消防' });
    expect(body).not.toHaveProperty('revision');
    expect(body).not.toHaveProperty('default_source_id');
  });

  it('parses /healthz structured checks even when HTTP status is 503', async () => {
    const fetchMock = vi.fn().mockResolvedValue(jsonResponse({
      ok: false,
      status: 'unhealthy',
      time: '2026-08-25T01:00:00Z',
      checks: {
        database: 'ok',
        upstream_catalog: 'duplicate node id',
      },
    }, 503));
    vi.stubGlobal('fetch', fetchMock);

    const status = await api.health();
    expect(fetchMock.mock.calls[0][0]).toBe('/healthz');
    expect(status.ok).toBe(false);
    expect(status.checks.database).toBe('ok');
    expect(status.checks.upstream_catalog).toBe('duplicate node id');
  });

  it('calls POST /api/v1/sources/probe, PUT /api/v1/groups/{id}/switch, and POST /api/v1/alarms/acknowledge-all', async () => {
    const fetchMock = vi.fn()
      .mockResolvedValueOnce(jsonResponse({
        source_id: '', endpoint: 'opc.tcp://10.10.1.21:4840/', ok: true,
        endpoint_count: 1, namespace_count: 2, variable_count: 15, method_count: 1, duration_ms: 40,
        tested_at: '2026-08-25T01:00:00Z', stages: [],
      }))
      .mockResolvedValueOnce(jsonResponse({
        group: { id: 'fire', name: '消防', default_source_id: 'rcd-2', revision: 5, status: 'Healthy' },
        updated_default: true,
        switched_sessions: 2,
        session_ids: ['s-1', 's-2'],
      }))
      .mockResolvedValueOnce(jsonResponse({ acknowledged_count: 3 }));
    vi.stubGlobal('fetch', fetchMock);

    const probe = await api.probeSourceDraft({
      endpoint: 'opc.tcp://10.10.1.21:4840/',
      securityPolicy: 'None',
      securityMode: 'None',
    });
    expect(probe.ok).toBe(true);
    expect(probe.variableCount).toBe(15);
    expect(fetchMock.mock.calls[0][0]).toBe('/api/v1/sources/probe');

    const switched = await api.switchGroupSource('fire', {
      sourceId: 'rcd-2',
      updateDefault: true,
      applyAllSessions: true,
      revision: 4,
    });
    expect(switched.switchedSessions).toBe(2);
    expect(switched.updatedDefault).toBe(true);
    expect(fetchMock.mock.calls[1][0]).toBe('/api/v1/groups/fire/switch');
    expect((fetchMock.mock.calls[1][1] as RequestInit).headers).toMatchObject({ 'If-Match': '"4"', 'X-RCD-Request': 'web' });
    expect(JSON.parse(String((fetchMock.mock.calls[1][1] as RequestInit).body))).toEqual({
      source_id: 'rcd-2',
      update_default: true,
      apply_all_sessions: true,
      session_ids: [],
    });

    const ackAll = await api.acknowledgeAllAlarms();
    expect(ackAll.acknowledgedCount).toBe(3);
    expect(fetchMock.mock.calls[2][0]).toBe('/api/v1/alarms/acknowledge-all');
  });

  it('maps UI pages to limit, offset, q, and filters without sending X-RCD-Operator', async () => {
    const fetchMock = vi.fn().mockResolvedValue(jsonResponse({ items: [], total: 0, limit: 25, offset: 50 }));
    vi.stubGlobal('fetch', fetchMock);
    await api.points({ page: 3, pageSize: 25, query: 'KKS', groupId: 'fire', routeSourceId: 'route-b', sessionId: 'session-1', status: 'Bad', kind: 'connection' });

    const [url, init] = fetchMock.mock.calls[0] as [string, RequestInit];
    expect(url).toBe('/api/v1/points?limit=25&offset=50&q=KKS&group_id=fire&route_source_id=route-b&session_id=session-1&status=Bad&kind=connection');
    expect(init.headers).not.toHaveProperty('X-RCD-Operator');
    expect(init.headers).not.toHaveProperty('X-RCD-Request');
  });

  it('sends X-RCD-Request on all mutating requests including bodyless POST and DELETE', async () => {
    const fetchMock = vi.fn()
      .mockResolvedValueOnce(jsonResponse({ source_id: 'rcd-1', ok: true, endpoint_count: 1, namespace_count: 2, variable_count: 1, method_count: 0, duration_ms: 10, tested_at: '2026-08-25T00:00:00Z', stages: [] }))
      .mockResolvedValueOnce(jsonResponse({ id: 'rcd-1', group_id: 'fire', endpoint: 'opc.tcp://127.0.0.1:4841', revision: 2 }))
      .mockResolvedValueOnce(new Response(null, { status: 204 }))
      .mockResolvedValueOnce(new Response(null, { status: 204 }));
    vi.stubGlobal('fetch', fetchMock);

    await api.probeSource('rcd-1');
    await api.restartSource('rcd-1', 1, true);
    await api.deleteSource('rcd-1', 3);
    await api.deleteGroup('fire', 4);

    for (const [, init] of fetchMock.mock.calls as Array<[string, RequestInit]>) {
      expect(init.headers).toMatchObject({ 'X-RCD-Request': 'web' });
      expect(init.headers).not.toHaveProperty('Content-Type');
    }
  });

  it('maps structured backend error codes to actionable Chinese messages before raw English text', () => {
    expect(apiErrorMessage(new ApiError(409, { code: 'revision_conflict', message: 'revision conflict' }, 'fallback'))).toContain('版本冲突');
    expect(apiErrorMessage(new ApiError(409, { code: 'pending_command', message: 'group has pending commands' }, 'fallback'))).toContain('等待回执');
    expect(apiErrorMessage(new ApiError(409, { code: 'resource_in_use', message: 'source in use' }, 'fallback'))).toContain('默认源或在线上位机使用');
    expect(apiErrorMessage(new ApiError(409, { code: 'source_not_selectable', message: 'source catalog is not selectable' }, 'fallback'))).toContain('点表尚未就绪');
    expect(apiErrorMessage(new ApiError(409, { code: 'already_exists', message: 'already exists' }, 'fallback'))).toContain('标识 (ID) 已存在');
    expect(apiErrorMessage(new ApiError(422, { code: 'invalid_request', message: 'endpoint: must be an opc.tcp URL' }, 'fallback'))).toContain('有效的 opc.tcp:// 地址');
    expect(apiErrorMessage(new ApiError(404, { code: 'not_found', message: 'not found' }, 'fallback'))).toContain('目标对象不存在');
  });

  it('preserves an explicit empty password so callers can clear credentials', async () => {
    const fetchMock = vi.fn().mockResolvedValue(jsonResponse({
      id: 'rcd-1', group_id: 'fire', name: 'RCD 1', endpoint: 'opc.tcp://127.0.0.1:4841',
      security_policy: 'Basic256Sha256', security_mode: 'SignAndEncrypt', enabled: true, revision: 3,
    }));
    vi.stubGlobal('fetch', fetchMock);

    await api.updateSource('rcd-1', {
      id: 'rcd-1', groupId: 'fire', name: 'RCD 1', endpoint: 'opc.tcp://127.0.0.1:4841',
      securityPolicy: 'Basic256Sha256', securityMode: 'SignAndEncrypt', username: 'operator', password: '', enabled: true, revision: 2,
    });

    const [, init] = fetchMock.mock.calls[0] as [string, RequestInit];
    expect(JSON.parse(String(init.body))).toMatchObject({ username: 'operator', password: '' });
  });

  it('fetches /api/v1/sources without unused pagination params and builds pointsExportUrl with kind=writable', async () => {
    const fetchMock = vi.fn().mockResolvedValue(jsonResponse({ items: [] }));
    vi.stubGlobal('fetch', fetchMock);

    await api.sources();
    expect(fetchMock.mock.calls[0][0]).toBe('/api/v1/sources');

    const exportUrl = api.pointsExportUrl({ groupId: 'fire', kind: 'writable', query: 'CMD' });
    expect(exportUrl).toContain('/api/v1/points/export?');
    expect(exportUrl).toContain('group_id=fire');
    expect(exportUrl).toContain('kind=writable');
    expect(exportUrl).toContain('q=CMD');
  });

  it('requires revision for switchGroupSource when updateDefault is true, and makes it optional when false', async () => {
    const fetchMock = vi.fn().mockResolvedValue(jsonResponse({
      group: { id: 'fire', name: '消防', default_source_id: 'rcd-1', revision: 4, status: 'Healthy' },
      updated_default: false,
      switched_sessions: 1,
      session_ids: ['s-1'],
    }));
    vi.stubGlobal('fetch', fetchMock);

    await expect(
      api.switchGroupSource('fire', { sourceId: 'rcd-2', updateDefault: true, applyAllSessions: true } as unknown as Parameters<typeof api.switchGroupSource>[1]),
    ).rejects.toMatchObject({ status: 428, code: 'revision_required' });
    expect(fetchMock).not.toHaveBeenCalled();

    await api.switchGroupSource('fire', { sourceId: 'rcd-2', updateDefault: false, applyAllSessions: true });
    expect(fetchMock).toHaveBeenCalledOnce();
    expect((fetchMock.mock.calls[0][1] as RequestInit).headers).not.toHaveProperty('If-Match');
  });
});
