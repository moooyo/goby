import { useEffect, useRef, useState } from 'react';
import type { FormEvent } from 'react';
import {
  isPasskeyCancelledError,
  isPasskeySupported,
  isPasskeyUnsupportedError,
} from '@goby/shared/passkey';
import gobyIcon from '../assets/goby.svg';
import { AdminApiError } from '../api/adminClient';
import type { AdminClient, HealthResponse, LoginResponse } from '../api/adminClient';
import { AdminIcon } from '../components/AdminIcons';

export interface LoginPageProps {
  client: AdminClient;
  health: HealthResponse | null;
  notice?: string | null;
  theme?: 'dark' | 'light';
  onToggleTheme?: () => void;
  onAuthenticated: (session: LoginResponse) => void;
}

export function LoginPage({
  client,
  health,
  notice,
  theme = 'dark',
  onToggleTheme,
  onAuthenticated,
}: LoginPageProps) {
  const [username, setUsername] = useState('');
  const [password, setPassword] = useState('');
  const [showPassword, setShowPassword] = useState(false);
  const [submitting, setSubmitting] = useState(false);
  const [passkeySubmitting, setPasskeySubmitting] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const mountedRef = useRef(true);
  const busyRef = useRef(false);
  const loginAbortRef = useRef<AbortController | null>(null);

  const passkeySupported = isPasskeySupported();
  const busy = submitting || passkeySubmitting;
  const canSubmit = !busy && username.trim().length > 0 && password.length > 0;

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
    if (busyRef.current) return;
    if (!username.trim() || !password) {
      setError('请输入用户名和密码。');
      return;
    }
    busyRef.current = true;
    const controller = new AbortController();
    loginAbortRef.current = controller;
    setSubmitting(true);
    setError(null);
    try {
      const result = await client.login(username.trim(), password, { signal: controller.signal });
      if (controller.signal.aborted || !mountedRef.current) return;
      onAuthenticated(result);
    } catch (err: unknown) {
      if (controller.signal.aborted || !mountedRef.current) return;
      if (err instanceof AdminApiError) {
        if (err.status === 401) {
          setError('用户名或密码不正确，请重试。');
        } else if (err.status === 403 && err.code === 'admin_required') {
          setError('此账户没有服务器管理员权限。');
        } else if (err.status === 403 && err.code === 'passkey_required') {
          setError(
            passkeySupported
              ? '该账户已启用 Passkey 无密码登录，请点击下方「使用 Passkey 登录」。'
              : '该账户已启用 Passkey 无密码登录，请通过 HTTPS 域名（或 localhost）在支持 Passkey 的浏览器中打开页面后再登录。',
          );
        } else if (err.status === 403 && err.code === 'user_disabled') {
          setError('该账户已被停用，无法登录。');
        } else if (err.status === 403 && err.code === 'session_limit_reached') {
          setError('已达到最大同时登录设备数上限。');
        } else if (err.status === 429) {
          setError('登录尝试过于频繁，请稍后再试。');
        } else if (err.status === 503) {
          setError('服务器暂不可用，请稍后再试。');
        } else {
          setError('登录失败，请稍后重试。');
        }
      } else if (err instanceof Error && err.name === 'AbortError') {
        setError('登录已取消，请重试。');
      } else {
        setError('登录失败，请稍后重试。');
      }
    } finally {
      if (loginAbortRef.current === controller) {
        loginAbortRef.current = null;
        busyRef.current = false;
        if (!controller.signal.aborted && mountedRef.current) {
          setSubmitting(false);
        }
      }
    }
  }

  async function handlePasskeyLogin() {
    if (busyRef.current) return;
    busyRef.current = true;
    const controller = new AbortController();
    loginAbortRef.current = controller;
    setPasskeySubmitting(true);
    setError(null);
    try {
      const result = await client.loginWithPasskey({ signal: controller.signal });
      if (controller.signal.aborted || !mountedRef.current) return;
      onAuthenticated(result);
    } catch (err: unknown) {
      if (controller.signal.aborted || !mountedRef.current) return;
      if (isPasskeyCancelledError(err)) {
        setError('已取消 Passkey 验证。');
      } else if (isPasskeyUnsupportedError(err)) {
        setError('当前浏览器或访问地址不支持 Passkey。');
      } else if (err instanceof AdminApiError) {
        if (err.status === 400 && /WebAuthn origin/i.test(err.message)) {
          setError('当前访问地址无法完成 Passkey 验证，请通过 HTTPS 域名（或 localhost）访问。');
        } else if (err.status === 401 && err.code === 'invalid_challenge') {
          setError('Passkey 验证已超时或已失效，请重新点击登录。');
        } else if (err.status === 401) {
          setError('Passkey 验证未通过，请确认该通行密钥已绑定到此服务器。');
        } else if (err.status === 403 && err.code === 'admin_required') {
          setError('此账户没有服务器管理员权限。');
        } else if (err.status === 403 && err.code === 'passkey_cloned') {
          setError('检测到该 Passkey 计数器异常（疑似克隆密钥），请联系管理员清除并重新绑定。');
        } else if (err.status === 403 && err.code === 'user_disabled') {
          setError('该账户已被停用，无法登录。');
        } else if (err.status === 403 && err.code === 'session_limit_reached') {
          setError('已达到最大同时登录设备数上限。');
        } else if (err.status === 429) {
          setError('登录尝试过于频繁，请稍后再试。');
        } else if (err.status === 503) {
          setError('服务器暂不可用，请稍后再试。');
        } else {
          setError('无法完成 Passkey 登录，请稍后重试。');
        }
      } else {
        setError('无法完成 Passkey 登录，请稍后重试。');
      }
    } finally {
      if (loginAbortRef.current === controller) {
        loginAbortRef.current = null;
        busyRef.current = false;
        if (!controller.signal.aborted && mountedRef.current) {
          setPasskeySubmitting(false);
        }
      }
    }
  }

  const healthDotClass =
    health === null ? 'is-idle' : health.status === 'ok' ? 'is-ok' : 'is-warn';
  const healthLabel =
    health === null
      ? '正在检查服务器状态…'
      : health.status === 'ok'
        ? `服务运行正常 · ${health.node_id}`
        : `服务状态异常 · ${health.node_id}`;

  return (
    <div className="auth-page">
      <div className="auth-glow" aria-hidden="true" />

      <div className="auth-brand">
        <img src={gobyIcon} alt="" className="brand-icon" width={28} height={28} />
        <div>
          <strong>Goby</strong>
          <small>服务器管理</small>
        </div>
      </div>

      {onToggleTheme && (
        <div className="auth-prefs">
          <button
            type="button"
            className="topbar-icon-btn"
            aria-label={theme === 'dark' ? '切换到浅色主题' : '切换到深色主题'}
            title={theme === 'dark' ? '切换到浅色主题' : '切换到深色主题'}
            onClick={onToggleTheme}
          >
            <AdminIcon name={theme === 'dark' ? 'sun' : 'moon'} size={17} />
          </button>
        </div>
      )}

      <section className="auth-card" aria-labelledby="auth-title">
        <div>
          <h1 id="auth-title" className="auth-title">
            登录服务器管理
          </h1>
          <p className="auth-sub">请使用管理员账户登录 Goby 控制台</p>
        </div>

        <div className="login-meta-row" role="status">
          <span className={`status-dot ${healthDotClass}`} />
          <span>{healthLabel}</span>
        </div>

        {notice && (
          <div className="alert alert-warn" role="status">
            {notice}
          </div>
        )}
        {error && (
          <div className="alert alert-err" role="alert">
            {error}
          </div>
        )}

        <form className="auth-form" onSubmit={handleSubmit}>
          <div className="field">
            <label htmlFor="admin-username">用户名</label>
            <input
              id="admin-username"
              className="input"
              type="text"
              autoComplete="username webauthn"
              spellCheck={false}
              value={username}
              onChange={(e) => {
                setUsername(e.target.value);
                if (error) setError(null);
              }}
              disabled={busy}
              required
            />
          </div>

          <div className="field">
            <label htmlFor="admin-password">密码</label>
            <div className="password-field-wrap">
              <input
                id="admin-password"
                className="input"
                type={showPassword ? 'text' : 'password'}
                autoComplete="current-password"
                value={password}
                onChange={(e) => {
                  setPassword(e.target.value);
                  if (error) setError(null);
                }}
                disabled={busy}
                required
              />
              <button
                type="button"
                className="password-toggle-btn"
                aria-label={showPassword ? '隐藏密码' : '显示密码'}
                aria-pressed={showPassword}
                onClick={() => setShowPassword((prev) => !prev)}
                disabled={busy}
              >
                <AdminIcon name={showPassword ? 'eyeOff' : 'eye'} size={16} />
              </button>
            </div>
          </div>

          <button type="submit" className="auth-submit" disabled={!canSubmit}>
            {submitting ? '正在登录…' : '登录'}
          </button>

          {passkeySupported && (
            <>
              <div className="auth-divider" aria-hidden="true">
                <span>或</span>
              </div>
              <button
                type="button"
                className="auth-passkey-btn"
                disabled={busy}
                onClick={() => void handlePasskeyLogin()}
              >
                <AdminIcon name="key" size={16} />
                <span>{passkeySubmitting ? '正在验证 Passkey…' : '使用 Passkey 登录'}</span>
              </button>
            </>
          )}
        </form>

        <div className="auth-foot">
          <span>仅管理员可登录</span>
          <span className="mono">Goby</span>
        </div>
      </section>
    </div>
  );
}
