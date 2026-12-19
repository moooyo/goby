import { useId, useRef } from 'react';
import { useModalFocusTrap } from '@goby/shared/modalFocusTrap';
import { AdminIcon } from '../../components/AdminIcons';

export interface BatchDisableState {
  total: number;
  completed: number;
  succeeded: number;
  skipped: number;
  currentUsername: string;
  running: boolean;
  stopped: boolean;
}

export interface BatchDisableProgressModalProps {
  state: BatchDisableState | null;
  onStop: () => void;
  onClose: () => void;
}

export function BatchDisableProgressModal({
  state,
  onStop,
  onClose,
}: BatchDisableProgressModalProps) {
  const titleId = useId();
  const cardRef = useRef<HTMLDivElement | null>(null);
  const open = state !== null;

  useModalFocusTrap({
    active: open,
    containerRef: cardRef,
    onEscape: state && !state.running ? onClose : undefined,
  });

  if (!state) {
    return null;
  }

  const pct = state.total > 0 ? Math.min(100, Math.round((state.completed / state.total) * 100)) : 0;
  const activeStep = Math.min(state.total, state.completed + 1);
  const title = state.running
    ? '正在批量停用用户'
    : state.stopped
      ? '批量停用已停止'
      : '批量停用已完成';

  const statusLine = state.running
    ? `正在停用 ${activeStep} / ${state.total}…${state.currentUsername ? `（${state.currentUsername}）` : ''}`
    : `已停用 ${state.succeeded} 位用户`;

  const remaining = Math.max(0, state.total - state.completed);

  return (
    <div
      className="modal-backdrop"
      role="presentation"
      onClick={() => {
        if (!state.running) {
          onClose();
        }
      }}
    >
      <div
        ref={cardRef}
        tabIndex={-1}
        className="modal-card"
        role="dialog"
        aria-modal="true"
        aria-labelledby={titleId}
        onClick={(e) => e.stopPropagation()}
      >
        <div className="modal-header">
          <h2 id={titleId} className="modal-title">
            {title}
          </h2>
        </div>

        <div className="modal-body">
          <div className="users-progress-row">
            <span>{statusLine}</span>
            <span className="muted-mono">
              {state.completed} / {state.total}
            </span>
          </div>

          <div
            className="users-meter"
            role="progressbar"
            aria-valuemin={0}
            aria-valuemax={state.total}
            aria-valuenow={state.completed}
          >
            <i style={{ width: `${pct}%` }} />
          </div>

          {state.running ? (
            <p className="field-help" style={{ margin: '12px 0 0' }}>
              账户会逐个提交停用，请保持此页面打开。点击「停止」后，已停用的账户将保持停用状态，其余账户不会改动。
            </p>
          ) : state.stopped ? (
            <div className="alert alert-warn" role="status" style={{ marginTop: 14 }}>
              已停止。已停用 {state.succeeded} 位用户
              {state.skipped > 0 ? `，跳过 ${state.skipped} 位` : ''}，其余 {remaining} 位账户未作改动。
            </div>
          ) : state.skipped > 0 ? (
            <div className="alert alert-warn" role="status" style={{ marginTop: 14 }}>
              已停用 {state.succeeded} 位用户；另有 {state.skipped}{' '}
              位账户因状态变更或受保护已跳过。
            </div>
          ) : (
            <div className="alert alert-ok" role="status" style={{ marginTop: 14 }}>
              已成功停用全部 {state.succeeded} 位用户，并结束其全部有效登录。
            </div>
          )}
        </div>

        <div className="modal-actions">
          {state.running ? (
            <button type="button" className="btn btn-ghost" onClick={onStop}>
              <AdminIcon name="stop" size={14} />
              停止
            </button>
          ) : (
            <button type="button" className="btn btn-primary" onClick={onClose}>
              完成
            </button>
          )}
        </div>
      </div>
    </div>
  );
}
