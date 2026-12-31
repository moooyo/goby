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
import { parseHashLocation, parsePositiveId } from '@goby/shared/hashRouter';
import {
  QueryCache,
  QueryCacheProvider,
  bindRealtimeInvalidation,
  useQuery,
  useQueryCache,
} from '@goby/shared/queryCache';
import { RealtimeEventClient } from '@goby/shared/realtimeEvents';
import {
  api,
  NativeApiError,
  type ItemSummary,
  type LibraryView,
  type PlayerAuthSession,
} from './lib/api.ts';
import { warmHardwareDecodeCapabilities } from './lib/capabilities.ts';
import type { DetailPlaybackSelection } from './lib/detailPlaybackSelection.ts';
import {
  clearLegacyLocalPlaybackPrefs,
  parseUserPrefs,
  setActivePreferenceUserId,
  toUiPrefsPatch,
  type UserPlaybackPrefs,
} from './lib/preferences.ts';
import { clearLegacyTrackMemory } from './lib/trackMemory.ts';
import { clearLegacyDanmakuPrefs } from './lib/danmaku/appearance.ts';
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
  serializeVideoBrowseQuery,
} from './lib/routeQuery.ts';
import {
  PLAYER_INVALIDATION_KEYS,
  resolvePlayerRealtimeInvalidationKeys,
} from './lib/realtimeInvalidation.ts';
import { PlayerNavigation } from './components/PlayerNavigation';
import { EmptyState } from './components/EmptyState';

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
const FavoritesPage = lazy(() =>
  import('./pages/FavoritesPage').then((m) => ({ default: m.FavoritesPage })),
);
const SettingsPage = lazy(() =>
  import('./pages/SettingsPage').then((m) => ({ default: m.SettingsPage })),
);

function RouteLoadingFallback({ fullScreen = false }: { fullScreen?: boolean }) {
  if (fullScreen) {
    return (
      <section
        className="player-shell"
        style={{ background: '#000', minHeight: '100dvh' }}
        aria-busy="true"
        aria-label="正在加载播放器"
      >
        <div className="page-state">
          <span className="spinner" />
        </div>
      </section>
    );
  }
  return (
    <section className="page-state" aria-busy="true" aria-label="正在加载页面">
      <span className="spinner" />
    </section>
  );
}

type Route =
  | { page: 'home' }
  | { page: 'movies'; query?: string }
  | { page: 'series'; query?: string }
  | { page: 'library'; id: number; query?: string }
  | { page: 'collections'; id?: number }
  | { page: 'favorites'; query?: string }
  | { page: 'item'; id: number; seasonId?: number }
  | { page: 'search'; query?: string }
  | { page: 'settings' }
  | { page: 'play'; id: number; restart?: boolean; assetId?: number; versionId?: number; initialPlayback?: DetailPlaybackSelection };

function readRoute(): Route {
  const { segments, query, params } = parseHashLocation(location.hash);
  const [page, rawId, flag] = segments;
  if (page === 'movies' || page === 'series') {
    return query ? { page, query } : { page };
  }
  if (page === 'library') {
    const id = parsePositiveId(rawId);
    if (id) return query ? { page: 'library', id, query } : { page: 'library', id };
  }
  if (page === 'collections') {
    const id = parsePositiveId(rawId);
    return id ? { page: 'collections', id } : { page: 'collections' };
  }
  if (page === 'item') {
    const id = parsePositiveId(rawId);
    const seasonId = parseItemSeasonQuery(query);
    if (id) return seasonId ? { page: 'item', id, seasonId } : { page: 'item', id };
  }
  if (page === 'play') {
    const id = parsePositiveId(rawId);
    const assetId = parsePositiveId(params.get('asset')) ?? undefined;
    const versionId = assetId ? undefined : parsePositiveId(params.get('version')) ?? undefined;
    if (id) return { page: 'play', id, restart: flag === 'restart', assetId, versionId };
  }
  if (page === 'search') {
    return query ? { page: 'search', query } : { page: 'search' };
  }
  if (page === 'favorites') return query ? { page, query } : { page };
  if (page === 'settings') return { page };
  return { page: 'home' };
}

