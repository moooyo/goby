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
import { AdminRealtimeClient, type AdminRealtimeStatus } from './lib/events';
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
  const [realtimeStatus, setRealtimeStatus] = useState<AdminRealtimeStatus>('disconnected');
  const [overviewTick, setOverviewTick] = useState(0);
  const [librariesTick, setLibrariesTick] = useState(0);
  const [playbackTick, setPlaybackTick] = useState(0);
  const [workersTick, setWorkersTick] = useState(0);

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

  // Connect live /api/v1/events WebSocket while an admin session is active in memory.
  useEffect(() => {
    if (!user || !client.hasSession()) {
      setRealtimeStatus('disconnected');
      return;
    }
    let debounceTimer: number | null = null;
    const pending = { overview: false, libraries: false, playback: false, workers: false };

    const scheduleFlush = () => {
      if (debounceTimer !== null) return;
      debounceTimer = window.setTimeout(() => {
        debounceTimer = null;
        if (pending.overview) {
          pending.overview = false;
          setOverviewTick((v) => v + 1);
        }
        if (pending.libraries) {
          pending.libraries = false;
          setLibrariesTick((v) => v + 1);
        }
        if (pending.playback) {
          pending.playback = false;
          setPlaybackTick((v) => v + 1);
        }
        if (pending.workers) {
          pending.workers = false;
          setWorkersTick((v) => v + 1);
        }
      }, 300);
    };

    const rt = new AdminRealtimeClient({
      getUrl: () => client.getEventsWebSocketUrl(),
      onStatusChange: setRealtimeStatus,
      onSessionRevoked: handleUnauthorized,
      onEvent: (ev) => {
        switch (ev.type) {
          case 'catalog_changed':
          case 'jobs_changed':
            pending.libraries = true;
            pending.overview = true;
            scheduleFlush();
            break;
          case 'live_sessions_changed':
          case 'playstate_changed':
            pending.playback = true;
            pending.overview = true;
            scheduleFlush();
            break;
          case 'workers_changed':
            pending.workers = true;
            pending.overview = true;
            scheduleFlush();
            break;
        }
      },
    });
    rt.start();

    return () => {
      rt.stop();
      if (debounceTimer !== null) {
        window.clearTimeout(debounceTimer);
      }
    };
  }, [client, user, handleUnauthorized]);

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
      realtimeStatus={realtimeStatus}
      theme={theme}
      onToggleTheme={handleToggleTheme}
      onLogout={handleLogout}
    >
      {section === 'overview' && (
        <OverviewPage
          client={client}
          realtimeTick={overviewTick}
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
        <LibrariesPage
          client={client}
          realtimeTick={librariesTick}
          onUnauthorized={handleUnauthorized}
        />
      )}
      {section === 'metadata' && (
        <MetadataPage client={client} onUnauthorized={handleUnauthorized} />
      )}
      {section === 'playback' && (
        <PlaybackPage
          client={client}
          realtimeTick={playbackTick}
          onUnauthorized={handleUnauthorized}
        />
      )}
      {section === 'workers' && (
        <WorkersPage
          client={client}
          realtimeTick={workersTick}
          onUnauthorized={handleUnauthorized}
        />
      )}
    </Layout>
  );
}
