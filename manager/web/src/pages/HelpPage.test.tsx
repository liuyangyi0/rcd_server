import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter, useNavigate } from 'react-router-dom';
import { afterEach, expect, it, vi } from 'vitest';
import HelpPage from './HelpPage';
import { Drawer } from '../components/Drawer';
import { Modal } from '../components/Modal';
import { atomicExample } from '../features/help/content';

afterEach(() => { vi.restoreAllMocks(); vi.unstubAllGlobals(); });

function Back() { const navigate = useNavigate(); return <button onClick={() => navigate(-1)}>返回上一篇</button>; }
function setup(entry = '/help') {
  const user = userEvent.setup();
  render(<MemoryRouter initialEntries={[entry]}><HelpPage /><Back /></MemoryRouter>);
  return user;
}

it('shows relationship and maintenance documentation without an API request or execution button', () => {
  const fetch = vi.spyOn(globalThis, 'fetch');
  setup('/help?topic=relationships');
  expect(screen.getByRole('figure', { name: /软件关系图/ })).toBeInTheDocument();
  expect(within(screen.getByRole('navigation', { name: '帮助主题' })).getByRole('link', { name: '软件维护、升级与恢复' })).toHaveAttribute('href', '/help?topic=platform');
  expect(screen.getByText(/每个 Agent 只守护一个固定进程/)).toBeInTheDocument();
  expect(screen.getByText(/通信程序须使用独立 Agent/)).toBeInTheDocument();
  expect(screen.queryByRole('button', { name: /确认升级|启动程序|发送命令|保存到下级/ })).not.toBeInTheDocument();
  expect(fetch).not.toHaveBeenCalled();
});

it('filters all topics, clears empty results and supports browser history and keyboard navigation', async () => {
  const user = setup();
  const input = screen.getByRole('searchbox', { name: '搜索说明、节点或参数' });
  await user.type(input, '上传 软件包');
  await user.selectOptions(screen.getByRole('combobox', { name: '主题分类' }), '软件维护升级');
  expect(screen.getByRole('heading', { name: '找到 2 个主题' })).toBeInTheDocument();
  await user.click(within(screen.getByRole('region', { name: '找到 2 个主题' })).getByRole('link', { name: /软件维护、升级与恢复/ }));
  expect(screen.getByRole('heading', { name: '软件维护、升级与恢复', level: 2 })).toHaveFocus();
  await user.click(screen.getByRole('button', { name: '返回上一篇' }));
  expect(screen.getByRole('heading', { name: '找到 2 个主题' })).toBeInTheDocument();
  await user.clear(input);
  await user.type(input, '不存在的帮助123');
  expect(screen.getByRole('heading', { name: '找到 0 个主题' })).toBeInTheDocument();
  await user.click(screen.getByRole('button', { name: '清除筛选' }));
  const link = screen.getByRole('link', { name: '下发命令、队列与结果' });
  link.focus(); await user.keyboard('{Enter}');
  expect(screen.getByRole('heading', { name: '下发命令、队列与结果', level: 2 })).toHaveFocus();
}, 15_000);

it('copies the exact NodeId and complete atomic JSON, rather than rendered labels', async () => {
  const user = setup('/help?topic=communication');
  const write = vi.spyOn(navigator.clipboard, 'writeText');
  const code = screen.getByText('ns=2;s=DATA_Buildings_91UBH_Fire', { selector: 'code' });
  await user.click(within(code.parentElement!).getByRole('button', { name: '复制节点' }));
  expect(write).toHaveBeenLastCalledWith('ns=2;s=DATA_Buildings_91UBH_Fire');
  expect(await within(code.parentElement!).findByText('已复制')).toBeInTheDocument();
  const codeExtra = screen.getByText('ns=2;s=DATA_Buildings_91UBH_Fire_01', { selector: 'code' });
  await user.click(within(codeExtra.parentElement!).getByRole('button', { name: '复制节点' }));
  expect(write).toHaveBeenLastCalledWith('ns=2;s=DATA_Buildings_91UBH_Fire_01');
  expect(await within(codeExtra.parentElement!).findByText('已复制')).toBeInTheDocument();
  const atomicHeader = screen.getByText('完整 74 项 JSON 格式示例', { selector: 'h4' }).parentElement!;
  const atomicButton = within(atomicHeader).getByRole('button', { name: '复制完整 74 项 JSON 格式示例' });
  await user.click(atomicButton);
  expect(write).toHaveBeenLastCalledWith(atomicExample);
  expect(await within(atomicButton).findByText('已复制')).toBeInTheDocument();
  const fields = JSON.parse(write.mock.calls[write.mock.calls.length - 1]![0]).fields;
  expect(fields).toHaveProperty('DATA.Buildings.1JMF34.Fire', 10);
  expect(fields).toHaveProperty('DATA.Buildings.1JMF34.Fire_01', 2231371264);
}, 15_000);