function routeToHash(route: Route): string {
  switch (route.page) {
    case 'home':
      return '#/home';
    case 'movies':
      return route.query ? `#/movies?${route.query}` : '#/movies';
    case 'series':
      return route.query ? `#/series?${route.query}` : '#/series';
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
    case 'favorites':
      return route.query ? `#/favorites?${route.query}` : '#/favorites';
    case 'settings':
      return '#/settings';
    case 'play': {
      const base = `#/play/${route.id}${route.restart ? '/restart' : ''}`;
      return route.assetId ? `${base}?asset=${route.assetId}` : route.versionId ? `${base}?version=${route.versionId}` : base;
    }
  }
}

const renderPlayerErrorFallback = (reload: () => void) => (
  <section className="page-state">
    <p className="alert alert--error" role="alert">
      播放端渲染出错。
    </p>
    <button type="button" className="btn btn--primary" onClick={reload}>
      重新加载
    </button>
  </section>
);

export function App() {
  const [queryCache] = useState(() => new QueryCache({ defaultStaleTimeMs: 30_000 }));
  useEffect(() => {
    void warmHardwareDecodeCapabilities();
  }, []);
  return (
    <QueryCacheProvider cache={queryCache}>
      <PlayerShell />
    </QueryCacheProvider>
  );
}

function clearLegacyUnscopedPlayerStorage(): void {
  clearLegacyLocalPlaybackPrefs();
  clearLegacyTrackMemory();
  clearLegacyDanmakuPrefs();
}

