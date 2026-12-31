import { useEffect, useRef, useState, type FormEvent } from 'react';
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
      if (err instanceof NativeApiError && err.status === 401) {
        setError('用户名或密码不正确。');
      } else if (err instanceof NativeApiError && err.status === 403 && err.code === 'passkey_required') {
        setError(
          passkeySupported
            ? '该账号已启用 Passkey 无密码登录，请点击下方「使用 Passkey 登录」。'
            : '该账号已启用 Passkey 无密码登录，请通过 HTTPS 域名（或 localhost）在支持 Passkey 的浏览器中打开页面后再登录。',
        );
      } else if (err instanceof NativeApiError && err.status === 403) {
        setError('账号已停用，或已达到登录设备上限。');
      } else if (err instanceof NativeApiError && err.status === 429) {
        setError('登录尝试过于频繁，请稍后再试。');
      } else if (err instanceof Error && err.name === 'AbortError') {
        setError('登录已取消，请重试。');
      } else {
        setError('暂时无法登录，请检查服务器连接后重试。');
      }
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
      if (isPasskeyCancelledError(err)) {
        setError('已取消 Passkey 验证。');
      } else if (isPasskeyUnsupportedError(err)) {
        setError('当前浏览器或访问地址不支持 Passkey。');
      } else if (err instanceof NativeApiError && err.status === 400 && /WebAuthn origin/i.test(err.message)) {
        setError('当前访问地址无法完成 Passkey 验证，请通过 HTTPS 域名（或 localhost）访问。');
      } else if (err instanceof NativeApiError && err.status === 403 && err.code === 'passkey_cloned') {
        setError('检测到该 Passkey 计数器异常（疑似克隆密钥），请联系管理员清除并重新绑定。');
      } else if (err instanceof NativeApiError && err.status === 403) {
        setError('账号已停用，或已达到登录设备上限。');
      } else if (err instanceof NativeApiError && err.status === 429) {
        setError('登录尝试过于频繁，请稍后再试。');
      } else if (err instanceof NativeApiError && err.status === 503) {
        setError('服务器暂不可用，请稍后再试。');
      } else if (err instanceof NativeApiError && err.status === 401 && err.code === 'invalid_challenge') {
        setError('Passkey 验证已超时或已失效，请重新点击登录。');
      } else if (err instanceof NativeApiError && err.status === 401) {
        setError('Passkey 验证未通过，请确认该通行密钥已绑定到此服务器。');
      } else {
        setError('无法完成 Passkey 登录，请稍后重试。');
      }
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
