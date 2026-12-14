import {
  Component,
  Suspense,
  lazy,
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
  type ReactNode,
} from 'react';
import {
  api,
  type ItemSummary,
  type LibraryView,
  type PlayerAuthSession,
} from './lib/api.ts';
import { RealtimeEventClient } from './lib/events.ts';
import { parseUserPrefs, toUiPrefsPatch, type UserPlaybackPrefs } from './lib/preferences.ts';
import {
  appendToQueue,
  EMPTY_AUDIO_QUEUE,
  setQueueAndPlay,
  type AudioQueueState,
} from './lib/audioQueue.ts';
import {
  parseItemSeasonQuery,
  ScrollPositionCache,
  serializeItemSeasonQuery,
} from './lib/routeQuery.ts';
import { Icon } from './components/Icons';

const MusicPlayerBar = lazy(() =>
  import('./components/MusicPlayerBar').then((m) => ({ default: m.MusicPlayerBar })),
);
const LoginPage = lazy(() =>
  import('./pages/LoginPage').then((m) => ({ default: m.LoginPage })),
);
const HomePage = lazy(() =>
  import('./pages/HomePage').then((m) => ({ default: m.HomePage })),
);
const LibraryPage = lazy(() =>
  import('./pages/LibraryPage').then((m) => ({ default: m.LibraryPage })),
);
const DetailPage = lazy(() =>
  import('./pages/DetailPage').then((m) => ({ default: m.DetailPage })),
);
const SearchPage = lazy(() =>
  import('./pages/SearchPage').then((m) => ({ default: m.SearchPage })),
);
const PlayerPage = lazy(() =>
  import('./pages/PlayerPage').then((m) => ({ default: m.PlayerPage })),
);
const CollectionsPage = lazy(() =>
  import('./pages/CollectionsPage').then((m) => ({ default: m.CollectionsPage })),
);
const SettingsPage = lazy(() =>
  import('./pages/SettingsPage').then((m) => ({ default: m.SettingsPage })),
);

function RouteLoadingFallback({ fullScreen = false }: { fullScreen?: boolean }) {
  if (fullScreen) {
    return (
      <section className="player-shell" aria-busy="true" aria-label="Loading player">
        <div className="page-state">
          <span className="spinner" />
        </div>
      </section>
    );
  }
  return (
    <section className="page-state" aria-busy="true" aria-label="Loading page">
      <span className="spinner" />
    </section>
  );
}

type Route =
  | { page: 'home' }
  | { page: 'library'; id: number; query?: string }
  | { page: 'collections'; id?: number }
  | { page: 'item'; id: number; seasonId?: number }
  | { page: 'search'; query?: string }
  | { page: 'settings' }
  | { page: 'play'; id: number; restart?: boolean; assetId?: number; versionId?: number };

function parsePositiveId(raw: string | undefined): number | null {
  if (!raw) return null;
  const parsed = Number.parseInt(raw, 10);
  return Number.isSafeInteger(parsed) && parsed > 0 ? parsed : null;
}

