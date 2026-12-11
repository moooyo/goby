import { useCallback, useEffect, useMemo, useState } from 'react';
import { AdminClient } from './api/adminClient';
import type {
  AdminUser,
  HealthResponse,
  InitializeSetupResponse,
  LoginResponse,
} from './api/adminClient';
import gobyIcon from './assets/goby.svg';
import { Layout } from './components/Layout';
import type { AdminSection } from './router';
import { formatAdminHash, parseAdminHash } from './router';
import { LibrariesPage } from './pages/LibrariesPage';
import { LoginPage } from './pages/LoginPage';
import { MetadataPage } from './pages/MetadataPage';
import { OverviewPage } from './pages/OverviewPage';
import { PlaybackPage } from './pages/PlaybackPage';
import { SetupPage } from './pages/SetupPage';
import { UsersPage } from './pages/UsersPage';
import { WorkersPage } from './pages/WorkersPage';

type SetupState = 'checking' | 'setup' | 'ready';

export function App() {
  const client = useMemo(() => new AdminClient(''), []);
  const [user, setUser] = useState<AdminUser | null>(null);
  const [section, setSection] = useState<AdminSection>(() =>
    typeof window !== 'undefined' ? parseAdminHash(window.location.hash) : 'overview',
  );
  const [health, setHealth] = useState<HealthResponse | null>(null);
  const [theme, setTheme] = useState<'dark' | 'light'>('dark');
  const [authNotice, setAuthNotice] = useState<string | null>(null);
  const [setupState, setSetupState] = useState<SetupState>('checking');
  const [setupCheckError, setSetupCheckError] = useState<string | null>(null);
  const [setupCheckNonce, setSetupCheckNonce] = useState(0);

  useEffect(() => {
    document.documentElement.dataset.theme = theme;
  }, [theme]);

  useEffect(() => {
    const syncFromHash = () => {
      setSection(parseAdminHash(window.location.hash));
    };
    window.addEventListener('hashchange', syncFromHash);
    return () => {
      window.removeEventListener('hashchange', syncFromHash);
    };
  }, []);

  const handleSelectSection = useCallback((next: AdminSection) => {
    setSection(next);
    const targetHash = formatAdminHash(next);
    if (window.location.hash !== targetHash) {
      window.location.hash = targetHash;
    }
  }, []);

  useEffect(() => {
    let cancelled = false;
    client
      .getHealth()
      .then((res) => {
        if (!cancelled) {
          setHealth(res);
        }
      })
      .catch(() => {
        // Login/Setup/Overview will surface connectivity status.
      });
    return () => {
      cancelled = true;
    };
  }, [client]);

  useEffect(() => {
    if (setupState !== 'checking') {
      return;
    }
    let cancelled = false;
    setSetupCheckError(null);
    client
      .getSetupStatus()
      .then((status) => {
        if (!cancelled) {
          setSetupState(status.initialized ? 'ready' : 'setup');
        }
      })
      .catch((err: unknown) => {
        if (!cancelled) {
          setSetupCheckError(
            err instanceof Error ? err.message : 'Unable to query server setup status.',
          );
        }
      });
    return () => {
      cancelled = true;
    };
  }, [client, setupState, setupCheckNonce]);

  const handleAuthenticated = useCallback((session: LoginResponse | InitializeSetupResponse) => {
    setSetupState('ready');
    setUser(session.user);
    setAuthNotice(null);
    const target = parseAdminHash(window.location.hash);
    setSection(target);
    const canonicalHash = formatAdminHash(target);
    if (window.location.hash !== canonicalHash) {
      window.history.replaceState(null, '', canonicalHash);
    }
  }, []);

  const handleAlreadyInitialized = useCallback(() => {
    setSetupState('ready');
    setAuthNotice('Server is already initialized. Please sign in with an administrator account.');
  }, []);

  const handleUnauthorized = useCallback(() => {
    client.clearSession();
    setUser(null);
    setSetupState('ready');
    setAuthNotice('Your administrator session expired or was revoked. Please sign in again.');
  }, [client]);

  const handleLogout = useCallback(() => {
    void client
      .logout()
      .catch(() => {})
      .finally(() => {
        setUser(null);
        setSetupState('ready');
        setAuthNotice('Signed out. In-memory credentials cleared.');
      });
  }, [client]);

  const handleToggleTheme = useCallback(() => {
    setTheme((prev) => (prev === 'dark' ? 'light' : 'dark'));
  }, []);

  if (!user || !client.hasSession()) {
    if (setupState === 'checking') {
      return (
        <div className="login-page">
          <div className="login-card">
            <div className="login-header">
              <img src={gobyIcon} alt="" className="brand-icon" width={42} height={42} />
              <div>
                <h1 className="login-title">GOBY ADMINISTRATION</h1>
                <p className="login-sub">
                  {setupCheckError
                    ? 'Unable to verify server setup status'
                    : 'Checking server initialization status...'}
                </p>
              </div>
            </div>

            {setupCheckError ? (
              <>
                <div className="alert alert-err" role="alert">
                  {setupCheckError}
                </div>
                <div className="action-row">
                  <button
                    type="button"
                    className="btn btn-primary"
                    onClick={() => setSetupCheckNonce((n) => n + 1)}
                  >
                    Retry check
                  </button>
                  <button
                    type="button"
                    className="btn btn-ghost"
                    onClick={() => setSetupState('ready')}
                  >
                    Continue to sign in
                  </button>
                </div>
              </>
            ) : (
              <div className="login-meta-row" role="status">
                <span className="status-dot is-warn" />
                <span>Querying GET /admin/v1/setup/status...</span>
              </div>
            )}
          </div>
        </div>
      );
    }

    if (setupState === 'setup') {
      return (
        <SetupPage
          client={client}
          health={health}
          onInitialized={handleAuthenticated}
          onAlreadyInitialized={handleAlreadyInitialized}
        />
      );
    }

    return (
      <LoginPage
        client={client}
        health={health}
        notice={authNotice}
        onAuthenticated={handleAuthenticated}
      />
    );
  }

  return (
    <Layout
      section={section}
      onSelectSection={handleSelectSection}
      user={user}
      health={health}
      theme={theme}
      onToggleTheme={handleToggleTheme}
      onLogout={handleLogout}
    >
      {section === 'overview' && (
        <OverviewPage
          client={client}
          onHealthUpdate={setHealth}
          onUnauthorized={handleUnauthorized}
        />
      )}
      {section === 'users' && (
        <UsersPage
          client={client}
          currentUserId={user.id}
          onUnauthorized={handleUnauthorized}
        />
      )}
      {section === 'libraries' && (
        <LibrariesPage client={client} onUnauthorized={handleUnauthorized} />
      )}
      {section === 'metadata' && (
        <MetadataPage client={client} onUnauthorized={handleUnauthorized} />
      )}
      {section === 'playback' && (
        <PlaybackPage client={client} onUnauthorized={handleUnauthorized} />
      )}
      {section === 'workers' && (
        <WorkersPage client={client} onUnauthorized={handleUnauthorized} />
      )}
    </Layout>
  );
}