it('keeps a selectable manual copy field when the browser denies both copy APIs', async () => {
  const user = setup('/help?topic=connect');
  vi.spyOn(navigator.clipboard, 'writeText').mockRejectedValue(new Error('denied'));
  Object.defineProperty(document, 'execCommand', { configurable: true, value: vi.fn(() => false) });
  const row = screen.getByText('ns=2;s=DATA_Buildings_91UBH_Fire', { selector: 'code' }).parentElement!;
  await user.click(within(row).getByRole('button', { name: '复制节点' }));
  await waitFor(() => expect(within(row).getByRole('textbox', { name: '手动复制：复制节点' })).toHaveValue('ns=2;s=DATA_Buildings_91UBH_Fire'));
  expect(document.querySelectorAll('textarea')).toHaveLength(0);
  Reflect.deleteProperty(document, 'execCommand');
});

it('handles stale topic links without silently showing the wrong article', () => {
  setup('/help?topic=removed');
  expect(screen.getByRole('heading', { name: '未找到这个帮助主题' })).toBeInTheDocument();
  expect(screen.getByRole('link', { name: '返回快速上手' })).toHaveAttribute('href', '/help');
  fireEvent.change(screen.getByRole('searchbox'), { target: { value: '<img src=x onerror=alert(1)>' } });
  expect(screen.getByRole('heading', { name: '找到 0 个主题' })).toBeInTheDocument();
});

it('starts with practical tasks and supports printing without calling a business API', async () => {
  const user = setup();
  const print = vi.spyOn(window, 'print').mockImplementation(() => undefined);
  const fetch = vi.spyOn(globalThis, 'fetch');
  expect(screen.getByRole('heading', { name: '快速上手：先找到正确入口', level: 2 })).toBeInTheDocument();
  expect(within(screen.getByRole('navigation', { name: '常用任务' })).getAllByRole('link')).toHaveLength(6);
  await user.click(screen.getByRole('button', { name: '打印本篇' }));
  expect(print).toHaveBeenCalledOnce();
  expect(fetch).not.toHaveBeenCalled();
});

