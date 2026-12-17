import { Modal } from '../../components/Modal';
import { InlineNotice } from '../../components/InlineNotice';

const DEFAULT_DELETE_NOTICE = '若目标仍是分组默认源、被在线上位机选中或存在等待回执的控制命令，服务会拒绝删除。';

interface DeleteConfirmModalProps {
  open: boolean;
  title: string;
  subject: string;
  notice?: string;
  confirmLabel?: string;
  pending: boolean;
  error?: string;
  onClose: () => void;
  onConfirm: () => void;
}

export function DeleteConfirmModal({
  open,
  title,
  subject,
  notice,
  confirmLabel = '确认删除',
  pending,
  error,
  onClose,
  onConfirm,
}: DeleteConfirmModalProps) {
  return (
    <Modal
      open={open}
      title={title}
      description={`即将删除 ${subject}`}
      width="small"
      onClose={pending ? () => undefined : onClose}
      footer={
        <>
          <button className="button button-secondary" type="button" disabled={pending} onClick={onClose}>取消</button>
          <button className="button button-danger" type="button" disabled={pending} onClick={onConfirm}>
            {pending ? '处理中…' : confirmLabel}
          </button>
        </>
      }
    >
      <InlineNotice tone="warning"><p>{notice ?? DEFAULT_DELETE_NOTICE}</p></InlineNotice>
      {error ? <div className="form-error" role="alert">{error}</div> : null}
    </Modal>
  );
}
