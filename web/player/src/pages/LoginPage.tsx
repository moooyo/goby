import { useState, type FormEvent } from 'react';
import {
  isPasskeyCancelledError,
  isPasskeySupported,
  isPasskeyUnsupportedError,
} from '@goby/shared/passkey';
import { api, NativeApiError, type PlayerAuthSession } from '../lib/api.ts';
import { Icon } from '../components/Icons';
import '../styles/login-handoff.css';

interface LoginPageProps {
  onAuthenticated: (session: PlayerAuthSession) => void;
}

export function LoginPage({ onAuthenticated }: LoginPageProps) {
  const [username, setUsername] = useState('');
  const [password, setPassword] = useState('');
  const [pending, setPending] = useState(false);
  const [passkeyPending, setPasskeyPending] = useState(false);
  const [error, setError] = useState('');
  const passkeySupported = isPasskeySupported();
  const busy = pending || passkeyPending;

  async function handleSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (!username.trim()) return;
    setPending(true);
    setError('');
    try {
      const session = await api.login(username, password);
      onAuthenticated(session);
    } catch (err) {
      if (err instanceof NativeApiError && err.status === 401) {
        setError('用户名或密码不正确。');
      } else if (err instanceof NativeApiError && err.status === 403 && err.code === 'passkey_required') {
        setError('该账号已启用 Passkey 无密码登录，请点击下方「使用 Passkey 登录」。');
      } else if (err instanceof NativeApiError && err.status === 403) {
        setError('账号已停用，或已达到登录设备上限。');
      } else if (err instanceof NativeApiError && err.status === 429) {
        setError('登录尝试过于频繁，请稍后再试。');
      } else {
        setError('暂时无法登录，请检查服务器连接后重试。');
      }
    } finally {
      setPending(false);
    }
  }

  async function handlePasskeyLogin() {
    setPasskeyPending(true);
    setError('');
    try {
      const session = await api.loginWithPasskey();
      onAuthenticated(session);
    } catch (err) {
      if (isPasskeyCancelledError(err)) {
        setError('已取消 Passkey 验证。');
      } else if (isPasskeyUnsupportedError(err)) {
        setError('当前浏览器或访问地址不支持 Passkey。');
      } else if (err instanceof NativeApiError && err.status === 403 && err.code === 'passkey_cloned') {
        setError('检测到该 Passkey 计数器异常（疑似克隆密钥），请联系管理员清除并重新绑定。');
      } else if (err instanceof NativeApiError && err.status === 403) {
        setError('账号已停用，无法登录。');
      } else if (err instanceof NativeApiError && err.status === 429) {
        setError('登录尝试过于频繁，请稍后再试。');
      } else if (err instanceof NativeApiError && err.status === 401) {
        setError('Passkey 验证未通过，请确认该通行密钥已绑定到此服务器。');
      } else {
        setError('无法完成 Passkey 登录，请稍后重试。');
      }
    } finally {
      setPasskeyPending(false);
    }
  }

  return (
    <main className="login-page">
      <form className="login-card" onSubmit={handleSubmit}>
        <span className="login-symbol" aria-hidden="true"><Icon name="playOutline" size={30} /></span>
        <h1>回到你的光影世界</h1>

        <label className="field">
          <span>用户名</span>
          <input
            type="text"
            value={username}
            onChange={(e) => setUsername(e.target.value)}
            autoComplete="username webauthn"
            disabled={busy}
            required
            autoFocus
          />
        </label>

        <label className="field">
          <span>密码</span>
          <input
            type="password"
            value={password}
            onChange={(e) => setPassword(e.target.value)}
            autoComplete="current-password"
            disabled={busy}
          />
        </label>

        {error && (
          <p className="form-error" role="alert">
            {error}
          </p>
        )}

        <button className="btn btn--primary btn--block" type="submit" disabled={busy}>
          {pending ? '正在连接…' : '登录'}
        </button>

        {passkeySupported && (
          <>
            <div className="login-divider" aria-hidden="true">
              <span>或</span>
            </div>
            <button
              className="btn btn--passkey btn--block"
              type="button"
              disabled={busy}
              onClick={() => void handlePasskeyLogin()}
            >
              <Icon name="key" size={18} />
              <span>{passkeyPending ? '正在验证 Passkey…' : '使用 Passkey 登录'}</span>
            </button>
          </>
        )}
      </form>
    </main>
  );
}
