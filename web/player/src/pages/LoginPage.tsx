import { useState, type FormEvent } from 'react';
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
  const [error, setError] = useState('');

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
      } else if (err instanceof NativeApiError && err.status === 403) {
        setError('账号已停用，或已达到登录设备上限。');
      } else {
        setError('暂时无法登录，请检查服务器连接后重试。');
      }
    } finally {
      setPending(false);
    }
  }

  return (
    <main className="login-page">
      <form className="login-card" onSubmit={handleSubmit}>
        <span className="login-symbol" aria-hidden="true"><Icon name="play" size={30} /></span>
        <h1>回到你的光影世界</h1>

        <label className="field">
          <span>用户名</span>
          <input
            type="text"
            value={username}
            onChange={(e) => setUsername(e.target.value)}
            autoComplete="username"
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
          />
        </label>

        {error && (
          <p className="alert alert--error" role="alert">
            {error}
          </p>
        )}

        <button className="btn btn--primary btn--block" type="submit" disabled={pending}>
          {pending ? '正在连接…' : '登录'}
        </button>
      </form>
    </main>
  );
}
