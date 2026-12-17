import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { useGroups } from '../../api/queries';
import type { Group } from '../../api/types';
import { GroupFormModal } from './GroupFormModal';

const group: Group = {
  id: 'fire',
  name: '一号机消防',
  defaultSourceId: 'rcd-1',
  selectionRevision: 4,
  memberSourceIds: ['rcd-1'],
  sourceCount: 1,
  goodPoints: 1,
  badPoints: 0,
  totalPoints: 1,
  pendingCommandCount: 0,
  status: 'good',
  rawStatus: 'Healthy',
};

afterEach(() => vi.unstubAllGlobals());

describe('GroupFormModal', () => {
  it('shows only 分组名称 in the main form, auto-generates ASCII ID, and does not send default_source_id', async () => {
    const fetchMock = vi.fn().mockResolvedValue(new Response(JSON.stringify({
      id: 'group-1', name: '一号机消防系统', revision: 1, status: 'Healthy',
    }), { status: 201, headers: { 'Content-Type': 'application/json' } }));
    vi.stubGlobal('fetch', fetchMock);
    const onSaved = vi.fn();

    render(
      <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } })}>
        <GroupFormModal open existingGroupIds={[]} onClose={() => undefined} onSaved={onSaved} />
      </QueryClientProvider>,
    );

    expect(screen.queryByText(/Source ID/)).not.toBeInTheDocument();
    const nameInput = screen.getByLabelText('分组名称');
    const user = userEvent.setup();
    await user.type(nameInput, '一号机消防系统');
    await user.click(screen.getByRole('button', { name: '保存' }));

    await waitFor(() => expect(fetchMock).toHaveBeenCalledOnce());
    const [url, init] = fetchMock.mock.calls[0] as [string, RequestInit];
    expect(url).toBe('/api/v1/groups');
    expect(JSON.parse(String(init.body))).toEqual({ id: 'group-1', name: '一号机消防系统' });
    expect(onSaved).toHaveBeenCalledWith('分组“一号机消防系统”已创建');
  });

  it('validates manually overridden Group ID inside 高级设置 with inline Chinese error', async () => {
    render(
      <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } })}>
        <GroupFormModal open existingGroupIds={[]} onClose={() => undefined} onSaved={() => undefined} />
      </QueryClientProvider>,
    );

    const user = userEvent.setup();
    await user.type(screen.getByLabelText('分组名称'), '消防');
    await user.click(screen.getByText('高级设置'));
    const idInput = screen.getByLabelText('分组标识 (ID)');
    await user.clear(idInput);
    await user.type(idInput, '非法中文ID');

    expect(screen.getByText(/仅支持英文字母、数字、点\(\.\)、下划线\(_\)和连字符\(-\)/)).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '保存' })).toBeDisabled();
  });

  it('falls back to auto-generated ID when manually edited ID is cleared', async () => {
    const fetchMock = vi.fn().mockResolvedValue(new Response(JSON.stringify({
      id: 'group-1', name: '消防', revision: 1, status: 'Healthy',
    }), { status: 201, headers: { 'Content-Type': 'application/json' } }));
    vi.stubGlobal('fetch', fetchMock);

    render(
      <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } })}>
        <GroupFormModal open existingGroupIds={[]} onClose={() => undefined} onSaved={() => undefined} />
      </QueryClientProvider>,
    );

    const user = userEvent.setup();
    await user.type(screen.getByLabelText('分组名称'), '消防');
    await user.click(screen.getByText('高级设置'));
    const idInput = screen.getByLabelText('分组标识 (ID)');
    await user.clear(idInput);
    await user.type(idInput, 'custom-id');
    await user.clear(idInput);

    const saveBtn = screen.getByRole('button', { name: '保存' });
    expect(saveBtn).toBeEnabled();
    await user.click(saveBtn);

    await waitFor(() => expect(fetchMock).toHaveBeenCalledOnce());
    expect(JSON.parse(String((fetchMock.mock.calls[0][1] as RequestInit).body))).toEqual({ id: 'group-1', name: '消防' });
  });

  it('freezes the initial revision captured on open and omits default_source_id on edit', async () => {
    const fetchMock = vi.fn().mockResolvedValue(new Response(JSON.stringify({
      id: 'fire', name: '一号机消防', default_source_id: 'rcd-1', revision: 5, status: 'Healthy',
    }), { status: 200, headers: { 'Content-Type': 'application/json' } }));
    vi.stubGlobal('fetch', fetchMock);
    const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
    const view = render(
      <QueryClientProvider client={client}>
        <GroupFormModal open group={group} onClose={() => undefined} onSaved={() => undefined} />
      </QueryClientProvider>,
    );

    view.rerender(
      <QueryClientProvider client={client}>
        <GroupFormModal open group={{ ...group, selectionRevision: 11 }} onClose={() => undefined} onSaved={() => undefined} />
      </QueryClientProvider>,
    );

    const user = userEvent.setup();
    await user.click(screen.getByRole('button', { name: '保存' }));

    await waitFor(() => expect(fetchMock).toHaveBeenCalledOnce());
    const [, init] = fetchMock.mock.calls[0] as [string, RequestInit];
    expect(init.headers).toMatchObject({ 'If-Match': '"4"' });
    expect(JSON.parse(String(init.body))).toEqual({ id: 'fire', name: '一号机消防' });
  });

  it('refreshes revision on 409 revision_conflict without discarding unsaved name edits', async () => {
    let groupFetchCount = 0;
    let putCount = 0;
    const fetchMock = vi.fn((url: string, init?: RequestInit) => {
      if (url === '/api/v1/groups') {
        groupFetchCount += 1;
        const rev = groupFetchCount === 1 ? 4 : 9;
        return Promise.resolve(new Response(JSON.stringify([
          { id: 'fire', name: '一号机消防', default_source_id: 'rcd-1', revision: rev, status: 'Healthy' },
        ]), { status: 200, headers: { 'Content-Type': 'application/json' } }));
      }
      if (url === '/api/v1/groups/fire' && init?.method === 'PUT') {
        putCount += 1;
        if (putCount === 1) {
          return Promise.resolve(new Response(JSON.stringify({ error: { code: 'revision_conflict', message: 'revision conflict' } }), { status: 409, headers: { 'Content-Type': 'application/json' } }));
        }
        return Promise.resolve(new Response(JSON.stringify({ id: 'fire', name: '二号机消防', default_source_id: 'rcd-1', revision: 10, status: 'Healthy' }), { status: 200, headers: { 'Content-Type': 'application/json' } }));
      }
      return Promise.resolve(new Response(JSON.stringify({}), { status: 200, headers: { 'Content-Type': 'application/json' } }));
    });
    vi.stubGlobal('fetch', fetchMock);

    const onClose = vi.fn();
    function Harness() {
      const groupsQuery = useGroups();
      const loaded = groupsQuery.data?.[0];
      if (!loaded) return null;
      return <GroupFormModal open group={loaded} onClose={onClose} onSaved={() => undefined} />;
    }

    const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
    render(
      <QueryClientProvider client={client}>
        <Harness />
      </QueryClientProvider>,
    );

    const user = userEvent.setup();
    const nameInput = await screen.findByLabelText('分组名称');
    await user.clear(nameInput);
    await user.type(nameInput, '二号机消防');
    await user.click(screen.getByRole('button', { name: '保存' }));

    expect(await screen.findByRole('alert')).toHaveTextContent('版本冲突');
    await user.click(screen.getByRole('button', { name: '刷新最新版本' }));

    await waitFor(() => expect(screen.queryByRole('alert')).not.toBeInTheDocument());
    expect(screen.getByLabelText('分组名称')).toHaveValue('二号机消防');

    await user.click(screen.getByRole('button', { name: '保存' }));
    await waitFor(() => expect(onClose).toHaveBeenCalledOnce());

    const putCalls = fetchMock.mock.calls.filter(([url, init]) => url === '/api/v1/groups/fire' && init?.method === 'PUT');
    expect(putCalls).toHaveLength(2);
    expect((putCalls[0][1] as RequestInit).headers).toMatchObject({ 'If-Match': '"4"' });
    expect((putCalls[1][1] as RequestInit).headers).toMatchObject({ 'If-Match': '"9"' });
  });
});
