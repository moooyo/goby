import { useState } from 'react';
import type { FormEvent } from 'react';
import gobyIcon from '../assets/goby.svg';
import { AdminApiError } from '../api/adminClient';
import type { AdminClient, HealthResponse, LoginResponse } from '../api/adminClient';

export interface LoginPageProps {
  client: AdminClient;
  health: HealthResponse | null;
  notice?: string | null;
  onAuthenticated: (session: LoginResponse) => void;
}

export function LoginPage({ client, health, notice, onAuthenticated }: LoginPageProps) {
  const [username, setUsername] = useState('');
  const [password, setPassword] = useState('');
  const [submitting, setSubmitting] = useState(false);
  const [error, setError] = useState<string | null>(null);

  async function handleSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (!username.trim() || !password) {
      setError('Username and password are required.');
      return;
    }
    setSubmitting(true);
    setError(null);
    try {
      const result = await client.login(username, password);
      if (result.user.role !== 'admin') {
        await client.logout().catch(() => {});
        setError('This account does not have administrator privileges.');
        return;
      }
      onAuthenticated(result);
    } catch (err: unknown) {
      if (err instanceof AdminApiError) {
        setError(`${err.message} (${err.code})`);
      } else if (err instanceof Error) {
        setError(err.message);
      } else {
        setError('Authentication failed.');
      }
    } finally {
      setSubmitting(false);
    }
  }

  return (
    <div className="login-page">
      <div className="login-card">
        <div className="login-header">
          <img src={gobyIcon} alt="" className="brand-icon" width={42} height={42} />
          <div>
            <h1 className="login-title">GOBY ADMINISTRATION</h1>
            <p className="login-sub">Sign in via /api/v1/auth/login with an admin account</p>
          </div>
        </div>

        <div className="login-meta-row">
          <span className={`status-dot ${health?.status === 'ok' ? 'is-ok' : 'is-warn'}`} />
          <span>
            {health
              ? `Node ${health.node_id} ready (/healthz)`
              : 'Waiting for node /healthz response'}
          </span>
        </div>

        {notice && <div className="alert alert-warn" role="status">{notice}</div>}
        {error && <div className="alert alert-err" role="alert">{error}</div>}

        <form className="form-stack" onSubmit={handleSubmit}>
          <div className="field">
            <label htmlFor="admin-username">Username</label>
            <input
              id="admin-username"
              type="text"
              autoComplete="username"
              value={username}
              onChange={(e) => setUsername(e.target.value)}
              disabled={submitting}
              required
            />
          </div>

          <div className="field">
            <label htmlFor="admin-password">Password</label>
            <input
              id="admin-password"
              type="password"
              autoComplete="current-password"
              value={password}
              onChange={(e) => setPassword(e.target.value)}
              disabled={submitting}
              required
            />
          </div>

          <button type="submit" className="btn btn-primary btn-block" disabled={submitting}>
            {submitting ? 'Signing in...' : 'Sign in'}
          </button>
        </form>

        <p className="login-footnote">
          Bearer credentials are retained strictly in volatile memory for this tab and cleared on reload or sign-out.
        </p>
      </div>
    </div>
  );
}
