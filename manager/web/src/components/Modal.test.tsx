import { useState } from 'react';
import { render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { describe, expect, it, vi } from 'vitest';
import { Modal } from './Modal';

describe('Modal focus management', () => {
  it('does not steal focus from inputs when parent re-renders with a new inline onClose', async () => {
    const firstClose = vi.fn();
    const secondClose = vi.fn();
    const view = render(
      <Modal open title="编辑配置" onClose={firstClose}>
        <label>
          服务地址
          <input aria-label="服务地址" />
        </label>
      </Modal>,
    );

    await new Promise((resolve) => window.requestAnimationFrame(resolve));
    const input = screen.getByLabelText('服务地址');
    input.focus();
    expect(document.activeElement).toBe(input);

    view.rerender(
      <Modal open title="编辑配置" onClose={secondClose}>
        <label>
          服务地址
          <input aria-label="服务地址" />
        </label>
      </Modal>,
    );
    await new Promise((resolve) => window.requestAnimationFrame(resolve));
    expect(document.activeElement).toBe(input);

    const user = userEvent.setup();
    await user.keyboard('{Escape}');
    expect(firstClose).not.toHaveBeenCalled();
    expect(secondClose).toHaveBeenCalledOnce();
  });

  it('closes only the top-most Modal when multiple Modals are open', async () => {
    const closeBottom = vi.fn();
    const closeTop = vi.fn();

    function StackedHarness() {
      const [topOpen, setTopOpen] = useState(true);
      return (
        <>
          <Modal open title="底层弹窗" onClose={closeBottom}><p>bottom</p></Modal>
          <Modal open={topOpen} title="顶层弹窗" onClose={() => { closeTop(); setTopOpen(false); }}><p>top</p></Modal>
        </>
      );
    }

    render(<StackedHarness />);
    const user = userEvent.setup();

    await user.keyboard('{Escape}');
    expect(closeTop).toHaveBeenCalledOnce();
    expect(closeBottom).not.toHaveBeenCalled();

    await user.keyboard('{Escape}');
    expect(closeBottom).toHaveBeenCalledOnce();
  });

  it('traps Shift+Tab from the dialog container and skips controls inside disabled fieldsets', async () => {
    render(
      <>
        <button type="button">页面背景按钮</button>
        <Modal
          open
          title="焦点陷阱测试"
          onClose={() => undefined}
          footer={<button type="button">确定按钮</button>}
        >
          <a href="#help">帮助链接</a>
          <fieldset disabled>
            <input aria-label="禁用字段集输入框" />
            <button type="button">禁用字段集按钮</button>
          </fieldset>
          <textarea aria-label="备注" />
        </Modal>
      </>,
    );

    await new Promise((resolve) => window.requestAnimationFrame(resolve));
    const dialog = screen.getByRole('dialog');
    const closeButton = screen.getByRole('button', { name: '关闭弹窗' });
    const confirmButton = screen.getByRole('button', { name: '确定按钮' });
    const textarea = screen.getByLabelText('备注');
    const helpLink = screen.getByRole('link', { name: '帮助链接' });

    expect(document.activeElement).toBe(dialog);
    const user = userEvent.setup();
    await user.tab({ shift: true });
    expect(document.activeElement).toBe(confirmButton);

    await user.tab();
    expect(document.activeElement).toBe(closeButton);

    await user.tab();
    expect(document.activeElement).toBe(helpLink);
    await user.tab();
    expect(document.activeElement).toBe(textarea);
  });

  it('includes summary as focus trap boundary and skips controls inside collapsed details', async () => {
    render(
      <Modal open title="折叠面板测试" onClose={() => undefined}>
        <details>
          <summary>高级选项</summary>
          <input aria-label="隐藏输入框" />
          <details>
            <summary>嵌套选项</summary>
          </details>
        </details>
      </Modal>,
    );

    await new Promise((resolve) => window.requestAnimationFrame(resolve));
    const closeButton = screen.getByRole('button', { name: '关闭弹窗' });
    const summary = screen.getByText('高级选项');
    const hiddenInput = screen.getByLabelText('隐藏输入框');

    const user = userEvent.setup();
    // Shift+Tab from dialog/first wraps to direct summary, NOT the hidden input inside collapsed details
    await user.tab({ shift: true });
    expect(document.activeElement).toBe(summary);
    expect(document.activeElement).not.toBe(hiddenInput);

    // Tab from summary wraps back to closeButton when details is collapsed
    await user.tab();
    expect(document.activeElement).toBe(closeButton);

    // Once details is expanded, Shift+Tab from closeButton reaches the nested summary inside it
    const nestedSummary = screen.getByText('嵌套选项');
    summary.closest('details')!.setAttribute('open', '');
    await user.tab({ shift: true });
    expect(document.activeElement).toBe(nestedSummary);
  });
});
