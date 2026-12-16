import {
  Suspense,
  lazy,
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
} from 'react';
import { ErrorBoundary } from '@goby/shared/ErrorBoundary';
import { setLocationHash } from '@goby/shared/hashRouter';
import {
  QueryCache,
  QueryCacheProvider,
  bindRealtimeInvalidation,
  useQuery,
  useQueryCache,
} from '@goby/shared/queryCache';
import { RealtimeEventClient, type RealtimeStatus } from '@goby/shared/realtimeEvents';
import { AdminClient } from './api/adminClient';
import type {
  HealthResponse,
  InitializeSetupResponse,
  JobState,
  LoginResponse,
  User,
} from './api/adminClient';
import gobyIcon from './assets/goby.svg';
import { CommandPalette } from './components/CommandPalette';
import { Layout } from './components/Layout';
import type { CommandAction } from './commandPalette';
import { ToastProvider } from './components/ToastStack';
import type { AdminRoute, AdminSection, DiagnosticsRouteCategory } from './router';
import { formatAdminHash, parseAdminRoute } from './router';
import { LoginPage } from './pages/LoginPage';

const DiagnosticsPage = lazy(() =>
  import('./pages/DiagnosticsPage').then((m) => ({ default: m.DiagnosticsPage })),
);
const LibrariesPage = lazy(() =>
  import('./pages/LibrariesPage').then((m) => ({ default: m.LibrariesPage })),
);
const MetadataPage = lazy(() =>
  import('./pages/MetadataPage').then((m) => ({ default: m.MetadataPage })),
);
const OverviewPage = lazy(() =>
  import('./pages/OverviewPage').then((m) => ({ default: m.OverviewPage })),
);
const PlaybackPage = lazy(() =>
  import('./pages/PlaybackPage').then((m) => ({ default: m.PlaybackPage })),
);
const SetupPage = lazy(() =>
  import('./pages/SetupPage').then((m) => ({ default: m.SetupPage })),
);
const UsersPage = lazy(() =>
  import('./pages/UsersPage').then((m) => ({ default: m.UsersPage })),
);

const renderAdminErrorFallback = (reload: () => void) => (
  <div className="login-page">
    <div className="login-card">
      <div className="alert alert-err" role="alert">
        Something went wrong while rendering the admin console.
      </div>
      <div className="action-row">
        <button type="button" className="btn btn-primary" onClick={reload}>
          Reload
        </button>
      </div>
    </div>
  </div>
);

const pageFallback = (
  <div className="login-meta-row" role="status" style={{ padding: '2rem' }}>
    <span className="status-dot is-warn" />
    <span>Loading view...</span>
  </div>
);

type SetupState = 'checking' | 'setup' | 'ready';

const THEME_PREF_KEY = 'goby_admin_theme';
const ADMIN_RECONNECT_INVALIDATION_KEYS = [
  'health',
  'libraries',
  'jobs',
  'diagnostics',
  'playback',
  'overview',
  'users',
] as const;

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
  const [queryCache] = useState(() => new QueryCache({ defaultStaleTimeMs: 15_000 }));
  return (
    <QueryCacheProvider cache={queryCache}>
      <AdminShell />
    </QueryCacheProvider>
  );
}

