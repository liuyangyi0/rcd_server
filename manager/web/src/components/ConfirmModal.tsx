import type { ReactNode } from 'react';
import { Modal } from './Modal';

export interface ConfirmModalProps {
  open: boolean;
  title: string;
  description: ReactNode;
  confirmLabel?: string;
  cancelLabel?: string;
  tone?: 'primary' | 'danger' | 'warning';
  busy?: boolean;
  onConfirm: () => void;
  onCancel: () => void;
}

export function ConfirmModal({
  open,
  title,
  description,
  confirmLabel = '确认',
  cancelLabel = '取消',
  tone = 'primary',
  busy = false,
  onConfirm,
  onCancel,
}: ConfirmModalProps) {
  const confirmButtonClass = tone === 'danger'
    ? 'button-danger'
    : tone === 'warning'
      ? 'button-warning'
      : 'button-primary';
  const modalTone = tone === 'danger' ? 'danger' : tone === 'warning' ? 'warning' : 'default';

  return (
    <Modal
      open={open}
      title={title}
      width="small"
      tone={modalTone}
      onClose={() => {
        if (!busy) onCancel();
      }}
      footer={(
        <>
          <button className="button button-secondary" type="button" disabled={busy} onClick={onCancel}>
            {cancelLabel}
          </button>
          <button className={`button ${confirmButtonClass}`} type="button" disabled={busy} onClick={onConfirm}>
            {confirmLabel}
          </button>
        </>
      )}
    >
      <div className={`confirm-modal-body confirm-tone-${tone}`}>
        <div className="confirm-modal-description">{description}</div>
      </div>
    </Modal>
  );
}
