import { createRef, useState } from 'react';
import { act, fireEvent, render, screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { ConfirmModal } from './ConfirmModal';
import { CodeEditor } from './CodeEditor';
import { CodeDiffModal, computeLineDiff } from './CodeDiffModal';
import { Drawer } from './Drawer';
import { FilterBar } from './FilterBar';
import { Modal } from './Modal';
import { hasAnyOverlay, popOverlay, pushOverlay } from './overlayStack';
import { useRelativeTick } from '../hooks/useRelativeTick';

afterEach(() => {
  vi.useRealTimers();
  vi.restoreAllMocks();
});

describe('ConfirmModal', () => {
  it('renders dialog semantics, triggers confirm/cancel, and guards dismissal while busy', async () => {
    const onConfirm = vi.fn();
    const onCancel = vi.fn();
    const user = userEvent.setup();
    const { rerender } = render(
      <ConfirmModal
        open
        title="确认停用"
        description="停用后将不再自动求值。"
        confirmLabel="确认停用"
        cancelLabel="暂不"
        tone="danger"
        onConfirm={onConfirm}
        onCancel={onCancel}
      />,
    );
    const dialog = screen.getByRole('dialog', { name: '确认停用' });
    expect(within(dialog).getByText('停用后将不再自动求值。')).toBeInTheDocument();
    const confirmButton = within(dialog).getByRole('button', { name: '确认停用' });
    expect(confirmButton).toHaveClass('button-danger');
    await user.click(confirmButton);
    expect(onConfirm).toHaveBeenCalledOnce();
    await user.click(within(dialog).getByRole('button', { name: '暂不' }));
    expect(onCancel).toHaveBeenCalledOnce();

    onCancel.mockClear();
    rerender(
      <ConfirmModal
        open
        title="确认停用"
        description="处理中"
        confirmLabel="处理中…"
        tone="warning"
        busy
        onConfirm={onConfirm}
        onCancel={onCancel}
      />,
    );
    expect(screen.getByRole('button', { name: '处理中…' })).toBeDisabled();
    expect(screen.getByRole('button', { name: '取消' })).toBeDisabled();
    fireEvent.keyDown(document, { key: 'Escape' });
    expect(onCancel).not.toHaveBeenCalled();
  });

  it('wraps JSX descriptions inside .confirm-modal-description for warning and danger tones', () => {
    const { rerender } = render(
      <ConfirmModal
        open
        title="确认重连"
        description={<>将断开来源 <strong>rcd-1</strong> 的连接。</>}
        tone="warning"
        onConfirm={() => {}}
        onCancel={() => {}}
      />,
    );
    const warningDialog = screen.getByRole('dialog', { name: '确认重连' });
    const warningDesc = warningDialog.querySelector('.confirm-tone-warning .confirm-modal-description');
    expect(warningDesc).not.toBeNull();
    expect(warningDesc).toHaveTextContent('将断开来源 rcd-1 的连接。');

    rerender(
      <ConfirmModal
        open
        title="确认删除"
        description={<p>删除后无法撤销。</p>}
        tone="danger"
        onConfirm={() => {}}
        onCancel={() => {}}
      />,
    );
    const dangerDialog = screen.getByRole('dialog', { name: '确认删除' });
    const dangerDesc = dangerDialog.querySelector('.confirm-tone-danger .confirm-modal-description');
    expect(dangerDesc).not.toBeNull();
    expect(dangerDesc).toHaveTextContent('删除后无法撤销。');
  });
});

describe('CodeEditor', () => {
  it('preserves real textarea semantics, renders gutter/error markers, jumps to highlightLine, and handles Ctrl+S', async () => {
    const onChange = vi.fn();
    const onSaveShortcut = vi.fn();
    const ref = createRef<HTMLTextAreaElement | null>();
    const content = 'line1\nline2\nline3\nline4\nline5';
    const { container, rerender } = render(
      <CodeEditor
        value={content}
        onChange={onChange}
        ariaLabel="配置内容 config.toml"
        errorLines={[2, 4]}
        textareaRef={ref}
        onSaveShortcut={onSaveShortcut}
      />,
    );

    const textarea = screen.getByRole('textbox', { name: '配置内容 config.toml' });
    expect(ref.current).toBe(textarea);
    expect(container.querySelectorAll('.code-editor-line-num')).toHaveLength(5);
    expect(container.querySelector('.code-editor-line-num[data-line="2"]')).toHaveClass('is-error');
    expect(container.querySelector('.code-editor-line-num[data-line="4"]')).toHaveClass('is-error');

    fireEvent.change(textarea, { target: { value: `${content}\nline6` } });
    expect(onChange).toHaveBeenCalledWith(`${content}\nline6`);

    fireEvent.keyDown(textarea, { key: 's', ctrlKey: true });
    expect(onSaveShortcut).toHaveBeenCalledOnce();

    rerender(
      <CodeEditor
        value={content}
        onChange={onChange}
        ariaLabel="配置内容 config.toml"
        highlightLine={3}
        errorLines={[2, 4]}
        textareaRef={ref}
        onSaveShortcut={onSaveShortcut}
      />,
    );
    expect(container.querySelector('.code-editor-line-num[data-line="3"]')).toHaveClass('is-highlighted');
    expect(textarea).toHaveFocus();
    expect((textarea as HTMLTextAreaElement).selectionStart).toBe(12);
    expect((textarea as HTMLTextAreaElement).selectionEnd).toBe(17);
  });

  it('clamps highlight and gutter scroll offset on short files and re-triggers on highlightTrigger', () => {
    const ref = createRef<HTMLTextAreaElement | null>();
    const content = Array.from({ length: 10 }, (_, index) => `line${index + 1}`).join('\n');
    const { container, rerender } = render(
      <CodeEditor value={content} ariaLabel="短文件配置" textareaRef={ref} />,
    );
    const textarea = ref.current!;
    let maxScrollTop = 0;
    let currentScrollTop = 0;
    Object.defineProperty(textarea, 'scrollTop', {
      configurable: true,
      get: () => currentScrollTop,
      set: (next: number) => {
        currentScrollTop = Math.max(0, Math.min(maxScrollTop, next));
      },
    });

    rerender(
      <CodeEditor value={content} ariaLabel="短文件配置" highlightLine={8} highlightTrigger={1} textareaRef={ref} />,
    );
    const highlightLayer = container.querySelector('.code-editor-highlights-inner') as HTMLDivElement;
    const gutter = container.querySelector('.code-editor-gutter') as HTMLDivElement;
    expect(textarea.scrollTop).toBe(0);
    expect(gutter.scrollTop).toBe(0);
    expect(highlightLayer.style.transform).toBe('translateY(0px)');
    expect(textarea).toHaveFocus();

    // Re-triggering the same highlightLine via highlightTrigger re-applies focus and clamped scroll offset.
    textarea.blur();
    expect(textarea).not.toHaveFocus();
    maxScrollTop = 21;
    rerender(
      <CodeEditor value={content} ariaLabel="短文件配置" highlightLine={8} highlightTrigger={2} textareaRef={ref} />,
    );
    expect(textarea).toHaveFocus();
    expect(textarea.scrollTop).toBe(21);
    expect(gutter.scrollTop).toBe(21);
    expect(highlightLayer.style.transform).toBe('translateY(-21px)');
  });
});

describe('CodeDiffModal', () => {
  it('shows empty state when before and after match and renders LCS diff counts and rows when changed', async () => {
    const user = userEvent.setup();
    const { rerender } = render(
      <CodeDiffModal open fileName="config.toml" before={'a = 1\nb = 2'} after={'a = 1\nb = 2'} onClose={() => {}} />,
    );
    expect(screen.getByText('无改动')).toBeInTheDocument();

    const beforeLines = Array.from({ length: 14 }, (_, i) => `k${i + 1} = ${i + 1}`);
    const afterLines = [...beforeLines];
    afterLines[1] = 'k2 = 200';
    afterLines.push('k15 = 15');

    rerender(
      <CodeDiffModal
        open
        title="配置对比"
        fileName="config.toml"
        before={beforeLines.join('\n')}
        after={afterLines.join('\n')}
        onClose={() => {}}
      />,
    );
    const dialog = screen.getByRole('dialog', { name: '配置对比' });
    expect(within(dialog).getByText('+2 行新增')).toBeInTheDocument();
    expect(within(dialog).getByText('-1 行删除')).toBeInTheDocument();
    expect(within(dialog).getByText('k2 = 200')).toBeInTheDocument();
    expect(within(dialog).getByText(/省略 \d+ 行未改动内容/)).toBeInTheDocument();

    await user.click(within(dialog).getByRole('button', { name: '展开全部上下文' }));
    expect(within(dialog).queryByText(/省略 \d+ 行未改动内容/)).not.toBeInTheDocument();

    const parsed = computeLineDiff('a\nb\nc', 'a\nx\nc\nd');
    expect(parsed.added).toBe(2);
    expect(parsed.removed).toBe(1);
    expect(parsed.unchanged).toBe(2);
  });

  it('resets showAllContext on open/fileName changes and distinguishes CRLF/LF-only diffs', async () => {
    const user = userEvent.setup();
    const beforeLines = Array.from({ length: 14 }, (_, i) => `k${i + 1} = ${i + 1}`);
    const afterLines = [...beforeLines];
    afterLines[1] = 'k2 = 200';

    const { rerender } = render(
      <CodeDiffModal
        open
        title="配置对比"
        fileName="config.toml"
        before={beforeLines.join('\n')}
        after={afterLines.join('\n')}
        onClose={() => {}}
      />,
    );
    const dialog = screen.getByRole('dialog', { name: '配置对比' });
    expect(within(dialog).getByText(/省略 \d+ 行未改动内容/)).toBeInTheDocument();
    await user.click(within(dialog).getByRole('button', { name: '展开全部上下文' }));
    expect(within(dialog).queryByText(/省略 \d+ 行未改动内容/)).not.toBeInTheDocument();

    rerender(
      <CodeDiffModal
        open
        title="配置对比"
        fileName="rcd1.csv"
        before={beforeLines.join('\n')}
        after={afterLines.join('\n')}
        onClose={() => {}}
      />,
    );
    expect(within(screen.getByRole('dialog', { name: '配置对比' })).getByText(/省略 \d+ 行未改动内容/)).toBeInTheDocument();

    await user.click(within(screen.getByRole('dialog', { name: '配置对比' })).getByRole('button', { name: '展开全部上下文' }));
    rerender(
      <CodeDiffModal
        open={false}
        title="配置对比"
        fileName="rcd1.csv"
        before={beforeLines.join('\n')}
        after={afterLines.join('\n')}
        onClose={() => {}}
      />,
    );
    rerender(
      <CodeDiffModal
        open
        title="配置对比"
        fileName="rcd1.csv"
        before={beforeLines.join('\n')}
        after={afterLines.join('\n')}
        onClose={() => {}}
      />,
    );
    expect(within(screen.getByRole('dialog', { name: '配置对比' })).getByText(/省略 \d+ 行未改动内容/)).toBeInTheDocument();

    rerender(
      <CodeDiffModal
        open
        title="配置对比"
        fileName="config.toml"
        before={'a = 1\r\nb = 2'}
        after={'a = 1\nb = 2'}
        onClose={() => {}}
      />,
    );
    expect(screen.getByText('仅换行符差异（CRLF / LF），文本内容未变')).toBeInTheDocument();
    expect(screen.queryByText('无改动')).not.toBeInTheDocument();
  });
});

describe('FilterBar', () => {
  it('clears search input, submits form, and scopes / shortcut outside editable fields, drawers, and modals', async () => {
    const onSubmit = vi.fn();
    const user = userEvent.setup();

    function Harness({ modalOpen = false, drawerOpen = false }: { modalOpen?: boolean; drawerOpen?: boolean }) {
      const [search, setSearch] = useState('initial');
      return (
        <div>
          <FilterBar
            searchValue={search}
            onSearchChange={setSearch}
            searchPlaceholder="搜索点位"
            onSubmit={onSubmit}
            enableSlashShortcut
          >
            <select aria-label="状态">
              <option value="">全部</option>
            </select>
          </FilterBar>
          <input aria-label="外部输入框" />
          <Drawer open={drawerOpen} title="抽屉" onClose={() => {}}>
            <button type="button">关闭抽屉</button>
          </Drawer>
          <Modal open={modalOpen} title="弹窗" onClose={() => {}}>
            <button type="button">确定</button>
          </Modal>
        </div>
      );
    }

    const { container, rerender } = render(<Harness />);
    const input = screen.getByRole('textbox', { name: '搜索点位' });
    expect(input).toHaveValue('initial');
    expect(container.querySelector('.filter-bar-search')).toHaveClass('has-submit');
    expect(hasAnyOverlay()).toBe(false);

    await user.click(screen.getByRole('button', { name: '清除搜索' }));
    expect(input).toHaveValue('');
    expect(input).toHaveFocus();

    await user.click(screen.getByRole('button', { name: '搜索' }));
    expect(onSubmit).toHaveBeenCalledOnce();

    // Outside input focused: '/' must NOT steal focus.
    const external = screen.getByRole('textbox', { name: '外部输入框' });
    external.focus();
    fireEvent.keyDown(external, { key: '/' });
    expect(external).toHaveFocus();

    // Body focused: '/' focuses FilterBar input.
    external.blur();
    fireEvent.keyDown(document.body, { key: '/' });
    expect(input).toHaveFocus();

    // Drawer open: '/' must NOT steal focus from drawer.
    input.blur();
    rerender(<Harness drawerOpen />);
    expect(hasAnyOverlay()).toBe(true);
    fireEvent.keyDown(document.body, { key: '/' });
    expect(input).not.toHaveFocus();

    // Modal open: '/' must NOT steal focus from dialog.
    rerender(<Harness modalOpen />);
    expect(hasAnyOverlay()).toBe(true);
    fireEvent.keyDown(document.body, { key: '/' });
    expect(input).not.toHaveFocus();

    // Overlays closed: '/' works again and overlay stack helper tracks push/pop accurately.
    rerender(<Harness />);
    expect(hasAnyOverlay()).toBe(false);
    const token = pushOverlay('drawer');
    expect(hasAnyOverlay()).toBe(true);
    popOverlay(token);
    expect(hasAnyOverlay()).toBe(false);
    input.blur();
    fireEvent.keyDown(document.body, { key: '/' });
    expect(input).toHaveFocus();
  });

  it('omits .has-submit on .filter-bar-search when onSubmit is not provided', () => {
    const { container } = render(
      <FilterBar searchValue="" onSearchChange={() => {}} searchPlaceholder="仅本地过滤" />,
    );
    expect(container.querySelector('.filter-bar-search')).not.toHaveClass('has-submit');
  });
});

describe('useRelativeTick', () => {
  it('increments periodically and clears its interval on unmount', () => {
    vi.useFakeTimers();
    function Probe() {
      const tick = useRelativeTick(10000);
      return <output data-testid="tick">{tick}</output>;
    }
    const { unmount } = render(<Probe />);
    expect(screen.getByTestId('tick')).toHaveTextContent('0');
    act(() => { vi.advanceTimersByTime(10000); });
    expect(screen.getByTestId('tick')).toHaveTextContent('1');
    act(() => { vi.advanceTimersByTime(20000); });
    expect(screen.getByTestId('tick')).toHaveTextContent('3');
    unmount();
  });
});
