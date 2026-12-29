import { useEffect, useId, useRef, useSyncExternalStore, type ReactNode } from 'react';
import { X } from 'lucide-react';
import { hasDialogOverlay, isTopOverlay, popOverlay, pushOverlay, subscribeOverlayStack, type DrawerKind } from './overlayStack';

export function Drawer({ open, title, onClose, children, className = '' }: { open: boolean; title: string; onClose: () => void; children: ReactNode; className?: string }) {
  const titleId = useId();
  const asideRef = useRef<HTMLElement>(null);
  // A ref keeps the overlay registration stable when callers pass a new onClose each render.
  const closeRef = useRef(onClose);
  closeRef.current = onClose;
  const dialogOnTop = useSyncExternalStore(subscribeOverlayStack, hasDialogOverlay, () => false);
  const exposeDialogRole = open && !dialogOnTop;
  const drawerKind: DrawerKind = /\boperations-drawer\b/.test(className)
    ? 'operations'
    : /\btopology-drawer\b/.test(className)
      ? 'topology'
      : 'detail';

  useEffect(() => {
    if (!open) return;
    const previous = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    const token = pushOverlay('drawer', drawerKind);
    const listener = (event: KeyboardEvent) => {
      if (event.key === 'Escape' && isTopOverlay(token)) closeRef.current();
    };
    document.addEventListener('keydown', listener);

    const panel = asideRef.current;
    if (panel && !hasDialogOverlay() && !panel.contains(document.activeElement)) {
      panel.focus({ preventScroll: true });
    }

    return () => {
      document.removeEventListener('keydown', listener);
      popOverlay(token);
      if (
        previous
        && previous !== document.body
        && previous.isConnected
        && !hasDialogOverlay()
        && (!document.activeElement || document.activeElement === document.body || asideRef.current?.contains(document.activeElement))
      ) {
        previous.focus();
      }
    };
  }, [open, drawerKind]);

  return (
    <aside
      ref={asideRef}
      className={`detail-drawer${open ? ' is-open' : ''}${className ? ` ${className}` : ''}`}
      role={exposeDialogRole ? 'dialog' : undefined}
      aria-modal={exposeDialogRole ? true : undefined}
      aria-label={exposeDialogRole ? title : undefined}
      aria-labelledby={titleId}
      aria-hidden={!open}
      tabIndex={open ? -1 : undefined}
    >
      <div className="drawer-header">
        <h2 id={titleId}>{title}</h2>
        <button className="icon-button" type="button" onClick={onClose} aria-label="关闭详情">
          <X aria-hidden="true" size={19} />
        </button>
      </div>
      <div className="drawer-body">{children}</div>
    </aside>
  );
}