function PlayerShell() {
  const queryCache = useQueryCache();
  const [session, setSession] = useState<PlayerAuthSession | null>(() => api.getSession());
  // Keep user-scoped storage context synchronized synchronously before child routes read preferences.
  setActivePreferenceUserId(session?.user.id ?? null);
  const [checkingCookieSession, setCheckingCookieSession] = useState<boolean>(
    () => !api.getSession(),
  );
  const [route, setRoute] = useState<Route>(readRoute);
  const [toast, setToast] = useState('');
  const [audioQueue, setAudioQueue] = useState<AudioQueueState>(EMPTY_AUDIO_QUEUE);
  const routePageRef = useRef<Route['page']>(route.page);
  routePageRef.current = route.page;
  const scrollCacheRef = useRef<ScrollPositionCache>(new ScrollPositionCache(50));
  const currentHashRef = useRef<string>(location.hash || routeToHash(route));
  const restoringScrollRef = useRef<boolean>(false);
  const cancelScrollRestoreRef = useRef<(() => void) | null>(null);

  const homeQuery = useQuery('home', (signal) => api.getHome(20, signal), {
    enabled: Boolean(session) && route.page !== 'play',
    staleTimeMs: 30_000,
    keepPreviousData: true,
  });
  const views = homeQuery.data?.views ?? [];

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
  const invalidatePlayerData = useCallback(() => {
    queryCache.invalidateMany(PLAYER_INVALIDATION_KEYS);
  }, [queryCache]);
  const userPrefs = useMemo<UserPlaybackPrefs>(
    () => parseUserPrefs(session?.user.ui_prefs as Record<string, unknown> | undefined),
    [session?.user.ui_prefs],
  );
  const ownerUserId = session?.user.id ?? null;
  const updateUserPrefs = useCallback(
    async (patch: Partial<UserPlaybackPrefs>) => {
      if (ownerUserId === null || api.getSession()?.user.id !== ownerUserId) {
        return;
      }
      await api.updatePreferences(toUiPrefsPatch(patch));
    },
    [ownerUserId],
  );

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

  const replaceCategoryQuery = useCallback((category: 'movies' | 'series', query: string) => {
    const nextHash = routeToHash({ page: category, query: query || undefined });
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

  const sessionUserIdRef = useRef<number | null>(session?.user.id ?? null);
  sessionUserIdRef.current = session?.user.id ?? null;

  useEffect(() => {
    const syncSession = () => {
      const next = api.getSession();
      const prevUserId = sessionUserIdRef.current;
      const nextUserId = next?.user.id ?? null;
      sessionUserIdRef.current = nextUserId;
      setActivePreferenceUserId(nextUserId);
      if (!next) {
        clearLegacyUnscopedPlayerStorage();
        queryCache.clear();
        setAudioQueue(EMPTY_AUDIO_QUEUE);
      } else if (prevUserId === null || prevUserId !== nextUserId) {
        clearLegacyUnscopedPlayerStorage();
        queryCache.clear();
        if (prevUserId !== null && prevUserId !== nextUserId) {
          setAudioQueue(EMPTY_AUDIO_QUEUE);
        }
        setCheckingCookieSession(false);
      }
      setSession(next);
    };
    window.addEventListener('goby:session', syncSession);
    return () => window.removeEventListener('goby:session', syncSession);
  }, [queryCache]);

  // Probe HttpOnly goby_session cookie on startup.
  useEffect(() => {
    if (!checkingCookieSession) return;
    const controller = new AbortController();
    api
      .restoreCookieSession(controller.signal)
      .then((restored) => {
        if (!controller.signal.aborted && restored) {
          setActivePreferenceUserId(restored.user.id);
          clearLegacyUnscopedPlayerStorage();
          setSession(restored);
        }
      })
      .finally(() => {
        if (!controller.signal.aborted) {
          setCheckingCookieSession(false);
        }
      });
    return () => controller.abort();
  }, [checkingCookieSession]);

  // Subscribe to native /api/v1/events SSE stream and bridge directly into QueryCache.
  const [sseReconnectNonce, setSseReconnectNonce] = useState(0);
  useEffect(() => {
    if (!session) return;
    const effectSessionId = session.sessionId;
    let active = true;
    const policyController = new AbortController();

    const finalizeRevocation = () => {
      if (!active || api.getSession()?.sessionId !== effectSessionId) {
        return;
      }
      api.clearSession();
      setActivePreferenceUserId(null);
      clearLegacyUnscopedPlayerStorage();
      queryCache.clear();
      setAudioQueue(EMPTY_AUDIO_QUEUE);
      notify('当前会话已退出登录。');
    };

    const rt = new RealtimeEventClient({
      getUrl: () => api.getEventsUrl(),
      onReconnect: () => {
        queryCache.invalidateMany(PLAYER_INVALIDATION_KEYS);
      },
      onSessionRevoked: (reason) => {
        if (!active || api.getSession()?.sessionId !== effectSessionId) {
          return;
        }
        // Policy updates (bitrate/library grants) close SSE without revoking
        // the session; refresh profile, clear stale cache & reconnect.
        if (reason === 'policy_updated') {
          void api
            .getMe(policyController.signal, { suppressUnauthorized: true })
            .then((me) => {
              if (!active || policyController.signal.aborted) return;
              const current = api.getSession();
              if (current && current.sessionId === effectSessionId) {
                api.setSession({ ...current, sessionId: me.session_id, user: me.user });
                queryCache.clear();
                setSseReconnectNonce((n) => n + 1);
              }
            })
            .catch((err: unknown) => {
              if (!active || policyController.signal.aborted) return;
              if (err instanceof NativeApiError && (err.status === 401 || err.status === 403)) {
                finalizeRevocation();
              }
            });
          return;
        }
        if (api.isChangingPasswordForSession(effectSessionId)) {
          return;
        }
        finalizeRevocation();
      },
    });
    const unbind = bindRealtimeInvalidation(
      queryCache,
      rt,
      {
        catalog_changed: (event) =>
          resolvePlayerRealtimeInvalidationKeys(event, routePageRef.current),
        playstate_changed: (event) =>
          resolvePlayerRealtimeInvalidationKeys(event, routePageRef.current),
      },
      { debounceMs: 350 },
    );
    rt.start();

    return () => {
      active = false;
      policyController.abort();
      unbind();
      rt.stop();
    };
  }, [session?.sessionId, session?.token, sseReconnectNonce, queryCache, notify]);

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

  const handleLogout = useCallback(() => {
    setActivePreferenceUserId(null);
    clearLegacyUnscopedPlayerStorage();
    queryCache.clear();
    setSession(null);
    setAudioQueue(EMPTY_AUDIO_QUEUE);
    setRoute({ page: 'home' });
    currentHashRef.current = '#/home';
    history.replaceState({}, '', '#/home');
    void api.logout().catch(() => {});
  }, [queryCache]);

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
      notify(`已将《${track.title}》加入播放队列`);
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
    (itemId: number, restart = false, assetId?: number, versionId?: number, initialPlayback?: DetailPlaybackSelection) => {
      navigate({ page: 'play', id: itemId, restart, assetId, versionId: versionId ?? initialPlayback?.versionId, initialPlayback });
    },
    [navigate],
  );

  if (!session) {
    if (checkingCookieSession) {
      return (
        <ErrorBoundary fallback={renderPlayerErrorFallback}>
          <RouteLoadingFallback />
        </ErrorBoundary>
      );
    }
    return (
      <ErrorBoundary fallback={renderPlayerErrorFallback}>
        <Suspense fallback={<RouteLoadingFallback />}>
          <LoginPage
            onAuthenticated={(next) => {
              if (sessionUserIdRef.current !== next.user.id) {
                sessionUserIdRef.current = next.user.id;
                setActivePreferenceUserId(next.user.id);
                clearLegacyUnscopedPlayerStorage();
                queryCache.clear();
                setCheckingCookieSession(false);
              }
              setSession(next);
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
  const movieLibraries = views.filter((v) => v.kind === 'movie');
  const seriesLibraries = views.filter((v) => v.kind === 'tv');
  const navActive =
    route.page === 'movies'
      ? 'movies'
      : route.page === 'series'
        ? 'series'
        : route.page === 'collections'
          ? 'favorites'
          : route.page === 'library'
            ? activeLibrary?.kind === 'movie'
              ? 'movies'
              : activeLibrary?.kind === 'tv'
                ? 'series'
                : 'library'
            : route.page;
  const hasVisibleMusicBar = audioQueue.items.length > 0 && route.page !== 'play';
  const isAdmin = session.user.role === 'admin';
  const hasLibrary = homeQuery.data
    ? views.some((v) => v.item_count > 0) || (homeQuery.data.latest?.length ?? 0) > 0
    : true;

  return (
    <ErrorBoundary fallback={renderPlayerErrorFallback}>
      {route.page !== 'play' && (
        <PlayerNavigation
          active={navActive}
          username={session.user.username}
          onHome={() => navigate({ page: 'home' })}
          onMovies={() => navigate({ page: 'movies' })}
          onSeries={() => navigate({ page: 'series' })}
          onFavorites={() => navigate({ page: 'favorites' })}
          onSearch={() => navigate({ page: 'search' })}
          onSettings={() => navigate({ page: 'settings' })}
        />
      )}

      <main
        className={`app-main ${route.page === 'play' ? 'app-main--player' : ''} ${
          hasVisibleMusicBar ? 'app-main--has-music-bar' : ''
        }`}
      >
        <ErrorBoundary
          key={`${session.user.id}:${route.page === 'play' ? 'play' : routeToHash(route)}`}
          fallback={renderPlayerErrorFallback}
        >
          <Suspense fallback={<RouteLoadingFallback fullScreen={route.page === 'play'} />}>
          {route.page === 'home' && (
            <HomePage
              homeQuery={homeQuery}
              isAdmin={isAdmin}
              onOpenLibrary={openLibrary}
              onOpenMovies={() => navigate({ page: 'movies' })}
              onOpenSeries={() => navigate({ page: 'series' })}
              onOpenItem={openItem}
              onPlayItem={playSummary}
              onNotify={notify}
            />
          )}

          {(route.page === 'movies' || route.page === 'series') && (() => {
            const categoryLibs = route.page === 'movies' ? movieLibraries : seriesLibraries;
            const categoryLib = categoryLibs[0];
            if (!categoryLib) {
              if (homeQuery.isLoading) {
                return <RouteLoadingFallback />;
              }
              if (homeQuery.error) {
                return (
                  <div className="catalog-error" role="alert">
                    <p>影片列表加载失败，请检查网络后重试。</p>
                    <button
                      type="button"
                      className="es-primary"
                      onClick={() => void homeQuery.refetch()}
                    >
                      重新加载
                    </button>
                  </div>
                );
              }
              return (
                <EmptyState
                  icon={route.page === 'movies' ? 'film' : 'tv'}
                  title={route.page === 'movies' ? '还没有电影' : '还没有剧集'}
                  variant="catalog"
                  actions={
                    isAdmin
                      ? [
                          {
                            label: '去管理后台添加媒体库',
                            icon: 'externalLink',
                            href: '/admin/',
                            target: '_blank',
                            title: '在新标签页打开管理端',
                          },
                        ]
                      : undefined
                  }
                />
              );
            }
            const categoryRoute = route.page;
            return (
              <LibraryPage
                key={categoryRoute}
                category={categoryRoute === 'movies' ? 'movie' : 'series'}
                libraries={categoryLibs}
                isAdmin={isAdmin}
                libraryId={categoryLib.id}
                library={categoryLib}
                routeQuery={route.query}
                onQueryChange={(_id, query) => replaceCategoryQuery(categoryRoute, query)}
                onBrowseVideos={(kind) => navigate({ page: 'search', query: serializeVideoBrowseQuery({ kind, page: 1 }) })}
                onOpenItem={openItem}
                onPlayItem={playSummary}
              />
            );
          })()}

          {route.page === 'library' && (
            <LibraryPage
              libraryId={route.id}
              library={activeLibrary}
              isAdmin={isAdmin}
              routeQuery={route.query}
              onQueryChange={replaceLibraryQuery}
              onBrowseVideos={(kind) => navigate({ page: 'search', query: serializeVideoBrowseQuery({ kind, page: 1 }) })}
              onOpenItem={openItem}
              onPlayItem={playSummary}
            />
          )}

          {route.page === 'favorites' && (
            <FavoritesPage
              routeQuery={route.query}
              onNavigateQuery={(query) => navigate({ page: 'favorites', query: query || undefined })}
              onOpenCollection={(id) => navigate({ page: 'collections', id })}
              onOpenItem={openItem}
              onPlayItem={playSummary}
              onNotify={notify}
            />
          )}

          {route.page === 'collections' && (
            <CollectionsPage
              collectionId={route.id}
              currentUserId={session.user.id}
              isAdmin={session.user.role === 'admin'}
              onOpenCollection={(id) => navigate({ page: 'collections', id })}
              onBackToList={() => navigate({ page: 'favorites', query: 'tab=lists' })}
              onOpenItem={openItem}
              onPlayItem={playSummary}
              onNotify={notify}
            />
          )}

          {route.page === 'item' && (
            <DetailPage
              itemId={route.id}
              initialSeasonId={route.seasonId}
              allowDownload={Boolean(session.user.allow_download)}
              allowTranscode={Boolean(session.user.allow_transcode)}
              isAdmin={session.user.role === 'admin'}
              onBack={goBack}
              onSeasonChange={replaceItemSeason}
              onOpenItem={openItem}
              onPlayItem={playById}
              onPlayTracks={playTracks}
              onEnqueueTrack={enqueueTrack}
              onStateChanged={invalidatePlayerData}
              onNotify={notify}
            />
          )}

          {route.page === 'search' && (
            <SearchPage
              key={session.user.id}
              userId={session.user.id}
              hasLibrary={hasLibrary}
              routeQuery={route.query}
              onQueryChange={replaceSearchQuery}
              onNavigateQuery={(query) => navigate({ page: 'search', query: query || undefined })}
              onOpenItem={openItem}
              onPlayItem={playSummary}
            />
          )}

          {route.page === 'settings' && (
            <SettingsPage key={session.user.id} session={session} onBack={goBack} onNotify={notify} onLogout={handleLogout} onSwitchUser={handleLogout}
              onOpenRecentItem={(item, series) => navigate({
                page: 'item', id: series?.id ?? item.id,
                seasonId: series && item.parent_id !== series.id ? item.parent_id : undefined,
              })}
              onPlayRecentItem={playSummary} />
          )}

          {route.page === 'play' && (
            <PlayerPage
              key={`player-page-${session.user.id}`}
              itemId={route.id}
              assetId={route.assetId}
              versionId={route.versionId}
              initialPlayback={route.initialPlayback}
              restart={route.restart}
              prefs={userPrefs}
              onUpdatePrefs={updateUserPrefs}
              onExit={goBack}
              onPlayItem={playById}
              onStateChanged={invalidatePlayerData}
              onNotify={notify}
            />
          )}
        </Suspense>
        </ErrorBoundary>
      </main>

      {audioQueue.items.length > 0 && (
        <Suspense fallback={null}>
          <MusicPlayerBar
            key={session.user.id}
            queue={audioQueue}
            suspended={route.page === 'play'}
            onChangeQueue={setAudioQueue}
            onClearQueue={() => setAudioQueue(EMPTY_AUDIO_QUEUE)}
            onOpenItem={openItem}
            onStateChanged={invalidatePlayerData}
            onNotify={notify}
          />
        </Suspense>
      )}

      {toast && (
        <div
          className={`toast ${route.page === 'play' ? 'toast--player' : ''} ${
            hasVisibleMusicBar ? 'toast--above-music-bar' : ''
          }`}
          role="status"
        >
          {toast}
        </div>
      )}
    </ErrorBoundary>
  );
}
