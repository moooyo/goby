import { useState } from 'react';
import type { FormEvent } from 'react';
import gobyIcon from '../assets/goby.svg';
import { AdminApiError } from '../api/adminClient';
import type {
  AdminClient,
  HealthResponse,
  InitializeSetupRequest,
  InitializeSetupResponse,
  LibraryKind,
} from '../api/adminClient';

export interface SetupPageProps {
  client: AdminClient;
  health: HealthResponse | null;
  onInitialized: (session: InitializeSetupResponse) => void;
  onAlreadyInitialized: () => void;
}

const LIBRARY_KINDS: ReadonlyArray<{ value: LibraryKind; label: string }> = [
  { value: 'movie', label: 'Movies (movie)' },
  { value: 'tv', label: 'TV Shows (tv)' },
  { value: 'music', label: 'Music (music)' },
  { value: 'mixed', label: 'Mixed (mixed)' },
];

export function SetupPage({
  client,
  health,
  onInitialized,
  onAlreadyInitialized,
}: SetupPageProps) {
  const [username, setUsername] = useState('admin');
  const [password, setPassword] = useState('');
  const [confirmPassword, setConfirmPassword] = useState('');
  const [includeLibrary, setIncludeLibrary] = useState(true);
  const [libraryName, setLibraryName] = useState('Movies');
  const [libraryKind, setLibraryKind] = useState<LibraryKind>('movie');
  const [libraryPath, setLibraryPath] = useState('/media');
  const [submitting, setSubmitting] = useState(false);
  const [error, setError] = useState<string | null>(null);

  async function handleSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const trimmedUser = username.trim();
    if (!trimmedUser) {
      setError('Administrator username is required.');
      return;
    }
    if (password.length < 8) {
      setError('Password must be at least 8 characters.');
      return;
    }
    if (password !== confirmPassword) {
      setError('Password and confirm password do not match.');
      return;
    }

    const req: InitializeSetupRequest = {
      username: trimmedUser,
      password,
    };

    if (includeLibrary) {
      const trimmedName = libraryName.trim();
      const trimmedPath = libraryPath.trim();
      if (!trimmedName || !trimmedPath) {
        setError('Enter both a library name and read-only path, or uncheck initial library creation.');
        return;
      }
      req.library_name = trimmedName;
      req.library_kind = libraryKind;
      req.library_path = trimmedPath;
    }

    setSubmitting(true);
    setError(null);
    try {
      const result = await client.initializeSetup(req);
      onInitialized(result);
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 409) {
        onAlreadyInitialized();
        return;
      }
      if (err instanceof AdminApiError) {
        setError(`${err.message} (${err.code})`);
      } else if (err instanceof Error) {
        setError(err.message);
      } else {
        setError('Server initialization failed.');
      }
    } finally {
      setSubmitting(false);
    }
  }

  return (
    <div className="login-page">
      <div className="login-card setup-card">
        <div className="login-header">
          <img src={gobyIcon} alt="" className="brand-icon" width={42} height={42} />
          <div>
            <h1 className="login-title">GOBY FIRST-RUN SETUP</h1>
            <p className="login-sub">
              Create the initial administrator account and optionally register your first media library
            </p>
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

        {error && (
          <div className="alert alert-err" role="alert">
            {error}
          </div>
        )}

        <form className="form-stack" onSubmit={handleSubmit}>
          <fieldset className="setup-fieldset">
            <legend className="setup-legend">Administrator Account</legend>

            <div className="field">
              <label htmlFor="setup-username">Admin username</label>
              <input
                id="setup-username"
                type="text"
                autoComplete="username"
                value={username}
                onChange={(e) => setUsername(e.target.value)}
                disabled={submitting}
                required
              />
            </div>

            <div className="form-grid">
              <div className="field">
                <label htmlFor="setup-password">Password (min 8 chars)</label>
                <input
                  id="setup-password"
                  type="password"
                  autoComplete="new-password"
                  minLength={8}
                  value={password}
                  onChange={(e) => setPassword(e.target.value)}
                  disabled={submitting}
                  required
                />
              </div>

              <div className="field">
                <label htmlFor="setup-confirm-password">Confirm password</label>
                <input
                  id="setup-confirm-password"
                  type="password"
                  autoComplete="new-password"
                  minLength={8}
                  value={confirmPassword}
                  onChange={(e) => setConfirmPassword(e.target.value)}
                  disabled={submitting}
                  required
                />
              </div>
            </div>
          </fieldset>

          <fieldset className="setup-fieldset">
            <legend className="setup-legend">Initial Media Library (Optional)</legend>

            <label className="checkbox-row" htmlFor="setup-include-library">
              <input
                id="setup-include-library"
                type="checkbox"
                checked={includeLibrary}
                onChange={(e) => setIncludeLibrary(e.target.checked)}
                disabled={submitting}
              />
              <span>Create an initial library and enqueue its first scan immediately</span>
            </label>

            {includeLibrary && (
              <div className="form-grid">
                <div className="field">
                  <label htmlFor="setup-library-name">Library name</label>
                  <input
                    id="setup-library-name"
                    type="text"
                    value={libraryName}
                    onChange={(e) => setLibraryName(e.target.value)}
                    disabled={submitting}
                    required
                  />
                </div>

                <div className="field">
                  <label htmlFor="setup-library-kind">Library kind</label>
                  <select
                    id="setup-library-kind"
                    value={libraryKind}
                    onChange={(e) => setLibraryKind(e.target.value as LibraryKind)}
                    disabled={submitting}
                  >
                    {LIBRARY_KINDS.map((opt) => (
                      <option key={opt.value} value={opt.value}>
                        {opt.label}
                      </option>
                    ))}
                  </select>
                </div>

                <div className="field field-wide">
                  <label htmlFor="setup-library-path">Read-only media path</label>
                  <input
                    id="setup-library-path"
                    type="text"
                    placeholder="/media"
                    value={libraryPath}
                    onChange={(e) => setLibraryPath(e.target.value)}
                    disabled={submitting}
                    required
                  />
                </div>
              </div>
            )}
          </fieldset>

          <button type="submit" className="btn btn-primary btn-block" disabled={submitting}>
            {submitting ? 'Initializing server...' : 'Complete setup & sign in'}
          </button>
        </form>

        <p className="login-footnote">
          Calls <code>POST /admin/v1/setup/initialize</code> once and keeps your Bearer session strictly in volatile tab memory.
        </p>
      </div>
    </div>
  );
}
