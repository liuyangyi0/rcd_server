import { useEffect, useMemo, useRef, useState } from 'react';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import type { Group } from '../../api/types';
import { api, ApiError, apiErrorMessage } from '../../api/client';
import { queryKeys } from '../../api/queries';
import { Modal } from '../../components/Modal';
import { generateStableId, isValidStableId } from '../../lib/format';

interface GroupFormModalProps {
  open: boolean;
  group?: Group;
  existingGroupIds?: string[];
  onClose: () => void;
  onSaved: (message: string) => void;
}

interface GroupMutationVariables {
  token: number;
  isEdit: boolean;
  targetId: string;
  name: string;
  revision?: number;
}

export function GroupFormModal({ open, group, existingGroupIds = [], onClose, onSaved }: GroupFormModalProps) {
  const client = useQueryClient();
  const [name, setName] = useState('');
  const [id, setId] = useState('');
  const [idManuallyEdited, setIdManuallyEdited] = useState(false);
  const [advancedOpen, setAdvancedOpen] = useState(false);
  const [initialRevision, setInitialRevision] = useState<number | undefined>(() => (open ? group?.selectionRevision : undefined));
  const [refreshing, setRefreshing] = useState(false);
  const [refreshError, setRefreshError] = useState('');
  const openTokenRef = useRef(0);

  const effectiveId = useMemo(() => {
    if (group) return group.id;
    if (idManuallyEdited && id.trim() !== '') return id.trim();
    return name.trim() ? generateStableId('group', name, existingGroupIds) : '';
  }, [existingGroupIds, group, id, idManuallyEdited, name]);

  const mutation = useMutation({
    mutationFn: (vars: GroupMutationVariables) => (vars.isEdit
      ? api.updateGroup(vars.targetId, { id: vars.targetId, name: vars.name, revision: vars.revision })
      : api.createGroup({ id: vars.targetId, name: vars.name })),
    onSuccess: async (saved, vars) => {
      await Promise.all([
        client.invalidateQueries({ queryKey: queryKeys.groups }),
        client.invalidateQueries({ queryKey: queryKeys.overview }),
      ]);
      onSaved(`分组“${saved.name || saved.id}”已${vars.isEdit ? '更新' : '创建'}`);
      if (vars.token === openTokenRef.current) {
        onClose();
      }
    },
    onError: (err) => {
      if (err instanceof ApiError && err.status === 409) {
        void client.invalidateQueries({ queryKey: queryKeys.groups });
      }
    },
  });

  useEffect(() => {
    openTokenRef.current += 1;
    if (!open) {
      setRefreshing(false);
      setRefreshError('');
      return;
    }
    setName(group?.name ?? '');
    setId(group?.id ?? '');
    setIdManuallyEdited(false);
    setAdvancedOpen(false);
    setInitialRevision(group?.selectionRevision);
    setRefreshing(false);
    setRefreshError('');
    mutation.reset();
    // Background query refreshes must not erase in-progress edits.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [group?.id, open]);

  const trimmedName = name.trim();
  const validId = isValidStableId(effectiveId);
  const idHasError = !group && idManuallyEdited && id.trim() !== '' && !isValidStableId(id);

  useEffect(() => {
    if (idHasError) setAdvancedOpen(true);
  }, [idHasError]);

  const canSave = Boolean(trimmedName) && validId && !mutation.isPending && !refreshing;
  const saveDisabledReason = mutation.isPending
    ? '正在保存中'
    : refreshing
      ? '正在刷新最新版本'
      : !trimmedName
        ? '请输入分组名称'
        : !validId
          ? '分组标识 (ID) 格式无效'
          : undefined;
  const isRevisionConflict = Boolean(group) && mutation.error instanceof ApiError && mutation.error.code === 'revision_conflict';
  const liveRevision = group?.selectionRevision;

  const handleSave = () => {
    if (!canSave) return;
    setRefreshError('');
    mutation.mutate({
      token: openTokenRef.current,
      isEdit: Boolean(group),
      targetId: effectiveId,
      name: trimmedName,
      revision: initialRevision,
    });
  };

  const handleRefreshRevision = async () => {
    if (!group) return;
    const token = openTokenRef.current;
    const targetId = group.id;
    setRefreshing(true);
    setRefreshError('');
    try {
      const freshGroups = await client.fetchQuery({ queryKey: queryKeys.groups, queryFn: api.groups, staleTime: 0 });
      if (token !== openTokenRef.current) return;
      const freshGroup = freshGroups.find((item) => item.id === targetId);
      if (!freshGroup) {
        setRefreshError('该分组已被删除或不存在，请关闭弹窗后刷新页面。');
        return;
      }
      setInitialRevision(freshGroup.selectionRevision);
      mutation.reset();
    } catch (err) {
      if (token !== openTokenRef.current) return;
      setRefreshError(apiErrorMessage(err));
    } finally {
      if (token === openTokenRef.current) {
        setRefreshing(false);
      }
    }
  };

  return (
    <Modal
      open={open}
      title={group ? '编辑分组' : '新建分组'}
      description={group ? `分组标识：${group.id}` : '分组用于归集互为主备的多台下级采集源，便于一键切换。'}
      onClose={mutation.isPending ? () => undefined : onClose}
      width="small"
      footer={
        <>
          <button className="button button-secondary" type="button" disabled={mutation.isPending} onClick={onClose}>取消</button>
          <button
            className="button button-primary"
            type="button"
            disabled={!canSave}
            title={saveDisabledReason}
            onClick={handleSave}
          >
            {mutation.isPending ? '保存中…' : '保存'}
          </button>
        </>
      }
    >
      <div className="form-stack">
        <label className="field">
          <span>分组名称</span>
          <input
            value={name}
            maxLength={80}
            placeholder="例如：一号机消防系统"
            onChange={(event) => setName(event.target.value)}
          />
        </label>

        <details
          className="advanced-details"
          open={advancedOpen}
          onToggle={(event) => setAdvancedOpen((event.currentTarget as HTMLDetailsElement).open)}
        >
          <summary>高级设置</summary>
          <div className="advanced-details-body">
            <label className="field">
              <span>分组标识 (ID)</span>
              <input
                value={group ? group.id : (idManuallyEdited ? id : effectiveId)}
                disabled={Boolean(group)}
                maxLength={64}
                placeholder="自动生成，如 group-1"
                onChange={(event) => {
                  setIdManuallyEdited(true);
                  setId(event.target.value);
                }}
              />
            </label>
            {idHasError ? (
              <p className="field-error">仅支持英文字母、数字、点(.)、下划线(_)和连字符(-)，长度 1-64 位。</p>
            ) : (
              <p className="field-hint">跨重启稳定的内部标识，创建后不可修改；留空将根据分组名称自动生成。</p>
            )}
          </div>
        </details>

        {refreshError ? (
          <div className="form-error" role="alert">{refreshError}</div>
        ) : null}

        {mutation.error ? (
          <div className="form-error" role="alert">
            <span>{apiErrorMessage(mutation.error)}</span>
            {isRevisionConflict ? (
              <div className="form-error-actions">
                {liveRevision !== undefined && liveRevision !== initialRevision ? (
                  <span>当前最新版本：{liveRevision}（打开时为 {initialRevision}）</span>
                ) : null}
                <button
                  className="button button-small button-secondary"
                  type="button"
                  disabled={refreshing}
                  onClick={() => void handleRefreshRevision()}
                >
                  {refreshing ? '刷新中…' : '刷新最新版本'}
                </button>
              </div>
            ) : null}
          </div>
        ) : null}
      </div>
    </Modal>
  );
}
