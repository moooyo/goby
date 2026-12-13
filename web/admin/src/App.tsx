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
import { ToastProvider } from './components/ToastStack';
import { AdminRealtimeClient, type AdminRealtimeStatus } from './lib/events';
import type { AdminRoute, AdminSection, DiagnosticsRouteCategory } from './router';
import { formatAdminHash, parseAdminRoute } from './router';
import { DiagnosticsPage } from './pages/DiagnosticsPage';
import { LibrariesPage } from './pages/LibrariesPage';
import { LoginPage } from './pages/LoginPage';
import { MetadataPage } from './pages/MetadataPage';
import { OverviewPage } from './pages/OverviewPage';
import { PlaybackPage } from './pages/PlaybackPage';
import { SetupPage } from './pages/SetupPage';
import { UsersPage } from './pages/UsersPage';
import { WorkersPage } from './pages/WorkersPage';

type SetupState = 'checking' | 'setup' | 'ready';

const THEME_PREF_KEY = 'goby_admin_theme';

function detectInitialTheme(): 'dark' | 'light' {
  if (typeof window === 'undefined') {
    return 'dark';
  }
  try {
    const saved = window.localStorage.getItem(THEME_PREF_KEY);
    if (saved === 'light' || saved === 'dark') {
      return saved;
    }
  } catch {
    // Ignore restricted storage environments.
  }
  if (
    typeof window.matchMedia === 'function' &&
    window.matchMedia('(prefers-color-scheme: light)').matches
  ) {
    return 'light';
  }
  return 'dark';
}

export function App() {
  const client = useMemo(() => new AdminClient(''), []);
  const [user, setUser] = useState<AdminUser | null>(null);
  const [route, setRoute] = useState<AdminRoute>(() =>
    typeof window !== 'undefined' ? parseAdminRoute(window.location.hash) : { section: 'overview' },
  );
  const [health, setHealth] = useState<HealthResponse | null>(null);
  const [theme, setTheme] = useState<'dark' | 'light'>(detectInitialTheme);
  const [authNotice, setAuthNotice] = useState<string | null>(null);
  const [setupState, setSetupState] = useState<SetupState>('checking');
  const [setupCheckError, setSetupCheckError] = useState<string | null>(null);
  const [setupCheckNonce, setSetupCheckNonce] = useState(0);
  const [realtimeStatus, setRealtimeStatus] = useState<AdminRealtimeStatus>('disconnected');
  const [overviewTick, setOverviewTick] = useState(0);
  const [librariesTick, setLibrariesTick] = useState(0);
  const [diagnosticsTick, setDiagnosticsTick] = useState(0);
  const [playbackTick, setPlaybackTick] = useState(0);
  const [workersTick, setWorkersTick] = useState(0);

  useEffect(() => {
    document.documentElement.dataset.theme = theme;
  }, [theme]);

  useEffect(() => {
    const syncFromHash = () => {
      setRoute(parseAdminRoute(window.location.hash));
    };
    window.addEventListener('hashchange', syncFromHash);
    return () => {
      window.removeEventListener('hashchange', syncFromHash);
    };
  }, []);

  const handleSelectSection = useCallback((next: AdminSection) => {
    setRoute({ section: next });
    const targetHash = formatAdminHash(next);
    if (window.location.hash !== targetHash) {
      window.location.hash = targetHash;
    }
  }, []);

  const handleNavigateToMetadata = useCallback((itemId: number) => {
    setRoute({ section: 'metadata', itemId });
    const targetHash = formatAdminHash('metadata', itemId);
    if (window.location.hash !== targetHash) {
      window.location.hash = targetHash;
    }
  }, []);

  const handleSyncMetadataHash = useCallback((itemId: number) => {
    const targetHash = formatAdminHash('metadata', itemId);
    setRoute((prev) =>
      prev.section === 'metadata' && prev.itemId === itemId
        ? prev
        : { section: 'metadata', itemId },
    );
    if (window.location.hash !== targetHash) {
      window.history.replaceState(null, '', targetHash);
    }
  }, []);

  const handleNavigateToDiagnostics = useCallback((category?: DiagnosticsRouteCategory) => {
    const nextRoute: AdminRoute = category
      ? { section: 'diagnostics', category }
      : { section: 'diagnostics' };
    setRoute(nextRoute);
    const targetHash = formatAdminHash('diagnostics', { category });
    if (window.location.hash !== targetHash) {
      window.location.hash = targetHash;
    }
  }, []);

  const handleSyncDiagnosticsHash = useCallback((category: DiagnosticsRouteCategory) => {
    const targetHash = formatAdminHash('diagnostics', { category });
    setRoute((prev) =>
      prev.section === 'diagnostics' && prev.category === category
        ? prev
        : { section: 'diagnostics', category },
    );
    if (window.location.hash !== targetHash) {
      window.history.replaceState(null, '', targetHash);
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
    const target = parseAdminRoute(window.location.hash);
    setRoute(target);
    const canonicalHash = formatAdminHash(target.section, {
      itemId: target.itemId,
      category: target.category,
    });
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
    setTheme((prev) => {
      const next = prev === 'dark' ? 'light' : 'dark';
      try {
        window.localStorage.setItem(THEME_PREF_KEY, next);
      } catch {
        // Ignore restricted storage environments.
      }
      return next;
    });
  }, []);

  // Connect live /api/v1/events WebSocket while an admin session is active in memory.
  useEffect(() => {
    if (!user || !client.hasSession()) {
      setRealtimeStatus('disconnected');
      return;
    }
    let debounceTimer: number | null = null;
    const pending = {
      overview: false,
      libraries: false,
      diagnostics: false,
      playback: false,
      workers: false,
    };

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
        if (pending.diagnostics) {
          pending.diagnostics = false;
          setDiagnosticsTick((v) => v + 1);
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
            pending.diagnostics = true;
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

  const section = route.section;

  return (
    <ToastProvider>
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
            realtimeStatus={realtimeStatus}
            onHealthUpdate={setHealth}
            onOpenDiagnostics={handleNavigateToDiagnostics}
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
          <MetadataPage
            client={client}
            initialItemId={route.itemId}
            onItemLoaded={handleSyncMetadataHash}
            onUnauthorized={handleUnauthorized}
          />
        )}
        {section === 'diagnostics' && (
          <DiagnosticsPage
            client={client}
            initialCategory={route.category}
            onCategoryChange={handleSyncDiagnosticsHash}
            onOpenLibraries={() => handleSelectSection('libraries')}
            librariesTick={librariesTick}
            refreshTick={diagnosticsTick}
            realtimeStatus={realtimeStatus}
            onOpenMetadata={handleNavigateToMetadata}
            onUnauthorized={handleUnauthorized}
          />
        )}
        {section === 'playback' && (
          <PlaybackPage
            client={client}
            realtimeTick={playbackTick}
            onInspectItem={handleNavigateToMetadata}
            onUnauthorized={handleUnauthorized}
          />
        )}
        {section === 'workers' && (
          <WorkersPage
            client={client}
            realtimeTick={workersTick}
            realtimeStatus={realtimeStatus}
            onUnauthorized={handleUnauthorized}
          />
        )}
      </Layout>
    </ToastProvider>
  );
}
