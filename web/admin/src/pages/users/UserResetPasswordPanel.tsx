import { useEffect, useState } from 'react';
import type { FormEvent } from 'react';
import type { User } from '../../api/adminClient';
import { AdminIcon } from '../../components/AdminIcons';
import { validateResetPassword } from './usersHelpers';

export interface UserResetPasswordPanelProps {
  user: User;
  isCurrentUser: boolean;
  resetting: boolean;
  resetNonce: number;
  onSubmitPassword: (user: User, password: string) => void;
}

export function UserResetPasswordPanel({
  user,
  isCurrentUser,
  resetting,
  resetNonce,
  onSubmitPassword,
}: UserResetPasswordPanelProps) {
  const [passwordValue, setPasswordValue] = useState('');
  const [confirmValue, setConfirmValue] = useState('');
  const [showPassword, setShowPassword] = useState(false);
  const [showConfirm, setShowConfirm] = useState(false);
  const [formError, setFormError] = useState<string | null>(null);

  useEffect(() => {
    setPasswordValue('');
    setConfirmValue('');
    setShowPassword(false);
    setShowConfirm(false);
    setFormError(null);
  }, [user.id, resetNonce]);

  function handleSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const validationError = validateResetPassword(passwordValue, confirmValue);
    if (validationError) {
      setFormError(validationError);
      return;
    }
    setFormError(null);
    onSubmitPassword(user, passwordValue);
  }

  return (
    <div className="users-tab-stack">
      {isCurrentUser && (
        <div className="alert alert-warn" role="status">
          你正在重置当前登录的管理员密码。保存后，所有已登录设备（包括当前管理端会话）都将立即退出。
        </div>
      )}

      {formError && (
        <div className="alert alert-err" role="alert">
          {formError}
        </div>
      )}

      <form className="form-stack" onSubmit={handleSubmit}>
        <div className="field">
          <label htmlFor="reset-password-input">新密码</label>
          <div className="users-password-wrap">
            <input
              id="reset-password-input"
              className="input"
              type={showPassword ? 'text' : 'password'}
              autoComplete="new-password"
              minLength={8}
              placeholder="至少 8 个字符"
              value={passwordValue}
              onChange={(e) => setPasswordValue(e.target.value)}
              required
            />
            <button
              type="button"
              className="users-password-toggle"
              aria-label={showPassword ? '隐藏新密码' : '显示新密码'}
              onClick={() => setShowPassword((v) => !v)}
            >
              <AdminIcon name={showPassword ? 'eyeOff' : 'eye'} size={16} />
            </button>
          </div>
          <span className="field-help">至少 8 个字符，最多 72 个 UTF-8 字节。</span>
        </div>

        <div className="field">
          <label htmlFor="reset-password-confirm">确认新密码</label>
          <div className="users-password-wrap">
            <input
              id="reset-password-confirm"
              className="input"
              type={showConfirm ? 'text' : 'password'}
              autoComplete="new-password"
              minLength={8}
              placeholder="再次输入新密码"
              value={confirmValue}
              onChange={(e) => setConfirmValue(e.target.value)}
              required
            />
            <button
              type="button"
              className="users-password-toggle"
              aria-label={showConfirm ? '隐藏确认密码' : '显示确认密码'}
              onClick={() => setShowConfirm((v) => !v)}
            >
              <AdminIcon name={showConfirm ? 'eyeOff' : 'eye'} size={16} />
            </button>
          </div>
        </div>

        <p className="users-password-note">
          <AdminIcon name="alert" size={14} />
          <span>重置后该用户的所有已登录设备将被强制退出。</span>
        </p>

        <div className="form-actions">
          <button
            type="submit"
            className="btn btn-primary"
            disabled={resetting || !passwordValue || !confirmValue}
          >
            {resetting ? '重置中…' : '重置密码'}
          </button>
        </div>
      </form>
    </div>
  );
}