it('opens and copies a section deep link while preserving the HashRouter route', async () => {
  const scroll = vi.fn();
  Object.defineProperty(HTMLElement.prototype, 'scrollIntoView', { configurable: true, value: scroll });
  try {
    const user = setup('/help?topic=acquisition&section=1');
    const heading = screen.getByRole('heading', { name: '采集程序常用参数', level: 3 });
    expect(heading).toHaveFocus();
    const write = vi.spyOn(navigator.clipboard, 'writeText');
    await user.click(screen.getByRole('button', { name: '复制采集程序常用参数链接' }));
    expect(write.mock.calls[write.mock.calls.length - 1]?.[0]).toMatch(/#\/help\?topic=acquisition&section=1$/);
    expect(scroll).toHaveBeenCalled();
  } finally { Reflect.deleteProperty(HTMLElement.prototype, 'scrollIntoView'); }
});

it('reports a stale section but retains the selected article', () => {
  setup('/help?topic=state-inputs&section=999');
  expect(screen.getByRole('heading', { name: '状态输入：选站、计算与同名OPC点', level: 2 })).toBeInTheDocument();
  expect(screen.getByText(/章节链接不存在/)).toBeInTheDocument();
});

it('uses in-document buttons for the table of contents without corrupting the app hash route', async () => {
  const user = setup('/help?topic=configuration');
  const scroll = vi.fn();
  Object.defineProperty(HTMLElement.prototype, 'scrollIntoView', { configurable: true, value: scroll });
  try {
    await user.click(within(screen.getByRole('navigation', { name: '本篇目录' })).getByRole('button', { name: '通过网页修改下级配置' }));
    expect(scroll).toHaveBeenCalledWith({ behavior: 'auto', block: 'start' });
    expect(screen.getByRole('heading', { name: '通过网页修改下级配置', level: 3 })).toHaveFocus();
  } finally { Reflect.deleteProperty(HTMLElement.prototype, 'scrollIntoView'); }
});

it('supports inline search clearing, Escape reset and slash focus shortcut', async () => {
  const user = setup('/help?topic=system-settings');
  const input = screen.getByRole('searchbox', { name: '搜索说明、节点或参数' });
  expect(screen.queryByRole('button', { name: '清空搜索词' })).not.toBeInTheDocument();

  await user.keyboard('/');
  expect(input).toHaveFocus();
  expect(input).toHaveValue('');

  await user.type(input, '运行与会话');
  expect(screen.getByRole('heading', { name: /找到 [1-9]\d* 个主题/ })).toBeInTheDocument();
  const clearQuery = screen.getByRole('button', { name: '清空搜索词' });
  await user.click(clearQuery);
  expect(input).toHaveValue('');
  expect(input).toHaveFocus();
  expect(screen.getByRole('heading', { name: '系统维护、台账与配置备份', level: 2 })).toBeInTheDocument();

  await user.type(input, '大屏监视');
  expect(screen.getByRole('button', { name: '清空搜索词' })).toBeInTheDocument();
  await user.keyboard('{Escape}');
  expect(input).toHaveValue('');
  expect(screen.queryByRole('button', { name: '清空搜索词' })).not.toBeInTheDocument();
});

it('does not steal focus with slash shortcut while a modal or drawer is open or an input is active', () => {
  const { rerender } = render(
    <MemoryRouter initialEntries={['/help?topic=system-settings']}>
      <HelpPage />
      <input aria-label="外部输入" />
      <Modal open title="确认弹窗" onClose={() => {}}>
        <button type="button">确定</button>
      </Modal>
    </MemoryRouter>,
  );
  const searchInput = screen.getByRole('searchbox', { name: '搜索说明、节点或参数' });
  fireEvent.keyDown(document.body, { key: '/' });
  expect(searchInput).not.toHaveFocus();

  rerender(
    <MemoryRouter initialEntries={['/help?topic=system-settings']}>
      <HelpPage />
      <input aria-label="外部输入" />
      <Drawer open title="详情抽屉" onClose={() => {}}>
        <button type="button">关闭</button>
      </Drawer>
    </MemoryRouter>,
  );
  fireEvent.keyDown(document.body, { key: '/' });
  expect(searchInput).not.toHaveFocus();

  rerender(
    <MemoryRouter initialEntries={['/help?topic=system-settings']}>
      <HelpPage />
      <input aria-label="外部输入" />
    </MemoryRouter>,
  );
  const external = screen.getByRole('textbox', { name: '外部输入' });
  external.focus();
  fireEvent.keyDown(document.body, { key: '/' });
  expect(external).toHaveFocus();
  expect(searchInput).not.toHaveFocus();

  external.blur();
  const prevented = new KeyboardEvent('keydown', { key: '/', bubbles: true, cancelable: true });
  prevented.preventDefault();
  window.dispatchEvent(prevented);
  expect(searchInput).not.toHaveFocus();

  fireEvent.keyDown(document.body, { key: '/' });
  expect(searchInput).toHaveFocus();
});

it('toggles body.is-help-page class on mount and unmount for legacy print compatibility', () => {
  expect(document.body).not.toHaveClass('is-help-page');
  const { unmount } = render(
    <MemoryRouter initialEntries={['/help']}>
      <HelpPage />
    </MemoryRouter>,
  );
  expect(document.body).toHaveClass('is-help-page');
  unmount();
  expect(document.body).not.toHaveClass('is-help-page');
});

it('applies dense 2-column matrix only to long node lists (>=10) and grades write-access pills', () => {
  const { container, unmount } = render(
    <MemoryRouter initialEntries={['/help?topic=communication']}>
      <HelpPage />
    </MemoryRouter>,
  );
  expect(container.querySelectorAll('.help-nodes.help-nodes-dense').length).toBeGreaterThanOrEqual(2);
  const fireNode = screen.getByText('ns=2;s=DATA_Buildings_91UBH_Fire', { selector: 'code' }).closest('.help-node')!;
  expect(fireNode.querySelector('.help-node-meta .pill-neutral')).toHaveClass('mono');
  unmount();

  const { container: selectionContainer, unmount: unmountSelection } = render(
    <MemoryRouter initialEntries={['/help?topic=selection']}>
      <HelpPage />
    </MemoryRouter>,
  );
  const defaultSourceNode = screen.getByText('ns=3;s=Groups/<组ID>/DefaultSourceId', { selector: 'code' }).closest('.help-node')!;
  expect(defaultSourceNode.querySelector('.help-node-meta .pill-warning')).toHaveTextContent('全局读写');
  expect(selectionContainer.querySelector('.help-nodes.help-nodes-dense')).toBeNull();
  unmountSelection();

  const { container: redundancyContainer } = render(
    <MemoryRouter initialEntries={['/help?topic=redundancy']}>
      <HelpPage />
    </MemoryRouter>,
  );
  expect(redundancyContainer.querySelector('.help-nodes.help-nodes-dense')).toBeNull();
  const autoNode = screen.getByText('ns=3;s=Groups/<组ID>/AutomaticSelection', { selector: 'code' }).closest('.help-node')!;
  expect(autoNode.querySelector('.help-node-meta .pill-blue')).toHaveTextContent('本Session读写');
});
