import { ConfirmDialog } from '../../components/ConfirmDialog';
import type { PendingUserConfirm } from './usersHelpers';

export interface UserConfirmDialogProps {
  pendingConfirm: PendingUserConfirm | null;
  busy: boolean;
  onConfirm: (confirm: PendingUserConfirm) => void;
  onCancel: () => void;
}

export function UserConfirmDialog({
  pendingConfirm,
  busy,
  onConfirm,
  onCancel,
}: UserConfirmDialogProps) {
  return (
    <ConfirmDialog
      open={pendingConfirm !== null}
      title={
        pendingConfirm?.kind === 'disable_user'
          ? `Disable User "${pendingConfirm.user.username}"?`
          : pendingConfirm?.kind === 'revoke_user_session'
            ? `Revoke Session #${pendingConfirm.sessionId}?`
            : pendingConfirm?.kind === 'revoke_manual_session'
              ? `Revoke Session #${pendingConfirm.sessionId}?`
              : pendingConfirm?.kind === 'self_demote'
                ? 'Demote Your Own Administrator Account?'
                : pendingConfirm?.kind === 'self_reset_password'
                  ? 'Reset Your Own Administrator Password?'
                  : ''
      }
      description={
        pendingConfirm?.kind === 'disable_user' ? (
          <>
            Disabling <strong>{pendingConfirm.user.username}</strong> (
            <code>#{pendingConfirm.user.id}</code>) immediately invalidates all active sessions and
            broadcasts cross-node ticket revocation.
          </>
        ) : pendingConfirm?.kind === 'revoke_user_session' ? (
          <>
            Revoking session <code>#{pendingConfirm.sessionId}</code> for{' '}
            <strong>{pendingConfirm.username}</strong> signs out that client and invalidates its
            active playback tickets across the cluster.
          </>
        ) : pendingConfirm?.kind === 'revoke_manual_session' ? (
          <>
            Revoking session <code>#{pendingConfirm.sessionId}</code> signs out the associated
            client and broadcasts cross-node ticket invalidation.
          </>
        ) : pendingConfirm?.kind === 'self_demote' ? (
          <>
            Changing your own account (<strong>{pendingConfirm.user.username}</strong>) from{' '}
            <code>admin</code> to <code>user</code> will immediately remove your administrator
            privileges for subsequent <code>/admin/v1</code> requests.
          </>
        ) : pendingConfirm?.kind === 'self_reset_password' ? (
          <>
            Resetting your own password (<strong>{pendingConfirm.user.username}</strong>)
            immediately revokes all of your active sessions across the cluster, including this
            administration session. You will need to sign in again with the new password.
          </>
        ) : null
      }
      confirmLabel={
        pendingConfirm?.kind === 'disable_user'
          ? 'Disable User'
          : pendingConfirm?.kind === 'self_demote'
            ? 'Demote Self'
            : pendingConfirm?.kind === 'self_reset_password'
              ? 'Reset Own Password'
              : 'Revoke Session'
      }
      variant="danger"
      busy={busy}
      onConfirm={() => {
        if (pendingConfirm) {
          onConfirm(pendingConfirm);
        }
      }}
      onCancel={onCancel}
    />
  );
}
