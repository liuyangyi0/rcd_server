import { afterEach, describe, expect, it, vi } from 'vitest';
import { api, ApiError, apiErrorMessage, downloadFromApi, request } from './client';
import { setOperatorName } from '../lib/operator';

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } });
}

afterEach(() => {
  vi.unstubAllGlobals();
  window.localStorage.clear();
});

describe('API client contract', () => {
  it('serializes device mappings while preserving the explicit empty-array removal', async () => {
    const fetchMock = vi.fn().mockImplementation(() => Promise.resolve(jsonResponse({ id: 'rcd-1', group_id: 'fallback', revision: 4 })));
    vi.stubGlobal('fetch', fetchMock);
    await api.updateSource('rcd-1', { id: 'rcd-1', groupId: 'fallback', endpoint: 'opc.tcp://lower:4840', groupBindings: [{ portId: '/dev/ttyS0', deviceId: '1', groupId: 'device-a' }], revision: 3 });
    const [, init] = fetchMock.mock.calls[0] as [string, RequestInit];
    expect(init.headers).toMatchObject({ 'If-Match': '"3"' });
    expect(JSON.parse(String(init.body))).toMatchObject({ group_id: 'fallback', group_bindings: [{ port_id: '/dev/ttyS0', device_id: '1', group_id: 'device-a' }] });
    await api.updateSource('rcd-1', { id: 'rcd-1', groupId: 'fallback', endpoint: 'opc.tcp://lower:4840', groupBindings: [], revision: 4 });
    expect(JSON.parse(String((fetchMock.mock.calls[1][1] as RequestInit).body))).toHaveProperty('group_bindings', []);
  });

  it('requests topology summaries and paginates physical ownership filters', async () => {
    const fetchMock = vi.fn().mockImplementation(() => Promise.resolve(jsonResponse({ ports: [], items: [] })));
    vi.stubGlobal('fetch', fetchMock);
    await api.sourceTopology('lower-1');
    expect(fetchMock.mock.calls[0][0]).toBe('/api/v1/sources/lower-1/topology');
    await api.points({ page: 2, pageSize: 50, sourceId: 'lower-1', portId: '/dev/ttyS0', deviceId: '2' });
    expect(fetchMock.mock.calls[1][0]).toBe('/api/v1/points?limit=50&offset=50&source_id=lower-1&port_id=%2Fdev%2FttyS0&device_id=2');
  });

  it('uses If-Match and snake_case without a body revision', async () => {
    const fetchMock = vi.fn().mockResolvedValue(jsonResponse({ id: 'fire', name: 'Fire', default_source_id: 'rcd-1', revision: 8 }));
    vi.stubGlobal('fetch', fetchMock);
    await api.updateGroup('fire', { id: 'fire', name: 'Fire', defaultSourceId: 'rcd-1', revision: 7 });

    const [url, init] = fetchMock.mock.calls[0] as [string, RequestInit];
    expect(url).toBe('/api/v1/groups/fire');
    expect(init.headers).toMatchObject({ 'If-Match': '"7"' });
    const body = JSON.parse(String(init.body)) as Record<string, unknown>;
    expect(body).toEqual({ id: 'fire', name: 'Fire', default_source_id: 'rcd-1' });
    expect(body).not.toHaveProperty('revision');
  });

  it('maps UI pages to limit, offset and q', async () => {
    const fetchMock = vi.fn().mockResolvedValue(jsonResponse({ items: [], total: 0, limit: 50, offset: 100 }));
    vi.stubGlobal('fetch', fetchMock);
    await api.points({ page: 3, pageSize: 50, query: 'KKS', groupId: 'fire' });
    expect(String(fetchMock.mock.calls[0][0])).toBe('/api/v1/points?limit=50&offset=100&q=KKS&group_id=fire');
  });

  it('passes session/diagnostic route filters and the local operator audit label', async () => {
    const fetchMock = vi.fn().mockResolvedValue(jsonResponse({ items: [], total: 0, limit: 25, offset: 0 }));
    vi.stubGlobal('fetch', fetchMock);
    setOperatorName('Alice');
    await api.points({ page: 1, pageSize: 25, groupId: 'fire', sourceId: 'catalog-a', routeSourceId: 'route-b', sessionId: 'session-1', status: 'Bad', kind: 'connection' });
    const [url, init] = fetchMock.mock.calls[0] as [string, RequestInit];
    expect(url).toBe('/api/v1/points?limit=25&offset=0&group_id=fire&source_id=catalog-a&route_source_id=route-b&session_id=session-1&status=Bad&kind=connection');
    expect(init.headers).toMatchObject({ 'X-RCD-Operator': 'Alice' });
  });

  it('uses the dedicated page contract for the station version inventory', async () => {
    const fetchMock = vi.fn().mockResolvedValue(jsonResponse({ items: [], page: 3, page_size: 50, total: 0, summary: {} }));
    vi.stubGlobal('fetch', fetchMock);
    await api.deviceVersions({ page: 3, pageSize: 50, query: 'V1.4', sourceId: 'lower-a', portId: '/dev/ttyWCH0', moduleType: 'domestic', status: 'success' });
    expect(fetchMock.mock.calls[0][0]).toBe('/api/v1/device-versions?page=3&page_size=50&q=V1.4&source_id=lower-a&port_id=%2Fdev%2FttyWCH0&module_type=domestic&status=success');
  });

  it('forwards point-query cancellation to fetch without turning cancellation into an API outage', async () => {
    const controller = new AbortController();
    const cancelled = new DOMException('Query superseded', 'AbortError');
    const fetchMock = vi.fn((_url: string, init: RequestInit) => new Promise<Response>((_resolve, reject) => {
      init.signal?.addEventListener('abort', () => reject(cancelled), { once: true });
    }));
    vi.stubGlobal('fetch', fetchMock);
    const request = api.points({ groupId: 'device-a', routeSourceId: 'lower-a' }, controller.signal);
    expect(fetchMock.mock.calls[0][1].signal).toBe(controller.signal);
    controller.abort();
    await expect(request).rejects.toBe(cancelled);
  });

  it('unwraps the backend error envelope', async () => {
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(jsonResponse({ error: { code: 'revision_conflict', message: 'revision conflict', details: { expected: 2, actual: 3 } } }, 409)));
    await expect(api.deleteGroup('fire', 2)).rejects.toMatchObject({ status: 409, code: 'revision_conflict', message: 'revision conflict' } satisfies Partial<ApiError>);
  });

  it('ignores null backend error details instead of formatting ": null"', async () => {
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(jsonResponse({ error: { code: 'invalid_credentials', message: '账号或密码错误', details: null } }, 401)));
    let caught: unknown;
    try {
      await request('/auth/login', { method: 'POST', body: JSON.stringify({ username: 'admin', password: 'wrong' }) });
    } catch (error) {
      caught = error;
    }
    expect(caught).toBeInstanceOf(ApiError);
    expect(caught).toMatchObject({ status: 401, code: 'invalid_credentials', message: '账号或密码错误', detail: undefined });
    expect(apiErrorMessage(caught)).toBe('账号或密码错误');
  });

  it('preserves an explicit empty password so callers can clear the credential', async () => {
    const fetchMock = vi.fn().mockResolvedValue(jsonResponse({
      id: 'rcd-1', group_id: 'fire', name: 'RCD 1', endpoint: 'opc.tcp://127.0.0.1:4841',
      security_policy: 'None', security_mode: 'None', enabled: true, revision: 3,
    }));
    vi.stubGlobal('fetch', fetchMock);

    await api.updateSource('rcd-1', {
      id: 'rcd-1', groupId: 'fire', name: 'RCD 1', endpoint: 'opc.tcp://127.0.0.1:4841',
      securityPolicy: 'None', securityMode: 'None', username: 'operator', password: '', enabled: true, revision: 2,
    });

    const [, init] = fetchMock.mock.calls[0] as [string, RequestInit];
    expect(JSON.parse(String(init.body))).toMatchObject({ username: 'operator', password: '' });
  });

  it('percent-encodes non-ASCII operator names so browser Fetch Headers never throw', async () => {
    const fetchMock = vi.fn().mockResolvedValue(jsonResponse({ items: [], total: 0, limit: 50, offset: 0 }));
    vi.stubGlobal('fetch', fetchMock);
    setOperatorName('值班员');
    await api.points({ page: 1, pageSize: 50 });
    const [, init] = fetchMock.mock.calls[0] as [string, RequestInit];
    const headers = new Headers(init.headers);
    expect(headers.get('X-RCD-Operator')).toBe(encodeURIComponent('值班员'));
  });

  it('dispatches distinct auth events for login_required and password_change_required', async () => {
    const expired = vi.fn();
    const passwordChange = vi.fn();
    window.addEventListener('rcd-auth-expired', expired);
    window.addEventListener('rcd-auth-password-change-required', passwordChange);
    try {
      vi.stubGlobal('fetch', vi.fn().mockResolvedValue(jsonResponse({ error: { code: 'password_change_required', message: '请先修改初始密码' } }, 403)));
      await expect(request('/overview')).rejects.toMatchObject({ status: 403, code: 'password_change_required' });
      expect(passwordChange).toHaveBeenCalledOnce();
      expect(expired).not.toHaveBeenCalled();

      vi.stubGlobal('fetch', vi.fn().mockResolvedValue(jsonResponse({ error: { code: 'login_required', message: '请先登录' } }, 401)));
      await expect(request('/overview')).rejects.toMatchObject({ status: 401, code: 'login_required' });
      expect(expired).toHaveBeenCalledOnce();
    } finally {
      window.removeEventListener('rcd-auth-expired', expired);
      window.removeEventListener('rcd-auth-password-change-required', passwordChange);
    }
  });

  it('downloads authenticated exports with credentials and triggers auth expiry on 401', async () => {
    const expired = vi.fn();
    window.addEventListener('rcd-auth-expired', expired);
    const createObjectURL = vi.fn(() => 'blob:mock-export');
    const revokeObjectURL = vi.fn();
    const click = vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(() => undefined);
    const originalCreate = URL.createObjectURL;
    const originalRevoke = URL.revokeObjectURL;
    URL.createObjectURL = createObjectURL;
    URL.revokeObjectURL = revokeObjectURL;
    try {
      const fetchMock = vi.fn()
        .mockResolvedValueOnce(new Response('NodeId,Value\nA,1\n', {
          status: 200,
          headers: { 'Content-Type': 'text/csv', 'Content-Disposition': 'attachment; filename="rcd-manager-points.csv"' },
        }))
        .mockResolvedValueOnce(jsonResponse({ error: { code: 'login_required', message: '请先登录' } }, 401));
      vi.stubGlobal('fetch', fetchMock);
      await downloadFromApi('/points/export?limit=50&offset=0', 'fallback.csv');
      expect(fetchMock).toHaveBeenCalledWith('/api/v1/points/export?limit=50&offset=0', expect.objectContaining({ method: 'GET', credentials: 'same-origin' }));
      expect(createObjectURL).toHaveBeenCalledOnce();
      expect(click).toHaveBeenCalledOnce();
      await new Promise<void>((resolve) => window.setTimeout(resolve, 0));
      expect(revokeObjectURL).toHaveBeenCalledWith('blob:mock-export');

      await expect(downloadFromApi('/points/export', 'fallback.csv')).rejects.toMatchObject({ status: 401, code: 'login_required' });
      expect(expired).toHaveBeenCalledOnce();
    } finally {
      URL.createObjectURL = originalCreate;
      URL.revokeObjectURL = originalRevoke;
      click.mockRestore();
      window.removeEventListener('rcd-auth-expired', expired);
    }
  });

  it('sends pre-save draft probe payloads matching Go SourceProbeDraftRequest', async () => {
    const fetchMock = vi.fn().mockImplementation(() => Promise.resolve(jsonResponse({
      source_id: 'rcd-1',
      endpoint: 'opc.tcp://192.168.10.46:4841',
      ok: true,
      endpoint_count: 2,
      namespace_count: 3,
      variable_count: 18,
      method_count: 2,
      duration_ms: 42,
      tested_at: '2026-04-01T00:00:00Z',
      stages: [
        { name: 'DiscoverEndpoints', ok: true, duration_ms: 10 },
        { name: 'ConnectAndActivateSession', ok: true, duration_ms: 12 },
        { name: 'ResolveNamespaceArray', ok: true, duration_ms: 8 },
        { name: 'BrowseAndValidateCatalog', ok: true, duration_ms: 12 },
      ],
    })));
    vi.stubGlobal('fetch', fetchMock);

    // Edit-mode reuse of saved password: omit password field.
    const result = await api.probeSourceDraft({
      sourceId: 'rcd-1',
      endpoint: ' opc.tcp://192.168.10.46:4841 ',
      securityPolicy: 'Basic256Sha256',
      securityMode: 'SignAndEncrypt',
      username: 'user1',
    });
    expect(result).toMatchObject({ ok: true, variableCount: 18, methodCount: 2, endpointCount: 2, namespaceCount: 3 });
    expect(fetchMock.mock.calls[0][0]).toBe('/api/v1/sources/probe');
    const firstBody = JSON.parse(String((fetchMock.mock.calls[0][1] as RequestInit).body)) as Record<string, unknown>;
    expect(firstBody).toEqual({
      source_id: 'rcd-1',
      endpoint: 'opc.tcp://192.168.10.46:4841',
      security_policy: 'Basic256Sha256',
      security_mode: 'SignAndEncrypt',
      username: 'user1',
    });
    expect(firstBody).not.toHaveProperty('password');
    expect(firstBody).not.toHaveProperty('clear_password');

    // Explicit clearPassword serializes as password: "" without unknown clear_password key.
    await api.probeSourceDraft({
      sourceId: 'rcd-1',
      endpoint: 'opc.tcp://192.168.10.46:4841',
      securityPolicy: 'None',
      securityMode: 'None',
      clearPassword: true,
    });
    const secondBody = JSON.parse(String((fetchMock.mock.calls[1][1] as RequestInit).body)) as Record<string, unknown>;
    expect(secondBody).toEqual({
      source_id: 'rcd-1',
      endpoint: 'opc.tcp://192.168.10.46:4841',
      security_policy: 'None',
      security_mode: 'None',
      password: '',
    });
    expect(secondBody).not.toHaveProperty('clear_password');
  });
});
