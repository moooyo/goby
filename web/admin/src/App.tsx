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
import { AdminApiError, AdminClient } from './api/adminClient';
import type {
  HealthResponse,
  InitializeSetupResponse,
  JobState,
  LoginResponse,
  User,
} from './api/adminClient';
import gobyIcon from './assets/goby.svg';
import { CommandPalette } from './components/CommandPalette';
import { Layout, type PendingAttentionItem } from './components/Layout';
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
  <div className="auth-page">
    <div className="auth-glow" aria-hidden="true" />
    <div className="auth-card">
      <div className="alert alert-err" role="alert">
        管理控制台渲染时出现异常，请重新加载页面。
      </div>
      <div className="action-row">
        <button type="button" className="btn btn-primary" onClick={reload}>
          重新加载
        </button>
      </div>
    </div>
  </div>
);

const pageFallback = (
  <div className="login-meta-row" role="status" style={{ padding: '16px 20px' }}>
    <span className="status-dot is-idle" />
    <span>正在加载页面…</span>
  </div>
);

type SetupState = 'checking' | 'setup' | 'ready';

const THEME_PREF_KEY = 'goby_admin_theme';
const THEME_META_COLOR: Readonly<Record<'dark' | 'light', string>> = {
  dark: '#0c0c0d',
  light: '#f3f2ee',
};
const ADMIN_RECONNECT_INVALIDATION_KEYS = [
  'auth',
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
  const [sseReconnectNonce, setSseReconnectNonce] = useState(0);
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
    const meta = document.querySelector<HTMLMetaElement>('meta[name="theme-color"]');
    if (meta) {
      meta.content = THEME_META_COLOR[theme];
    }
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

  const handleOpenFailedJobs = useCallback(() => {
    setLibrariesInitialTab('jobs');
    setLibrariesInitialJobFilter('failed');
    setRoute({ section: 'libraries' });
    setLocationHash(formatAdminHash('libraries'), 'push');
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

  const healthQuery = useQuery('health', (signal) => client.getHealth(signal), {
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
            err instanceof Error ? err.message : '无法读取服务器初始化状态。',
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
    setAuthNotice('服务器已完成初始化，请使用管理员账户登录。');
  }, []);

  const handleSessionInvalidated = useCallback(
    (notice?: string) => {
      client.clearSession();
      queryCache.clear();
      setUser(null);
      setSetupState('ready');
      setAuthNotice(notice ?? '会话已失效，请重新登录。');
    },
    [client, queryCache],
  );

  const handleUnauthorized = useCallback(() => {
    if (!client.hasSession()) {
      return;
    }
    handleSessionInvalidated('会话已失效，请重新登录。');
  }, [client, handleSessionInvalidated]);

  unauthorizedRef.current = handleUnauthorized;

  const handleLogout = useCallback(() => {
    queryCache.clear();
    setUser(null);
    setSetupState('ready');
    setAuthNotice('已安全退出登录。');
    void client.logout().catch(() => {});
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
    let active = true;
    const policyController = new AbortController();

    const rt = new RealtimeEventClient({
      getUrl: () => client.getEventsUrl(),
      onStatusChange: setRealtimeStatus,
      onSessionRevoked: (reason) => {
        if (!active || !client.hasSession()) {
          return;
        }
        // Non-revoking policy edits (bitrate, library grants) emit policy_updated;
        // refresh /api/v1/auth/me and only sign out if admin privileges were lost.
        if (reason === 'policy_updated') {
          void client
            .getMe(policyController.signal, { suppressUnauthorized: true })
            .then((me) => {
              if (!active || policyController.signal.aborted) return;
              if (me.user.role !== 'admin') {
                handleSessionInvalidated('会话已失效，请重新登录。');
                return;
              }
              setUser(me.user);
              queryCache.invalidateMany(ADMIN_RECONNECT_INVALIDATION_KEYS);
              setSseReconnectNonce((n) => n + 1);
            })
            .catch((err: unknown) => {
              if (!active || policyController.signal.aborted) return;
              if (err instanceof AdminApiError && (err.status === 401 || err.status === 403)) {
                handleSessionInvalidated('会话已失效，请重新登录。');
              }
            });
          return;
        }
        handleUnauthorized();
      },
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
      active = false;
      policyController.abort();
      unbind();
      rt.stop();
    };
  }, [client, authenticated, queryCache, handleSessionInvalidated, handleUnauthorized, sseReconnectNonce]);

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

  // Shared cached queries power sidebar status badges, topbar attention items, and page views.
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
  const allJobs = jobsSummaryQuery.data?.jobs ?? [];
  const activeJobCount = useMemo(
    () => allJobs.filter((j) => j.state === 'running' || j.state === 'queued').length,
    [allJobs],
  );
  const failedJobs = useMemo(
    () => allJobs.filter((j) => j.state === 'failed'),
    [allJobs],
  );

  const dataUpdatedAt = useMemo(() => {
    const timestamps = [
      healthQuery.updatedAt,
      diagSummaryQuery.updatedAt,
      librariesQuery.updatedAt,
      jobsSummaryQuery.updatedAt,
      activePlaybackQuery.updatedAt,
    ].filter((t) => t > 0);
    return timestamps.length > 0 ? Math.max(...timestamps) : null;
  }, [
    healthQuery.updatedAt,
    diagSummaryQuery.updatedAt,
    librariesQuery.updatedAt,
    jobsSummaryQuery.updatedAt,
    activePlaybackQuery.updatedAt,
  ]);

  const pendingItems = useMemo<PendingAttentionItem[]>(() => {
    const items: PendingAttentionItem[] = [];
    if (healthQuery.error || (health && health.status !== 'ok')) {
      items.push({
        id: 'attn:health',
        severity: 'err',
        title: '服务器状态异常',
        detail: healthQuery.error
          ? '最近一次状态检查失败，请确认服务是否正常运行。'
          : `节点 ${health?.node_id ?? ''} 返回异常状态，建议立即排查。`,
        onAction: () => handleSelectSection('overview'),
      });
    }
    const missingAssets = diagSummary?.missing_assets ?? 0;
    if (missingAssets > 0) {
      items.push({
        id: 'attn:missing_files',
        severity: 'err',
        title: `${missingAssets} 个媒体文件缺失`,
        detail: '部分条目的存储路径已无法读取或被移除。',
        onAction: () => handleNavigateToDiagnostics('missing_files'),
      });
    }
    if (failedJobs.length > 0) {
      const latest = failedJobs[0];
      items.push({
        id: 'attn:failed_jobs',
        severity: 'warn',
        title: `${failedJobs.length} 个后台任务运行失败`,
        detail: latest?.last_error
          ? `最近错误：${latest.last_error}`
          : '查看任务队列了解失败原因并按需重试。',
        onAction: handleOpenFailedJobs,
      });
    }
    const probeFailed = diagSummary?.probe_failed_assets ?? 0;
    if (probeFailed > 0) {
      items.push({
        id: 'attn:probe_failed',
        severity: 'warn',
        title: `${probeFailed} 个媒体文件探测失败`,
        detail: '未能读取视频或音频流信息，可在媒体健康中重新探测。',
        onAction: () => handleNavigateToDiagnostics('probe_failed'),
      });
    }
    const unmatchedItems = diagSummary?.unmatched_items ?? 0;
    if (unmatchedItems > 0) {
      items.push({
        id: 'attn:unmatched',
        severity: 'warn',
        title: `${unmatchedItems} 个条目尚未匹配元数据`,
        detail: '缺少外部元数据标识，可前往媒体健康批量识别。',
        onAction: () => handleNavigateToDiagnostics('unmatched'),
      });
    }
    return items;
  }, [
    health,
    healthQuery.error,
    diagSummary,
    failedJobs,
    handleSelectSection,
    handleNavigateToDiagnostics,
    handleOpenFailedJobs,
  ]);

  const handleRefreshPending = useCallback(() => {
    queryCache.invalidateMany(['health', 'diagnostics', 'jobs']);
  }, [queryCache]);

  const handleExecuteCommand = useCallback(
    (action: CommandAction) => {
      if (action.kind === 'section') {
        handleSelectSection(action.section);
      } else if (action.kind === 'diagnostics') {
        handleNavigateToDiagnostics(action.category);
      } else if (action.kind === 'metadata_item') {
        handleNavigateToMetadata(action.itemId);
      } else if (action.kind === 'open_failed_jobs') {
        handleOpenFailedJobs();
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
      } else if (action.kind === 'logout') {
        handleLogout();
      }
    },
    [
      client,
      queryCache,
      handleSelectSection,
      handleOpenFailedJobs,
      handleNavigateToDiagnostics,
      handleNavigateToMetadata,
      handleToggleTheme,
      handleLogout,
    ],
  );

  if (!authenticated || !user) {
    if (setupState === 'checking') {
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

          <section className="auth-card" aria-labelledby="checking-title">
            <div>
              <h1 id="checking-title" className="auth-title">
                Goby 服务器管理
              </h1>
              <p className="auth-sub">
                {setupCheckError ? '无法验证服务器初始化状态' : '正在检查服务器初始化状态…'}
              </p>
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
                    重试检查
                  </button>
                  <button
                    type="button"
                    className="btn btn-ghost"
                    onClick={() => setSetupState('ready')}
                  >
                    前往登录
                  </button>
                </div>
              </>
            ) : (
              <div className="login-meta-row" role="status">
                <span className="status-dot is-idle" />
                <span>正在连接服务器…</span>
              </div>
            )}
          </section>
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
              theme={theme}
              onToggleTheme={handleToggleTheme}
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
          theme={theme}
          onToggleTheme={handleToggleTheme}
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
          pendingItems={pendingItems}
          onRefreshPending={handleRefreshPending}
          dataUpdatedAt={dataUpdatedAt}
          healthError={Boolean(healthQuery.error)}
          healthUpdatedAt={healthQuery.updatedAt || null}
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
            onLogout={handleLogout}
          />
          <ErrorBoundary key={section} fallback={renderAdminErrorFallback}>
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
                <UsersPage
                  client={client}
                  currentUserId={user.id}
                  onSessionInvalidated={handleSessionInvalidated}
                />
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
          </ErrorBoundary>
        </Layout>
      </ToastProvider>
    </ErrorBoundary>
  );
}
