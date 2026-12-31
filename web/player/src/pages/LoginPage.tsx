import { useEffect, useRef, useState, type FormEvent } from 'react';
import {
  formatPasskeyLoginError,
  formatPasswordLoginError,
  isPasskeySupported,
} from '@goby/shared/passkey';
import { api, type PlayerAuthSession } from '../lib/api.ts';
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
  const mountedRef = useRef(true);
  const busyRef = useRef(false);
  const loginAbortRef = useRef<AbortController | null>(null);
  const passkeySupported = isPasskeySupported();
  const busy = pending || passkeyPending;

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      busyRef.current = false;
      loginAbortRef.current?.abort();
      loginAbortRef.current = null;
    };
  }, []);

  async function handleSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (busyRef.current || !username.trim()) return;
    busyRef.current = true;
    const controller = new AbortController();
    loginAbortRef.current = controller;
    setPending(true);
    setError('');
    try {
      const session = await api.login(username, password, controller.signal);
      if (controller.signal.aborted || !mountedRef.current) return;
      onAuthenticated(session);
    } catch (err) {
      if (controller.signal.aborted || !mountedRef.current) return;
      setError(formatPasswordLoginError(err, passkeySupported));
    } finally {
      if (loginAbortRef.current === controller) {
        loginAbortRef.current = null;
        busyRef.current = false;
        if (!controller.signal.aborted && mountedRef.current) {
          setPending(false);
        }
      }
    }
  }

  async function handlePasskeyLogin() {
    if (busyRef.current) return;
    busyRef.current = true;
    const controller = new AbortController();
    loginAbortRef.current = controller;
    setPasskeyPending(true);
    setError('');
    try {
      const session = await api.loginWithPasskey(controller.signal);
      if (controller.signal.aborted || !mountedRef.current) return;
      onAuthenticated(session);
    } catch (err) {
      if (controller.signal.aborted || !mountedRef.current) return;
      setError(formatPasskeyLoginError(err));
    } finally {
      if (loginAbortRef.current === controller) {
        loginAbortRef.current = null;
        busyRef.current = false;
        if (!controller.signal.aborted && mountedRef.current) {
          setPasskeyPending(false);
        }
      }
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