function AdminShell() {
  const queryCache = useQueryCache();
  const unauthorizedRef = useRef<() => void>(() => undefined);
  const client = useMemo(
    () => new AdminClient('', undefined, () => unauthorizedRef.current()),
    [],
  );

  const [user, setUser] = useState<User | null>(null);
  const [route, setRoute] = useState<AdminRoute>(() =>
    typeof window !== 'undefined' ? parseAdminRoute(window.location.hash) : { section: 'overview' },
  );
  const [health, setHealth] = useState<HealthResponse | null>(null);
  const [theme, setTheme] = useState<'dark' | 'light'>(detectInitialTheme);
  const [authNotice, setAuthNotice] = useState<string | null>(null);
  const [setupState, setSetupState] = useState<SetupState>('checking');
  const [setupCheckError, setSetupCheckError] = useState<string | null>(null);
  const [setupCheckNonce, setSetupCheckNonce] = useState(0);
  const [realtimeStatus, setRealtimeStatus] = useState<RealtimeStatus>('disconnected');
  const [commandPaletteOpen, setCommandPaletteOpen] = useState(false);
  const [librariesInitialTab, setLibrariesInitialTab] = useState<
    'libraries' | 'jobs' | 'webhooks' | undefined
  >(undefined);
  const [librariesInitialJobFilter, setLibrariesInitialJobFilter] = useState<
    '' | JobState | undefined
  >(undefined);

  const authenticated = Boolean(user && client.hasSession());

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
    if (next === 'libraries') {
      setLibrariesInitialTab(undefined);
      setLibrariesInitialJobFilter(undefined);
    }
    setRoute({ section: next });
    setLocationHash(formatAdminHash(next), 'push');
  }, []);

  const handleNavigateToMetadata = useCallback((itemId: number) => {
    setRoute({ section: 'metadata', itemId });
    setLocationHash(formatAdminHash('metadata', itemId), 'push');
  }, []);

  const handleSyncMetadataHash = useCallback((itemId: number) => {
    const targetHash = formatAdminHash('metadata', itemId);
    setRoute((prev) =>
      prev.section === 'metadata' && prev.itemId === itemId
        ? prev
        : { section: 'metadata', itemId },
    );
    setLocationHash(targetHash, 'replace');
  }, []);

  const handleNavigateToDiagnostics = useCallback((category?: DiagnosticsRouteCategory) => {
    const nextRoute: AdminRoute = category
      ? { section: 'diagnostics', category }
      : { section: 'diagnostics' };
    setRoute(nextRoute);
    setLocationHash(formatAdminHash('diagnostics', { category }), 'push');
  }, []);

  const handleSyncDiagnosticsHash = useCallback((category: DiagnosticsRouteCategory) => {
    const targetHash = formatAdminHash('diagnostics', { category });
    setRoute((prev) =>
      prev.section === 'diagnostics' && prev.category === category
        ? prev
        : { section: 'diagnostics', category },
    );
    setLocationHash(targetHash, 'replace');
  }, []);

  useQuery('health', (signal) => client.getHealth(signal), {
    staleTimeMs: 15_000,
    onSuccess: setHealth,
  });

  useEffect(() => {
    if (setupState !== 'checking') {
      return;
    }
    const controller = new AbortController();
    setSetupCheckError(null);
    client
      .getSetupStatus(controller.signal)
      .then(async (status) => {
        if (controller.signal.aborted) {
          return;
        }
        if (!status.initialized) {
          setSetupState('setup');
          return;
        }
        // Probe same-origin HttpOnly goby_session cookie so admins stay signed in
        // across reloads and share sessions with the / Player SPA.
        const restored = await client.restoreSession(controller.signal);
        if (controller.signal.aborted) {
          return;
        }
        if (restored) {
          setUser(restored);
        }
        setSetupState('ready');
      })
      .catch((err: unknown) => {
        if (!controller.signal.aborted) {
          setSetupCheckError(
            err instanceof Error ? err.message : 'Unable to query server setup status.',
          );
        }
      });
    return () => controller.abort();
  }, [client, setupState, setupCheckNonce]);

  const handleAuthenticated = useCallback(
    (session: LoginResponse | InitializeSetupResponse) => {
      queryCache.clear();
      setSetupState('ready');
      setUser(session.user);
      setAuthNotice(null);
      const initializedWithLibrary =
        'library' in session && session.library !== undefined && session.library !== null;
      const rawHash = window.location.hash;
      const target: AdminRoute =
        initializedWithLibrary && (!rawHash || rawHash === '#' || rawHash === '#/')
          ? { section: 'libraries' }
          : parseAdminRoute(rawHash);
      setRoute(target);
      const canonicalHash = formatAdminHash(target.section, {
        itemId: target.itemId,
        category: target.category,
      });
      setLocationHash(canonicalHash, 'replace');
    },
    [queryCache],
  );

  const handleAlreadyInitialized = useCallback(() => {
    setSetupState('ready');
    setAuthNotice('Server is already initialized. Please sign in with an administrator account.');
  }, []);

  const handleUnauthorized = useCallback(() => {
    client.clearSession();
    queryCache.clear();
    setUser(null);
    setSetupState('ready');
    setAuthNotice('Your administrator session expired or was revoked. Please sign in again.');
  }, [client, queryCache]);

  unauthorizedRef.current = handleUnauthorized;

  const handleLogout = useCallback(() => {
    void client
      .logout()
      .catch(() => {})
      .finally(() => {
        queryCache.clear();
        setUser(null);
        setSetupState('ready');
        setAuthNotice('Signed out. In-memory credentials cleared.');
      });
  }, [client, queryCache]);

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

  // Connect live /api/v1/events SSE stream while an admin session is active in memory
  // and bridge directly into QueryCache invalidation.
  useEffect(() => {
    if (!authenticated) {
      setRealtimeStatus('disconnected');
      return;
    }

    const rt = new RealtimeEventClient({
      getUrl: () => client.getEventsUrl(),
      onStatusChange: setRealtimeStatus,
      onSessionRevoked: handleUnauthorized,
      onReconnect: () => {
        queryCache.invalidateMany(ADMIN_RECONNECT_INVALIDATION_KEYS);
      },
    });
    const unbind = bindRealtimeInvalidation(
      queryCache,
      rt,
      {
        catalog_changed: ['libraries', 'diagnostics', 'overview'],
        jobs_changed: (event) => {
          const reason = (event.reason ?? '').toLowerCase();
          if (
            reason === 'completed' ||
            reason === 'failed' ||
            reason === 'canceled' ||
            reason === 'cancelled'
          ) {
            return ['jobs', 'libraries', 'diagnostics'];
          }
          return ['jobs'];
        },
        live_sessions_changed: ['playback', 'overview'],
        playstate_changed: ['playback', 'overview'],
      },
      { debounceMs: 300 },
    );
    rt.start();

    return () => {
      unbind();
      rt.stop();
    };
  }, [client, authenticated, queryCache, handleUnauthorized]);

  // Global Cmd+K / Ctrl+K shortcut for quick admin navigation.
  useEffect(() => {
    if (!authenticated) return;
    const onKeyDown = (event: KeyboardEvent) => {
      if ((event.metaKey || event.ctrlKey) && event.key.toLowerCase() === 'k') {
        event.preventDefault();
        setCommandPaletteOpen((v) => !v);
      }
    };
    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  }, [authenticated]);

  // Shared cached queries power both sidebar status badges and page views with zero duplicate fetches.
  const activePlaybackQuery = useQuery(
    authenticated ? (['playback', 'active'] as const) : null,
    (signal) => client.listActivePlayback(signal),
    { staleTimeMs: 10_000 },
  );
  const diagSummaryQuery = useQuery(
    authenticated ? (['diagnostics', 'summary'] as const) : null,
    (signal) => client.getMediaDiagnostics({ limit: 1 }, signal),
    { staleTimeMs: 15_000 },
  );
  const librariesQuery = useQuery(
    authenticated ? 'libraries' : null,
    (signal) => client.listLibraries(signal),
    { staleTimeMs: 30_000 },
  );
  const jobsSummaryQuery = useQuery(
    authenticated ? (['jobs', 'summary'] as const) : null,
    (signal) => client.listJobs({ limit: 50 }, signal),
    { staleTimeMs: 10_000 },
  );

  const activeStreamCount = activePlaybackQuery.data?.streams?.length ?? 0;
  const diagSummary = diagSummaryQuery.data?.summary;
  const healthIssueCount = diagSummary
    ? (diagSummary.unmatched_items ?? 0) +
      (diagSummary.missing_assets ?? 0) +
      (diagSummary.probe_failed_assets ?? 0)
    : 0;
  const paletteLibraries = librariesQuery.data?.libraries ?? [];
  const activeJobCount = useMemo(
    () =>
      (jobsSummaryQuery.data?.jobs ?? []).filter(
        (j) => j.state === 'running' || j.state === 'queued',
      ).length,
    [jobsSummaryQuery.data],
  );

  const handleExecuteCommand = useCallback(
    (action: CommandAction) => {
      if (action.kind === 'section') {
        handleSelectSection(action.section);
      } else if (action.kind === 'diagnostics') {
        handleNavigateToDiagnostics(action.category);
      } else if (action.kind === 'metadata_item') {
        handleNavigateToMetadata(action.itemId);
      } else if (action.kind === 'open_failed_jobs') {
        setLibrariesInitialTab('jobs');
        setLibrariesInitialJobFilter('failed');
        setRoute({ section: 'libraries' });
        setLocationHash(formatAdminHash('libraries'), 'push');
      } else if (action.kind === 'scan_library') {
        handleSelectSection('libraries');
        void client
          .enqueueLibraryScan(action.libraryId, { force: false })
          .then(() => {
            queryCache.invalidateMany(['libraries', 'jobs']);
          })
          .catch(() => undefined);
      } else if (action.kind === 'toggle_theme') {
        handleToggleTheme();
      }
    },
    [
      client,
      queryCache,
      handleSelectSection,
      handleNavigateToDiagnostics,
      handleNavigateToMetadata,
      handleToggleTheme,
    ],
  );

  if (!authenticated || !user) {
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
        <ErrorBoundary fallback={renderAdminErrorFallback}>
          <Suspense fallback={pageFallback}>
            <SetupPage
              client={client}
              health={health}
              onInitialized={handleAuthenticated}
              onAlreadyInitialized={handleAlreadyInitialized}
            />
          </Suspense>
        </ErrorBoundary>
      );
    }

    return (
      <ErrorBoundary fallback={renderAdminErrorFallback}>
        <LoginPage
          client={client}
          health={health}
          notice={authNotice}
          onAuthenticated={handleAuthenticated}
        />
      </ErrorBoundary>
    );
  }

  const section = route.section;

  return (
    <ErrorBoundary fallback={renderAdminErrorFallback}>
      <ToastProvider>
        <Layout
          section={section}
          onSelectSection={handleSelectSection}
          onOpenCommandPalette={() => setCommandPaletteOpen(true)}
          badges={{
            activeStreams: activeStreamCount,
            healthIssues: healthIssueCount,
            activeJobs: activeJobCount,
          }}
          user={user}
          health={health}
          realtimeStatus={realtimeStatus}
          theme={theme}
          onToggleTheme={handleToggleTheme}
          onLogout={handleLogout}
        >
          <CommandPalette
            open={commandPaletteOpen}
            theme={theme}
            client={client}
            libraries={paletteLibraries}
            onClose={() => setCommandPaletteOpen(false)}
            onExecute={handleExecuteCommand}
          />
          <Suspense fallback={pageFallback}>
            {section === 'overview' && (
              <OverviewPage
                client={client}
                realtimeStatus={realtimeStatus}
                onHealthUpdate={setHealth}
                onOpenSection={handleSelectSection}
                onOpenDiagnostics={handleNavigateToDiagnostics}
              />
            )}
            {section === 'users' && (
              <UsersPage client={client} currentUserId={user.id} />
            )}
            {section === 'libraries' && (
              <LibrariesPage
                client={client}
                realtimeStatus={realtimeStatus}
                initialTab={librariesInitialTab}
                initialJobStateFilter={librariesInitialJobFilter}
              />
            )}
            {section === 'metadata' && (
              <MetadataPage
                client={client}
                initialItemId={route.itemId}
                onItemLoaded={handleSyncMetadataHash}
              />
            )}
            {section === 'diagnostics' && (
              <DiagnosticsPage
                client={client}
                initialCategory={route.category}
                onCategoryChange={handleSyncDiagnosticsHash}
                onOpenLibraries={() => handleSelectSection('libraries')}
                realtimeStatus={realtimeStatus}
                onOpenMetadata={handleNavigateToMetadata}
              />
            )}
            {section === 'playback' && (
              <PlaybackPage
                client={client}
                realtimeStatus={realtimeStatus}
                onInspectItem={handleNavigateToMetadata}
              />
            )}
          </Suspense>
        </Layout>
      </ToastProvider>
    </ErrorBoundary>
  );
}
