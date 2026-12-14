import { useEffect, useRef, useState } from 'react';
import type { FormEvent } from 'react';
import type { AdminUser } from '../../api/adminClient';

export interface UserResetPasswordPanelProps {
  user: AdminUser;
  isCurrentUser: boolean;
  resetting: boolean;
  focusNonce: number;
  onSubmitPassword: (user: AdminUser, password: string) => void;
  onError: (message: string) => void;
  onClose: () => void;
}

export function UserResetPasswordPanel({
  user,
  isCurrentUser,
  resetting,
  focusNonce,
  onSubmitPassword,
  onError,
  onClose,
}: UserResetPasswordPanelProps) {
  const [passwordValue, setPasswordValue] = useState('');
  const [confirmValue, setConfirmValue] = useState('');
  const panelRef = useRef<HTMLDivElement | null>(null);
  const inputRef = useRef<HTMLInputElement | null>(null);

  useEffect(() => {
    setPasswordValue('');
    setConfirmValue('');
  }, [user.id, focusNonce]);

  useEffect(() => {
    if (focusNonce === 0) {
      return;
    }
    panelRef.current?.scrollIntoView({ behavior: 'smooth', block: 'nearest' });
    inputRef.current?.focus({ preventScroll: true });
  }, [user.id, focusNonce]);

  function handleSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (passwordValue.length < 8) {
      onError('New password must be at least 8 characters.');
      return;
    }
    if (passwordValue !== confirmValue) {
      onError('Password confirmation does not match.');
      return;
    }
    onSubmitPassword(user, passwordValue);
  }

  return (
    <div ref={panelRef} className="panel panel-highlight">
      <div className="panel-header">
        <div>
          <h2 className="panel-title">
            Reset Password: {user.username} (#{user.id})
          </h2>
          <p className="panel-subtitle">
            Calls <code>POST /admin/v1/users/{user.id}/password</code>. Resetting a password
            immediately revokes all active sessions for this user across the cluster.
          </p>
        </div>
        <button type="button" className="btn btn-ghost btn-sm" onClick={onClose}>
          Close
        </button>
      </div>

      {isCurrentUser && (
        <div className="alert alert-warn" role="status">
          You are resetting your own administrator password. All of your active sessions (including
          this browser session) will be revoked immediately.
        </div>
      )}

      <form className="form-grid" onSubmit={handleSubmit}>
        <div className="field">
          <label htmlFor="reset-password-input">New Password (min 8 chars)</label>
          <input
            ref={inputRef}
            id="reset-password-input"
            type="password"
            autoComplete="new-password"
            minLength={8}
            value={passwordValue}
            onChange={(e) => setPasswordValue(e.target.value)}
            required
          />
        </div>

        <div className="field">
          <label htmlFor="reset-password-confirm">Confirm New Password</label>
          <input
            id="reset-password-confirm"
            type="password"
            autoComplete="new-password"
            minLength={8}
            value={confirmValue}
            onChange={(e) => setConfirmValue(e.target.value)}
            required
          />
        </div>

        <div className="form-actions field-wide">
          <button type="submit" className="btn btn-primary" disabled={resetting}>
            {resetting ? 'Resetting Password...' : 'Set New Password'}
          </button>
        </div>
      </form>
    </div>
  );
}