function readRoute(): Route {
  const rawHash = location.hash.replace(/^#\/?/, '');
  const qIdx = rawHash.indexOf('?');
  const pathPart = qIdx >= 0 ? rawHash.slice(0, qIdx) : rawHash;
  const queryPart = qIdx >= 0 ? rawHash.slice(qIdx + 1) : '';
  const parts = pathPart.split('/').filter(Boolean);
  const [page, rawId, flag] = parts;
  const params = queryPart ? new URLSearchParams(queryPart) : null;
  if (page === 'library') {
    const id = parsePositiveId(rawId);
    if (id) return queryPart ? { page: 'library', id, query: queryPart } : { page: 'library', id };
  }
  if (page === 'collections') {
    const id = parsePositiveId(rawId);
    return id ? { page: 'collections', id } : { page: 'collections' };
  }
  if (page === 'item') {
    const id = parsePositiveId(rawId);
    const seasonId = parseItemSeasonQuery(queryPart);
    if (id) return seasonId ? { page: 'item', id, seasonId } : { page: 'item', id };
  }
  if (page === 'play') {
    const id = parsePositiveId(rawId);
    const assetId = parsePositiveId(params?.get('asset') ?? undefined) ?? undefined;
    const versionId = assetId ? undefined : parsePositiveId(params?.get('version') ?? undefined) ?? undefined;
    if (id) return { page: 'play', id, restart: flag === 'restart', assetId, versionId };
  }
  if (page === 'search') {
    return queryPart ? { page: 'search', query: queryPart } : { page: 'search' };
  }
  if (page === 'settings') {
    return { page: 'settings' };
  }
  return { page: 'home' };
}

function routeToHash(route: Route): string {
  switch (route.page) {
    case 'home':
      return '#/home';
    case 'library':
      return route.query ? `#/library/${route.id}?${route.query}` : `#/library/${route.id}`;
    case 'collections':
      return route.id ? `#/collections/${route.id}` : '#/collections';
    case 'item': {
      const q = serializeItemSeasonQuery(route.seasonId);
      return q ? `#/item/${route.id}?${q}` : `#/item/${route.id}`;
    }
    case 'search':
      return route.query ? `#/search?${route.query}` : '#/search';
    case 'settings':
      return '#/settings';
    case 'play': {
      const base = `#/play/${route.id}${route.restart ? '/restart' : ''}`;
      return route.assetId ? `${base}?asset=${route.assetId}` : route.versionId ? `${base}?version=${route.versionId}` : base;
    }
  }
}

class ErrorBoundary extends Component<{ children: ReactNode }, { failed: boolean }> {
  state = { failed: false };

  static getDerivedStateFromError() {
    return { failed: true };
  }

  render() {
    if (this.state.failed) {
      return (
        <section className="page-state">
          <p className="alert alert--error" role="alert">
            Something went wrong while rendering the player.
          </p>
          <button type="button" className="btn btn--primary" onClick={() => location.reload()}>
            Reload
          </button>
        </section>
      );
    }
    return this.props.children;
  }
}

export function App() {
  const [session, setSession] = useState<PlayerAuthSession | null>(() => api.getSession());
  const [route, setRoute] = useState<Route>(readRoute);
  const [views, setViews] = useState<LibraryView[]>([]);
  const [revision, setRevision] = useState(0);
  const [toast, setToast] = useState('');
  const [audioQueue, setAudioQueue] = useState<AudioQueueState>(EMPTY_AUDIO_QUEUE);
  const routePageRef = useRef<Route['page']>(route.page);
  routePageRef.current = route.page;
  const scrollCacheRef = useRef<ScrollPositionCache>(new ScrollPositionCache(50));
  const currentHashRef = useRef<string>(location.hash || routeToHash(route));
  const restoringScrollRef = useRef<boolean>(false);
  const cancelScrollRestoreRef = useRef<(() => void) | null>(null);

  const cancelPendingScrollRestore = useCallback(() => {
    if (cancelScrollRestoreRef.current) {
      cancelScrollRestoreRef.current();
      cancelScrollRestoreRef.current = null;
    }
    restoringScrollRef.current = false;
  }, []);

  const restoreScrollPosition = useCallback(
    (targetY: number) => {
      cancelPendingScrollRestore();
      if (targetY <= 0) {
        const rafId = window.requestAnimationFrame(() => {
          window.scrollTo(0, 0);
        });
        cancelScrollRestoreRef.current = () => window.cancelAnimationFrame(rafId);
        return;
      }

      restoringScrollRef.current = true;
      let cancelled = false;
      let rafId: number | null = null;
      let timerId: number | null = null;
      let attempts = 0;
      const maxAttempts = 20;

      const finish = () => {
        if (cancelled) return;
        cancelled = true;
        restoringScrollRef.current = false;
        if (rafId !== null) window.cancelAnimationFrame(rafId);
        if (timerId !== null) window.clearTimeout(timerId);
        window.removeEventListener('wheel', finish);
        window.removeEventListener('touchstart', finish);
        window.removeEventListener('pointerdown', finish);
        window.removeEventListener('keydown', finish);
        if (cancelScrollRestoreRef.current === finish) {
          cancelScrollRestoreRef.current = null;
        }
      };

      const attemptRestore = () => {
        if (cancelled) return;
        attempts += 1;
        window.scrollTo(0, targetY);
        const maxScrollable = Math.max(
          0,
          document.documentElement.scrollHeight - window.innerHeight,
        );
        const reachedTarget = Math.abs(window.scrollY - targetY) <= 2;
        if (reachedTarget || (maxScrollable >= targetY && attempts >= 2) || attempts >= maxAttempts) {
          finish();
          return;
        }
        timerId = window.setTimeout(() => {
          timerId = null;
          rafId = window.requestAnimationFrame(attemptRestore);
        }, 60);
      };

      window.addEventListener('wheel', finish, { passive: true });
      window.addEventListener('touchstart', finish, { passive: true });
      window.addEventListener('pointerdown', finish, { passive: true });
      window.addEventListener('keydown', finish, { passive: true });
      cancelScrollRestoreRef.current = finish;
      rafId = window.requestAnimationFrame(attemptRestore);
    },
    [cancelPendingScrollRestore],
  );

  const notify = useCallback((message: string) => setToast(message), []);
  const bumpRevision = useCallback(() => setRevision((v) => v + 1), []);
  const userPrefs = useMemo<UserPlaybackPrefs>(
    () => parseUserPrefs(session?.user.ui_prefs as Record<string, unknown> | undefined),
    [session?.user.ui_prefs],
  );
  const updateUserPrefs = useCallback(async (patch: Partial<UserPlaybackPrefs>) => {
    await api.updatePreferences(toUiPrefsPatch(patch));
  }, []);

  const navigate = useCallback(
    (next: Route) => {
      cancelPendingScrollRestore();
      scrollCacheRef.current.save(currentHashRef.current, window.scrollY);
      const hash = routeToHash(next);
      if (location.hash !== hash) {
        history.pushState({ goby: true }, '', hash);
      }
      currentHashRef.current = hash;
      setRoute(next);
      window.scrollTo(0, 0);
    },
    [cancelPendingScrollRestore],
  );

  const replaceLibraryQuery = useCallback((libraryId: number, query: string) => {
    const nextHash = routeToHash({ page: 'library', id: libraryId, query: query || undefined });
    if (location.hash !== nextHash) {
      history.replaceState(history.state ?? { goby: true }, '', nextHash);
      currentHashRef.current = nextHash;
      scrollCacheRef.current.save(nextHash, window.scrollY);
    }
  }, []);

  const replaceSearchQuery = useCallback((query: string) => {
    const nextHash = routeToHash({ page: 'search', query: query || undefined });
    if (location.hash !== nextHash) {
      history.replaceState(history.state ?? { goby: true }, '', nextHash);
      currentHashRef.current = nextHash;
      scrollCacheRef.current.save(nextHash, window.scrollY);
    }
  }, []);

  const replaceItemSeason = useCallback((itemId: number, seasonId: number | null) => {
    const nextHash = routeToHash({
      page: 'item',
      id: itemId,
      seasonId: seasonId ?? undefined,
    });
    if (location.hash !== nextHash) {
      history.replaceState(history.state ?? { goby: true }, '', nextHash);
      currentHashRef.current = nextHash;
      scrollCacheRef.current.save(nextHash, window.scrollY);
    }
  }, []);

  const goBack = useCallback(() => {
    if (history.state?.goby) {
      history.back();
    } else {
      navigate({ page: 'home' });
    }
  }, [navigate]);

  useEffect(() => {
    const onScroll = () => {
      if (restoringScrollRef.current || routePageRef.current === 'play') return;
      scrollCacheRef.current.save(currentHashRef.current, window.scrollY);
    };
    window.addEventListener('scroll', onScroll, { passive: true });
    return () => window.removeEventListener('scroll', onScroll);
  }, []);

  useEffect(() => {
    const onPopState = () => {
      const nextRoute = readRoute();
      const nextHash = location.hash || routeToHash(nextRoute);
      currentHashRef.current = nextHash;
      setRoute(nextRoute);
      if (nextRoute.page === 'play') {
        cancelPendingScrollRestore();
        return;
      }
      const savedY = scrollCacheRef.current.get(nextHash);
      if (savedY !== undefined) {
        restoreScrollPosition(savedY);
      } else {
        cancelPendingScrollRestore();
      }
    };
    window.addEventListener('popstate', onPopState);
    return () => {
      window.removeEventListener('popstate', onPopState);
      cancelPendingScrollRestore();
    };
  }, [cancelPendingScrollRestore, restoreScrollPosition]);

  useEffect(() => {
    const syncSession = () => {
      setSession(api.getSession());
    };
    window.addEventListener('goby:session', syncSession);
    return () => window.removeEventListener('goby:session', syncSession);
  }, []);

  // Validate stored session on startup via GET /api/v1/auth/me.
  useEffect(() => {
    if (!session) return;
    const controller = new AbortController();
    api
      .getMe(controller.signal)
      .then((me) => {
        setSession((prev) =>
          prev
            ? {
                ...prev,
                sessionId: me.session_id,
                user: me.user,
              }
            : prev,
        );
      })
      .catch(() => {
        // 401 is automatically cleared by the SDK unauthorized handler.
      });
    return () => controller.abort();
  }, [session?.token]);

  // Hydrate top-nav library views when reloading directly on non-home routes.
  useEffect(() => {
    if (!session) {
      setViews([]);
      return;
    }
    if (views.length > 0 || route.page === 'home') return;
    const controller = new AbortController();
    api
      .getHome(1, controller.signal)
      .then((res) => {
        if (!controller.signal.aborted && res.views && res.views.length > 0) {
          setViews(res.views);
        }
      })
      .catch(() => {
        // Non-fatal: HomePage also hydrates views when visited.
      });
    return () => controller.abort();
  }, [session?.token, views.length, route.page]);

  // Subscribe to native /api/v1/events WebSocket for real-time catalog, playstate,
  // and session revocation synchronization across tabs and devices.
  useEffect(() => {
    if (!session?.token) return;
    let refreshTimer: number | null = null;
    let pendingViewsRefresh = false;
    let viewsAbort: AbortController | null = null;

    const scheduleRefresh = (refreshViews: boolean) => {
      if (refreshViews) {
        pendingViewsRefresh = true;
      }
      if (refreshTimer !== null) return;
      refreshTimer = window.setTimeout(() => {
        refreshTimer = null;
        const shouldRefreshViews = pendingViewsRefresh;
        pendingViewsRefresh = false;

        if (routePageRef.current !== 'play') {
          bumpRevision();
        }
        if (shouldRefreshViews && routePageRef.current !== 'home') {
          viewsAbort?.abort();
          viewsAbort = new AbortController();
          api
            .getHome(1, viewsAbort.signal)
            .then((res) => {
              if (!viewsAbort?.signal.aborted && res.views) {
                setViews(res.views);
              }
            })
            .catch(() => {
              // Non-fatal: views refresh again on next Home visit.
            });
        }
      }, 350);
    };

    const client = new RealtimeEventClient({
      getUrl: () => api.getEventsWebSocketUrl(),
      onEvent: (event) => {
        if (event.type === 'catalog_changed') {
          scheduleRefresh(true);
        } else if (event.type === 'playstate_changed') {
          if (routePageRef.current !== 'play') {
            scheduleRefresh(false);
          }
        }
      },
      onSessionRevoked: () => {
        api.clearSession();
        notify('Your session was signed out.');
      },
    });
    client.start();

    return () => {
      client.stop();
      if (refreshTimer !== null) {
        window.clearTimeout(refreshTimer);
      }
      viewsAbort?.abort();
    };
  }, [session?.token, bumpRevision, notify]);

  // Auto-dismiss toast notifications.
  useEffect(() => {
    if (!toast) return;
    const timer = setTimeout(() => setToast(''), 3500);
    return () => clearTimeout(timer);
  }, [toast]);

  // Global "/" shortcut to jump to Search outside the video player.
  useEffect(() => {
    const onKeyDown = (event: KeyboardEvent) => {
      if (
        event.key === '/' &&
        route.page !== 'play' &&
        !(event.target as HTMLElement | null)?.closest('input,textarea,select,[contenteditable]')
      ) {
        event.preventDefault();
        navigate({ page: 'search' });
      }
    };
    document.addEventListener('keydown', onKeyDown);
    return () => document.removeEventListener('keydown', onKeyDown);
  }, [navigate, route.page]);

  const handleLogout = useCallback(async () => {
    try {
      await api.logout();
    } finally {
      setSession(null);
      setViews([]);
      setAudioQueue(EMPTY_AUDIO_QUEUE);
      setRoute({ page: 'home' });
      currentHashRef.current = '#/home';
      history.replaceState({}, '', '#/home');
    }
  }, []);

  const openLibrary = useCallback(
    (library: LibraryView) => {
      navigate({ page: 'library', id: library.id });
    },
    [navigate],
  );

  const openItem = useCallback(
    (item: ItemSummary) => {
      navigate({ page: 'item', id: item.id });
    },
    [navigate],
  );

  const playTracks = useCallback(
    (tracks: readonly ItemSummary[], startIndex = 0) => {
      if (tracks.length === 0) return;
      setAudioQueue((prev) => setQueueAndPlay(prev, tracks, startIndex));
    },
    [],
  );

  const enqueueTrack = useCallback(
    (track: ItemSummary) => {
      setAudioQueue((prev) => appendToQueue(prev, [track]));
      notify(`Queued "${track.title}".`);
    },
    [notify],
  );

  const playSummary = useCallback(
    (item: ItemSummary, restart = false) => {
      if (item.kind === 'track') {
        playTracks([item], 0);
        return;
      }
      if (item.kind === 'series' || item.kind === 'season' || item.kind === 'album') {
        navigate({ page: 'item', id: item.id });
        return;
      }
      navigate({ page: 'play', id: item.id, restart });
    },
    [navigate, playTracks],
  );

  const playById = useCallback(
    (itemId: number, restart = false, assetId?: number, versionId?: number) => {
      navigate({ page: 'play', id: itemId, restart, assetId, versionId });
    },
    [navigate],
  );

  if (!session) {
    return (
      <ErrorBoundary>
        <Suspense fallback={<RouteLoadingFallback />}>
          <LoginPage
            onAuthenticated={(next) => {
              setSession(next);
              navigate({ page: 'home' });
            }}
          />
        </Suspense>
        {toast && (
          <div className="toast" role="status">
            {toast}
          </div>
        )}
      </ErrorBoundary>
    );
  }

  const activeLibrary =
    route.page === 'library' ? views.find((v) => v.id === route.id) : undefined;
  const hasVisibleMusicBar = audioQueue.items.length > 0 && route.page !== 'play';

  return (
    <ErrorBoundary>
      {route.page !== 'play' && (
        <header className="topbar">
          <div className="topbar__inner">
            <button
              type="button"
              className="brand-btn"
              onClick={() => navigate({ page: 'home' })}
            >
              <span className="brand-btn__mark">
                <Icon name="play" size={16} />
              </span>
              <strong>Goby</strong>
            </button>

            <nav className="topnav" aria-label="Primary navigation">
              <button
                type="button"
                className={`topnav__link ${route.page === 'home' ? 'is-active' : ''}`}
                onClick={() => navigate({ page: 'home' })}
              >
                <Icon name="home" size={16} />
                <span>Home</span>
              </button>

              {views.map((view) => (
                <button
                  key={view.id}
                  type="button"
                  className={`topnav__link ${
                    route.page === 'library' && route.id === view.id ? 'is-active' : ''
                  }`}
                  onClick={() => openLibrary(view)}
                >
                  <span>{view.name}</span>
                </button>
              ))}

              <button
                type="button"
                className={`topnav__link ${route.page === 'collections' ? 'is-active' : ''}`}
                onClick={() => navigate({ page: 'collections' })}
              >
                <Icon name="collections" size={16} />
                <span>Collections</span>
              </button>
            </nav>

            <div className="topbar__tools">
              <button
                type="button"
                className={`btn btn--ghost btn--icon ${route.page === 'search' ? 'is-active' : ''}`}
                aria-label="Search"
                title="Search (/)"
                onClick={() => navigate({ page: 'search' })}
              >
                <Icon name="search" size={18} />
              </button>

              <button
                type="button"
                className={`user-pill ${route.page === 'settings' ? 'is-active' : ''}`}
                title={`${session.user.username} — Account & Playback Settings`}
                aria-label="Account and playback settings"
                onClick={() => navigate({ page: 'settings' })}
              >
                {session.user.username}
              </button>

              <button
                type="button"
                className={`btn btn--ghost btn--icon ${route.page === 'settings' ? 'is-active' : ''}`}
                aria-label="Settings"
                title="Settings"
                onClick={() => navigate({ page: 'settings' })}
              >
                <Icon name="settings" size={18} />
              </button>

              <button
                type="button"
                className="btn btn--ghost btn--icon"
                aria-label="Sign out"
                title="Sign out"
                onClick={handleLogout}
              >
                <Icon name="logout" size={18} />
              </button>
            </div>
          </div>
        </header>
      )}

      <main
        className={`app-main ${route.page === 'play' ? 'app-main--player' : ''} ${
          hasVisibleMusicBar ? 'app-main--has-music-bar' : ''
        }`}
      >
        <Suspense fallback={<RouteLoadingFallback fullScreen={route.page === 'play'} />}>
          {route.page === 'home' && (
            <HomePage
              revision={revision}
              onViewsLoaded={setViews}
              onOpenLibrary={openLibrary}
              onOpenItem={openItem}
              onPlayItem={playSummary}
            />
          )}

          {route.page === 'library' && (
            <LibraryPage
              libraryId={route.id}
              library={activeLibrary}
              routeQuery={route.query}
              revision={revision}
              onQueryChange={replaceLibraryQuery}
              onOpenItem={openItem}
              onPlayItem={playSummary}
            />
          )}

          {route.page === 'collections' && (
            <CollectionsPage
              collectionId={route.id}
              currentUserId={session.user.id}
              isAdmin={session.user.role === 'admin'}
              revision={revision}
              onOpenCollection={(id) => navigate({ page: 'collections', id })}
              onBackToList={() => navigate({ page: 'collections' })}
              onOpenItem={openItem}
              onPlayItem={playSummary}
              onNotify={notify}
            />
          )}

          {route.page === 'item' && (
            <DetailPage
              itemId={route.id}
              initialSeasonId={route.seasonId}
              revision={revision}
              allowDownload={Boolean(session.user.allow_download)}
              isAdmin={session.user.role === 'admin'}
              onBack={goBack}
              onSeasonChange={replaceItemSeason}
              onOpenItem={openItem}
              onPlayItem={playById}
              onPlayTracks={playTracks}
              onEnqueueTrack={enqueueTrack}
              onStateChanged={bumpRevision}
              onNotify={notify}
            />
          )}

          {route.page === 'search' && (
            <SearchPage
              routeQuery={route.query}
              onQueryChange={replaceSearchQuery}
              onOpenItem={openItem}
              onPlayItem={playSummary}
            />
          )}

          {route.page === 'settings' && (
            <SettingsPage session={session} onBack={goBack} onNotify={notify} />
          )}

          {route.page === 'play' && (
            <PlayerPage
              key="player-page"
              itemId={route.id}
              assetId={route.assetId}
              versionId={route.versionId}
              restart={route.restart}
              prefs={userPrefs}
              onUpdatePrefs={updateUserPrefs}
              onExit={goBack}
              onPlayItem={playById}
              onStateChanged={bumpRevision}
              onNotify={notify}
            />
          )}
        </Suspense>
      </main>

      {audioQueue.items.length > 0 && (
        <Suspense fallback={null}>
          <MusicPlayerBar
            queue={audioQueue}
            suspended={route.page === 'play'}
            onChangeQueue={setAudioQueue}
            onClearQueue={() => setAudioQueue(EMPTY_AUDIO_QUEUE)}
            onOpenItem={openItem}
            onStateChanged={bumpRevision}
            onNotify={notify}
          />
        </Suspense>
      )}

      {toast && (
        <div
          className={`toast ${hasVisibleMusicBar ? 'toast--above-music-bar' : ''}`}
          role="status"
        >
          {toast}
        </div>
      )}
    </ErrorBoundary>
  );
}
