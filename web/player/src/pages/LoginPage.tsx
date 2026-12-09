import { useState, type FormEvent } from 'react';
import { api, NativeApiError, type PlayerAuthSession } from '../lib/api.ts';
import { Icon } from '../components/Icons';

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
        setError('Invalid username or password.');
      } else if (err instanceof NativeApiError && err.status === 403) {
        setError(err.message || 'Account is disabled or session limit reached.');
      } else {
        setError('Unable to sign in. Check server availability and try again.');
      }
    } finally {
      setPending(false);
    }
  }

  return (
    <main className="login-page">
      <form className="login-card" onSubmit={handleSubmit}>
        <div className="login-brand">
          <span className="login-brand__icon">
            <Icon name="play" size={24} />
          </span>
          <div>
            <h1>Goby</h1>
            <p className="login-brand__subtitle">Sign in to your media library</p>
          </div>
        </div>

        <label className="field">
          <span>Username</span>
          <input
            type="text"
            value={username}
            onChange={(e) => setUsername(e.target.value)}
            autoComplete="username"
            placeholder="Enter username"
            required
            autoFocus
          />
        </label>

        <label className="field">
          <span>Password</span>
          <input
            type="password"
            value={password}
            onChange={(e) => setPassword(e.target.value)}
            autoComplete="current-password"
            placeholder="Enter password"
          />
        </label>

        {error && (
          <p className="alert alert--error" role="alert">
            {error}
          </p>
        )}

        <button className="btn btn--primary btn--block" type="submit" disabled={pending}>
          {pending ? 'Signing in…' : 'Sign In'}
        </button>
      </form>
    </main>
  );
}
