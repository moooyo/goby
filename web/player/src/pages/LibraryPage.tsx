import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { useQuery, useQueryCache } from '@goby/shared/queryCache';
import {
  api,
  safeResolveMediaUrl,
  type BrowseLibraryOptions,
  type ItemSummary,
  type LibraryView,
  type SortField,
  type VideoRange,
} from '../lib/api.ts';
import {
  DEFAULT_LIBRARY_QUERY,
  parseLibraryQuery,
  serializeLibraryQuery,
  type LibraryDecadeFilter,
  type LibraryQueryState,
  type LibraryResolutionFilter,
  type LibraryVideoRangeFilter,
  type VideoBrowseKind,
} from '../lib/routeQuery.ts';
import { EmptyState, type EmptyStateChip } from '../components/EmptyState';
import { Icon } from '../components/Icons';
import { MediaCard } from '../components/MediaCard';
import { PosterPreviewProvider } from '../components/PosterPreview';
import '../styles/catalog-handoff.css';
import { PinyinRail } from './PinyinRail.tsx';
import { pinyinLetter } from '../lib/pinyinLetter.ts';
import './library-pinyin.css';

const PAGE_SIZE = 48;
const QUERY_OPTIONS = { staleTimeMs: 30_000 };
const KEEP_PREVIOUS_QUERY_OPTIONS = { staleTimeMs: 30_000, keepPreviousData: true };
const HOVER_BACKDROP_DELAY_MS = 320;
const INITIAL_SKELETON_COUNT = 12;
const MORE_SKELETON_COUNT = 6;

const SORT_OPTIONS: readonly { field: SortField; desc: boolean; label: string }[] = [
  { field: 'added_at', desc: true, label: '最近添加' },
  { field: 'community_rating', desc: true, label: '评分' },
  { field: 'premiere_date', desc: true, label: '年份' },
  { field: 'sort_title', desc: false, label: '名称' },
];

const QUALITY_OPTIONS: readonly {
  key: string;
  minHeight: LibraryResolutionFilter;
  videoRange: LibraryVideoRangeFilter;
  label: string;
}[] = [
  { key: 'all', minHeight: '', videoRange: '', label: '全部' },
  { key: '4k', minHeight: '2160', videoRange: '', label: '4K' },
  { key: 'hdr', minHeight: '', videoRange: 'hdr', label: 'HDR' },
  { key: 'hlg', minHeight: '', videoRange: 'hlg', label: 'HLG' },
  { key: 'dv', minHeight: '', videoRange: 'dv', label: '杜比视界' },
];

const VIDEO_RANGE_LABELS: Record<VideoRange, string> = {
  hdr: 'HDR',
  hlg: 'HLG',
  dv: '杜比视界',
};

const CODEC_LABELS: Record<string, string> = {
  hevc: 'HEVC',
  h264: 'H.264',
  av1: 'AV1',
};

const DECADE_LABELS: Record<string, string> = {
  '2020s': '2020 年代',
  '2010s': '2010 年代',
  '2000s': '2000 年代',
  '1990s': '1990 年代',
  classic: '1990 年以前',
};

type CatalogRoute = LibraryQueryState & {
  startLetter: string;
  libId?: number;
};

function decodeRoute(query?: string): CatalogRoute {
  const state = parseLibraryQuery(query);
  const params = new URLSearchParams(query);
  const startLetter = params.get('start_letter')?.toUpperCase() ?? '';
  const rawLib = Number.parseInt(params.get('lib') ?? '', 10);
  const libId = Number.isSafeInteger(rawLib) && rawLib > 0 ? rawLib : undefined;
  return {
    ...state,
    startLetter: state.sortBy === 'sort_title' && /^[A-Z#]$/.test(startLetter) ? startLetter : '',
    libId,
  };
}

function encodeRoute(state: CatalogRoute): string {
  const params = new URLSearchParams(serializeLibraryQuery(state));
  if (state.libId) params.set('lib', String(state.libId));
  if (state.startLetter) params.set('start_letter', state.startLetter);
  return params.toString();
}

function decadeRange(decade: LibraryDecadeFilter): { year_min?: number; year_max?: number } {
  if (!decade) return {};
  if (decade === 'classic') return { year_max: 1989 };
  const year = Number(decade.slice(0, 4));
  return { year_min: year, year_max: year + 9 };
}

function resolutionLabel(minHeight: LibraryResolutionFilter): string {
  if (minHeight === '2160') return '4K';
  return minHeight ? `${minHeight}p` : '全部';
}

function itemArtworkUrl(item: ItemSummary): string {
  return safeResolveMediaUrl(api, item.backdrop_url || item.poster_url) ?? '';
}

function pulseCardArtwork(card: HTMLElement | null) {
  const art = card?.querySelector<HTMLElement>('.media-card__art');
  if (!art || typeof art.animate !== 'function') return;
  art.animate(
    [
      { boxShadow: '0 0 0 2px rgba(243, 242, 240, .95), 0 10px 30px rgba(0, 0, 0, .35)' },
      { boxShadow: '0 0 0 2px rgba(243, 242, 240, 0), 0 10px 30px rgba(0, 0, 0, .35)' },
    ],
    { duration: 1400, easing: 'ease-out' },
  );
}

export interface LibraryPageProps {
  libraryId?: number;
  library?: LibraryView;
  category?: 'movie' | 'series';
  libraries?: readonly LibraryView[];
  isAdmin?: boolean;
  routeQuery?: string;
  onQueryChange?: (libraryId: number, query: string) => void;
  onBrowseVideos?: (kind?: VideoBrowseKind) => void;
  onOpenItem: (item: ItemSummary) => void;
  onPlayItem: (item: ItemSummary, restart?: boolean) => void;
}

type LibraryQueryKey = readonly ['library', string, string];

function CatalogSkeletonCards({ count }: { count: number }) {
  return (
    <>
      {Array.from({ length: count }, (_, index) => (
        <div className="catalog-skeleton" key={index}>
          <div className="skeleton-art--poster" />
          <span />
          <span />
        </div>
      ))}
    </>
  );
}

function CatalogError({ retry }: { retry: () => void }) {
  return (
    <div className="catalog-error" role="alert">
      <p>媒体库加载失败，请重试。</p>
      <button type="button" onClick={retry}>
        重新加载
      </button>
    </div>
  );
}

interface PosterPageProps {
  libraryId?: number;
  category?: 'movie' | 'series';
  browse: BrowseLibraryOptions;
  queryKey: LibraryQueryKey;
  onOpenItem: LibraryPageProps['onOpenItem'];
  onPlayItem: LibraryPageProps['onPlayItem'];
  onHoverItem: (item: ItemSummary) => void;
  onLeaveItem: () => void;
}

function PosterPage({
  items,
  cursor,
  nextOffset,
  total,
  ...props
}: PosterPageProps & {
  items: ItemSummary[];
  cursor?: string;
  nextOffset?: number;
  total?: number;
}) {
  const showLetter = Boolean(props.browse.pinyin && props.browse.sort_by === 'sort_title');
  const hasMoreOffset =
    props.libraryId === undefined &&
    nextOffset !== undefined &&
    total !== undefined &&
    nextOffset < total;

  return (
    <>
      {items.map((item) => (
        <div
          key={item.id}
          className="catalog-card-wrap"
          data-item-id={item.id}
          onPointerEnter={(event) => {
            if (event.pointerType === 'mouse') props.onHoverItem(item);
          }}
          onPointerLeave={props.onLeaveItem}
        >
          <MediaCard
            item={item}
            language="zh-CN"
            onSelect={props.onOpenItem}
            catalogLetter={showLetter ? pinyinLetter(item.title, item.sort_title) : undefined}
            onQuickPlay={(entry) => props.onPlayItem(entry, false)}
          />
        </div>
      ))}
      {cursor && props.libraryId !== undefined && (
        <PosterCursorContinuation key={cursor} {...props} libraryId={props.libraryId} cursor={cursor} />
      )}
      {hasMoreOffset && nextOffset !== undefined && (
        <PosterOffsetContinuation
          key={`offset-${nextOffset}`}
          {...props}
          offset={nextOffset}
          total={total!}
        />
      )}
    </>
  );
}

function PosterCursorContinuation({
  cursor,
  libraryId,
  ...props
}: PosterPageProps & { libraryId: number; cursor: string }) {
  const cache = useQueryCache();
  const pageKey = [...props.queryKey, 'cursor', cursor] as const;
  const [requested, setRequested] = useState(() => cache.getSnapshot(pageKey).hasData);
  const sentinel = useRef<HTMLDivElement>(null);
  const page = useQuery(
    requested ? pageKey : null,
    (signal) => api.browseLibrary(libraryId, { ...props.browse, cursor, skip_total: true }, signal),
    QUERY_OPTIONS,
  );

  useEffect(() => {
    if (requested || !sentinel.current || typeof IntersectionObserver === 'undefined') return;
    const observer = new IntersectionObserver(
      ([entry]) => {
        if (entry?.isIntersecting) setRequested(true);
      },
      { rootMargin: '480px' },
    );
    observer.observe(sentinel.current);
    return () => observer.disconnect();
  }, [requested]);

  if (page.data) {
    return (
      <>
        <PosterPage
          {...props}
          libraryId={libraryId}
          items={page.data.items}
          cursor={page.data.next_cursor}
        />
        {page.error && (
          <div className="catalog-handoff__tail">
            <CatalogError retry={() => void page.refetch()} />
          </div>
        )}
      </>
    );
  }

  if (page.error) {
    return (
      <div className="catalog-handoff__tail" ref={sentinel}>
        <CatalogError retry={() => void page.refetch()} />
      </div>
    );
  }

  return (
    <div className="catalog-handoff__tail catalog-more-skel" ref={sentinel} aria-busy="true" aria-label="正在加载更多">
      <div className="catalog-skeleton-grid">
        <CatalogSkeletonCards count={MORE_SKELETON_COUNT} />
      </div>
    </div>
  );
}

function PosterOffsetContinuation({
  offset,
  total,
  ...props
}: PosterPageProps & { offset: number; total: number }) {
  const cache = useQueryCache();
  const pageKey = [...props.queryKey, 'offset', offset] as const;
  const [requested, setRequested] = useState(() => cache.getSnapshot(pageKey).hasData);
  const sentinel = useRef<HTMLDivElement>(null);
  const page = useQuery(
    requested ? pageKey : null,
    (signal) =>
      api.browseCatalog(
        {
          kind: props.category,
          sort_by: props.browse.sort_by,
          desc: props.browse.desc,
          watched: props.browse.watched,
          favorite: props.browse.favorite,
          min_height: props.browse.min_height,
          video_range: props.browse.video_range,
          starts_with: props.browse.start_letter,
          offset,
          limit: PAGE_SIZE,
        },
        signal,
      ),
    QUERY_OPTIONS,
  );

  useEffect(() => {
    if (requested || !sentinel.current || typeof IntersectionObserver === 'undefined') return;
    const observer = new IntersectionObserver(
      ([entry]) => {
        if (entry?.isIntersecting) setRequested(true);
      },
      { rootMargin: '480px' },
    );
    observer.observe(sentinel.current);
    return () => observer.disconnect();
  }, [requested]);

  if (page.data) {
    const nextOffset = offset + page.data.items.length;
    return (
      <>
        <PosterPage
          {...props}
          items={page.data.items}
          nextOffset={page.data.items.length > 0 ? nextOffset : undefined}
          total={page.data.total}
        />
        {page.error && (
          <div className="catalog-handoff__tail">
            <CatalogError retry={() => void page.refetch()} />
          </div>
        )}
      </>
    );
  }

  if (page.error) {
    return (
      <div className="catalog-handoff__tail" ref={sentinel}>
        <CatalogError retry={() => void page.refetch()} />
      </div>
    );
  }

  return (
    <div className="catalog-handoff__tail catalog-more-skel" ref={sentinel} aria-busy="true" aria-label="正在加载更多">
      <div className="catalog-skeleton-grid">
        <CatalogSkeletonCards count={MORE_SKELETON_COUNT} />
      </div>
    </div>
  );
}

export function LibraryPage(props: LibraryPageProps) {
  const scopeKey = `${props.category ?? props.libraryId ?? 0}?${props.routeQuery ?? ''}`;
  return (
    <PosterPreviewProvider key={scopeKey}>
      <LibraryCatalog {...props} />
    </PosterPreviewProvider>
  );
}

function LibraryCatalog({
  libraryId,
  library,
  category,
  libraries,
  isAdmin = false,
  routeQuery,
  onQueryChange,
  onOpenItem,
  onPlayItem,
}: LibraryPageProps) {
  const [state, setState] = useState(() => decodeRoute(routeQuery));
  const [panel, setPanel] = useState<'sort' | 'filter' | null>(null);
  const [scrolled, setScrolled] = useState(false);
  const [railEdges, setRailEdges] = useState({ left: false, right: false });

  // Sync state when routeQuery changes externally (e.g., browser back/forward or category switch).
  const prevRouteQueryRef = useRef(routeQuery);
  useEffect(() => {
    if (prevRouteQueryRef.current !== routeQuery) {
      prevRouteQueryRef.current = routeQuery;
      setState(decodeRoute(routeQuery));
    }
  }, [routeQuery]);

  const matchingLibraries = useMemo<readonly LibraryView[]>(() => {
    if (!category) return library ? [library] : [];
    if (libraries) {
      const targetKind = category === 'series' ? 'tv' : 'movie';
      return libraries.filter((entry) => entry.kind === targetKind);
    }
    return library ? [library] : [];
  }, [category, libraries, library]);

  const isMultiLib = Boolean(category && matchingLibraries.length > 1);
  const selectedLibId = useMemo<number | undefined>(() => {
    if (isMultiLib) {
      if (state.libId && matchingLibraries.some((entry) => entry.id === state.libId)) {
        return state.libId;
      }
      return undefined;
    }
    if (category) {
      return matchingLibraries[0]?.id ?? libraryId;
    }
    return libraryId ?? library?.id;
  }, [isMultiLib, state.libId, matchingLibraries, category, libraryId, library?.id]);

  const activeLibrary = useMemo(
    () =>
      matchingLibraries.find((entry) => entry.id === selectedLibId) ??
      (selectedLibId !== undefined && library?.id === selectedLibId ? library : undefined),
    [matchingLibraries, selectedLibId, library],
  );

  const isSeries = category === 'series' || (!category && activeLibrary?.kind === 'tv');
  const noun = isSeries
    ? '剧集'
    : category === 'movie' || activeLibrary?.kind === 'movie'
      ? '电影'
      : '作品';
  const emptyIcon = isSeries ? 'tv' : 'film';
  const srTitle =
    category === 'series'
      ? '剧集'
      : category === 'movie'
        ? '电影'
        : activeLibrary?.name ?? (selectedLibId ? `媒体库 #${selectedLibId}` : '媒体库');

  const panelAnchor = useRef<HTMLDivElement>(null);
  const toolbarRef = useRef<HTMLDivElement>(null);
  const tabRailRef = useRef<HTMLDivElement>(null);
  const resultsGrid = useRef<HTMLDivElement>(null);
  const sortButton = useRef<HTMLButtonElement>(null);
  const filterButton = useRef<HTMLButtonElement>(null);
  const bgRef = useRef<HTMLDivElement>(null);
  const hoverBgTimerRef = useRef<number | undefined>(undefined);
  const azLockUntilRef = useRef<number>(0);
  const pendingPulseLetterRef = useRef<string | null>(null);
  const heroSeedRef = useRef<number>(Math.random());

  const [bgSlots, setBgSlots] = useState<{ a: string; b: string; top: 'a' | 'b' }>({
    a: '',
    b: '',
    top: 'a',
  });
  const bgPickRef = useRef<string>('');

  const pushBackdrop = useCallback((url: string) => {
    if (!url || bgPickRef.current === url) return;
    bgPickRef.current = url;
    setBgSlots((prev) => {
      if (!prev.a && !prev.b) {
        return { a: url, b: '', top: 'a' };
      }
      if (prev.top === 'a') {
        return { a: prev.a, b: url, top: 'b' };
      }
      return { a: url, b: prev.b, top: 'a' };
    });
  }, []);

  const change = useCallback(
    (patch: Partial<CatalogRoute>) => {
      const next: CatalogRoute = { ...state, page: 1, ...patch };
      if (next.sortBy !== 'sort_title') next.startLetter = '';
      if (
        !('startLetter' in patch) &&
        (next.libId !== state.libId ||
          next.kind !== state.kind ||
          next.status !== state.status ||
          next.favoriteOnly !== state.favoriteOnly ||
          next.minHeight !== state.minHeight ||
          next.videoRange !== state.videoRange ||
          next.codec !== state.codec ||
          next.decade !== state.decade ||
          next.genre !== state.genre ||
          next.tag !== state.tag)
      ) {
        next.startLetter = '';
      }
      if ('libId' in patch && patch.libId !== state.libId) {
        heroSeedRef.current = Math.random();
        bgPickRef.current = '';
        setBgSlots({ a: '', b: '', top: 'a' });
      }
      const query = encodeRoute(next);
      if (query === encodeRoute(state)) return;
      prevRouteQueryRef.current = query;
      setState(next);
      window.scrollTo({ top: 0 });
      onQueryChange?.(libraryId ?? selectedLibId ?? matchingLibraries[0]?.id ?? 0, query);
    },
    [state, onQueryChange, libraryId, selectedLibId, matchingLibraries],
  );

  useEffect(() => {
    if (!panel) return;
    const onOutside = (event: PointerEvent) => {
      if (!panelAnchor.current?.contains(event.target as Node)) setPanel(null);
    };
    const onEscape = (event: KeyboardEvent) => {
      if (event.key !== 'Escape') return;
      setPanel(null);
      (panel === 'sort' ? sortButton : filterButton).current?.focus();
    };
    document.addEventListener('pointerdown', onOutside);
    document.addEventListener('keydown', onEscape);
    return () => {
      document.removeEventListener('pointerdown', onOutside);
      document.removeEventListener('keydown', onEscape);
    };
  }, [panel]);

  // Scroll effects: sticky toolbar glass reveal + 3-layer backdrop veil & parallax.
  useEffect(() => {
    let rafId = 0;
    const apply = () => {
      rafId = 0;
      const y = window.scrollY;
      setScrolled((prev) => {
        const next = y > 8;
        return prev === next ? prev : next;
      });
      const bg = bgRef.current;
      if (bg) {
        const veilPct = Math.min(100, Math.max(0, (y / 360) * 100));
        const artY = -Math.min(80, Math.max(0, (y / 600) * 80));
        bg.style.setProperty('--cat-veil-pos', `${veilPct.toFixed(1)}%`);
        bg.style.setProperty('--cat-art-y', `${artY.toFixed(1)}px`);
      }
    };
    const onScroll = () => {
      if (!rafId) rafId = window.requestAnimationFrame(apply);
    };
    apply();
    window.addEventListener('scroll', onScroll, { passive: true });
    return () => {
      window.cancelAnimationFrame(rafId);
      window.removeEventListener('scroll', onScroll);
    };
  }, []);

  useEffect(() => {
    return () => window.clearTimeout(hoverBgTimerRef.current);
  }, []);

  // Multi-library tab rail overflow detection for fade masks and scroll arrows.
  const updateRailEdges = useCallback(() => {
    const rail = tabRailRef.current;
    if (!rail) {
      setRailEdges((prev) => (prev.left || prev.right ? { left: false, right: false } : prev));
      return;
    }
    const next = {
      left: rail.scrollLeft > 1,
      right: rail.scrollWidth - rail.clientWidth - rail.scrollLeft > 2,
    };
    setRailEdges((prev) => (prev.left === next.left && prev.right === next.right ? prev : next));
  }, []);

  useEffect(() => {
    if (!isMultiLib) return;
    const rail = tabRailRef.current;
    if (!rail) return;
    updateRailEdges();
    const onScroll = () => updateRailEdges();
    rail.addEventListener('scroll', onScroll, { passive: true });
    const resize =
      typeof ResizeObserver !== 'undefined' ? new ResizeObserver(updateRailEdges) : undefined;
    resize?.observe(rail);
    return () => {
      rail.removeEventListener('scroll', onScroll);
      resize?.disconnect();
    };
  }, [isMultiLib, matchingLibraries.length, updateRailEdges]);

  const moveTabRail = (direction: -1 | 1) => {
    const rail = tabRailRef.current;
    if (!rail) return;
    rail.scrollBy({ left: direction * rail.clientWidth * 0.7, behavior: 'smooth' });
  };

  const isUnwatchedOnly = state.status === 'unwatched';
  const hasFilters = Boolean(
    state.minHeight ||
      state.videoRange ||
      state.status ||
      state.codec ||
      state.decade ||
      state.genre ||
      state.tag ||
      state.kind ||
      state.favoriteOnly,
  );
  const onlyUnwatchedActive =
    state.status === 'unwatched' &&
    !state.minHeight &&
    !state.videoRange &&
    !state.codec &&
    !state.decade &&
    !state.genre &&
    !state.tag &&
    !state.kind &&
    !state.favoriteOnly &&
    !state.startLetter;

  const isCategoryEmptyNoLibs = Boolean(category && matchingLibraries.length === 0);
  const allMultiLibsEmpty =
    isMultiLib && matchingLibraries.every((entry) => entry.item_count === 0);

  const offset = (state.page - 1) * PAGE_SIZE;
  const browse: BrowseLibraryOptions = {
    kind: state.kind || undefined,
    sort_by: state.sortBy,
    desc: state.desc,
    limit: PAGE_SIZE,
    watched: state.status ? state.status === 'watched' : undefined,
    favorite: state.favoriteOnly || undefined,
    min_height: state.minHeight ? Number(state.minHeight) : undefined,
    video_range: state.videoRange || undefined,
    codec: state.codec || undefined,
    ...decadeRange(state.decade),
    genre: state.genre || undefined,
    tag: state.tag || undefined,
    pinyin: activeLibrary?.kind !== 'music',
    start_letter: activeLibrary?.kind !== 'music' ? state.startLetter || undefined : undefined,
  };

  const scopeToken =
    selectedLibId !== undefined ? `lib-${selectedLibId}` : `cat-${category ?? 'all'}`;
  const encodedRoute = encodeRoute(state);
  const queryKey: LibraryQueryKey = ['library', scopeToken, encodedRoute];

  const shouldSkipMainQuery =
    isCategoryEmptyNoLibs ||
    allMultiLibsEmpty ||
    (selectedLibId === undefined && !category) ||
    Boolean(isMultiLib && selectedLibId !== undefined && activeLibrary?.item_count === 0 && !hasFilters);

  const libraryQuery = useQuery(
    shouldSkipMainQuery ? null : queryKey,
    async (signal) => {
      if (selectedLibId !== undefined) {
        return api.browseLibrary(selectedLibId, { ...browse, offset }, signal);
      }
      const res = await api.browseCatalog(
        {
          kind: category,
          sort_by: state.sortBy,
          desc: state.desc,
          watched: state.status ? state.status === 'watched' : undefined,
          favorite: state.favoriteOnly || undefined,
          min_height: state.minHeight ? Number(state.minHeight) : undefined,
          video_range: state.videoRange || undefined,
          starts_with: state.startLetter || undefined,
          offset,
          limit: PAGE_SIZE,
        },
        signal,
      );
      return {
        items: res.items,
        total: res.total,
        offset: res.offset,
        limit: res.limit,
        next_cursor: undefined as string | undefined,
        letters: undefined as string[] | undefined,
      };
    },
    KEEP_PREVIOUS_QUERY_OPTIONS,
  );

  // Fetch per-library filtered counts only when multi-library tabs are active with filters enabled.
  const filterCountKey = JSON.stringify([
    matchingLibraries.map((entry) => entry.id),
    state.minHeight,
    state.videoRange,
    state.status,
    state.codec,
    state.decade,
    state.genre,
    state.tag,
    state.kind,
    state.favoriteOnly,
  ]);
  const tabCountsQuery = useQuery(
    isMultiLib && hasFilters && !allMultiLibsEmpty ? ['library-tab-counts', filterCountKey] : null,
    async (signal) => {
      const entries = await Promise.all(
        matchingLibraries.map(async (entry) => {
          if (entry.item_count === 0) return [entry.id, 0] as const;
          const res = await api.browseLibrary(
            entry.id,
            {
              kind: state.kind || undefined,
              watched: state.status ? state.status === 'watched' : undefined,
              favorite: state.favoriteOnly || undefined,
              min_height: state.minHeight ? Number(state.minHeight) : undefined,
              video_range: state.videoRange || undefined,
              codec: state.codec || undefined,
              ...decadeRange(state.decade),
              genre: state.genre || undefined,
              tag: state.tag || undefined,
              limit: 1,
            },
            signal,
          );
          return [entry.id, res.total] as const;
        }),
      );
      return Object.fromEntries(entries) as Record<number, number>;
    },
    KEEP_PREVIOUS_QUERY_OPTIONS,
  );

  const result = libraryQuery.data;
  const isStaleRouteData = libraryQuery.isPreviousData;
  const items = result?.items ?? [];
  const total = result?.total;

  const activeRouteKey = `${scopeToken}:${encodedRoute}`;
  const settledRouteKeyRef = useRef(activeRouteKey);
  if (!isStaleRouteData) {
    settledRouteKeyRef.current = activeRouteKey;
  }

  // Seed random backdrop from loaded items whenever current tab has no backdrop yet.
  useEffect(() => {
    if (libraryQuery.isLoading || isStaleRouteData || items.length === 0 || bgPickRef.current) return;
    const withArt = items
      .map((item) => itemArtworkUrl(item))
      .filter((url): url is string => Boolean(url));
    if (withArt.length === 0) return;
    const pick = withArt[Math.floor(heroSeedRef.current * withArt.length)]!;
    pushBackdrop(pick);
  }, [items, libraryQuery.isLoading, isStaleRouteData, pushBackdrop]);

  const handleHoverItem = useCallback(
    (item: ItemSummary) => {
      const url = itemArtworkUrl(item);
      if (!url) return;
      window.clearTimeout(hoverBgTimerRef.current);
      hoverBgTimerRef.current = window.setTimeout(() => {
        pushBackdrop(url);
      }, HOVER_BACKDROP_DELAY_MS);
    },
    [pushBackdrop],
  );

  const handleLeaveItem = useCallback(() => {
    window.clearTimeout(hoverBgTimerRef.current);
  }, []);

  // PinyinRail letters & active scroll tracking.
  const [lastLetters, setLastLetters] = useState<{ scope: string; letters: string[] }>();
  const letterScope = `${scopeToken}/${encodeRoute({
    ...state,
    startLetter: '',
    sortBy: 'sort_title',
    desc: false,
    page: 1,
  })}`;

  const derivedLetters = useMemo(() => {
    if (result?.letters) return result.letters;
    if (selectedLibId === undefined && items.length > 0) {
      return Array.from(new Set(items.map((item) => pinyinLetter(item.title, item.sort_title))));
    }
    return undefined;
  }, [result?.letters, selectedLibId, items]);

  const letters =
    derivedLetters ?? (lastLetters?.scope === letterScope ? lastLetters.letters : undefined);

  useEffect(() => {
    if (derivedLetters && !isStaleRouteData) {
      setLastLetters({ scope: letterScope, letters: derivedLetters });
    }
  }, [letterScope, derivedLetters, isStaleRouteData]);

  const [visibleLetter, setVisibleLetter] = useState<{ route: string; letter: string }>();
  const activeLetter =
    state.sortBy === 'sort_title'
      ? visibleLetter?.route === encodedRoute
        ? visibleLetter.letter
        : state.startLetter
      : '';

  // Pulse first matching poster after an async jump finishes loading.
  useEffect(() => {
    const target = pendingPulseLetterRef.current;
    if (!target || libraryQuery.isLoading || isStaleRouteData || items.length === 0) return;
    const grid = resultsGrid.current;
    if (!grid) return;
    const card =
      grid.querySelector<HTMLElement>(`[data-catalog-letter="${target}"]`) ??
      grid.querySelector<HTMLElement>('[data-catalog-letter]');
    if (!card) return;
    pendingPulseLetterRef.current = null;
    pulseCardArtwork(card);
  }, [items, libraryQuery.isLoading, isStaleRouteData, encodedRoute]);

  useEffect(() => {
    if (!items.length || state.sortBy !== 'sort_title' || !browse.pinyin) return;
    const grid = resultsGrid.current;
    if (!grid) return;
    let frame = 0;
    const update = () => {
      frame = 0;
      if (Date.now() < azLockUntilRef.current) return;
      const top = (toolbarRef.current?.getBoundingClientRect().bottom ?? 0) + 12;
      const cards = grid.querySelectorAll<HTMLElement>('[data-catalog-letter]');
      if (cards.length === 0) return;
      let low = 0;
      let high = cards.length;
      while (low < high) {
        const middle = Math.floor((low + high) / 2);
        if (cards[middle]!.getBoundingClientRect().bottom > top) high = middle;
        else low = middle + 1;
      }
      const viewport = document.scrollingElement;
      const atEnd =
        viewport &&
        viewport.scrollHeight > viewport.clientHeight &&
        viewport.scrollTop + viewport.clientHeight >= viewport.scrollHeight - 1;
      const letter = cards[atEnd ? cards.length - 1 : Math.min(low, cards.length - 1)]?.dataset.catalogLetter;
      if (letter) {
        setVisibleLetter((previous) =>
          previous?.route === encodedRoute && previous.letter === letter
            ? previous
            : { route: encodedRoute, letter },
        );
      }
    };
    const schedule = () => {
      if (!frame) frame = window.requestAnimationFrame(update);
    };
    schedule();
    const resize =
      typeof ResizeObserver !== 'undefined' ? new ResizeObserver(schedule) : undefined;
    resize?.observe(grid);
    window.addEventListener('scroll', schedule, { passive: true });
    return () => {
      window.cancelAnimationFrame(frame);
      resize?.disconnect();
      window.removeEventListener('scroll', schedule);
    };
  }, [items, encodedRoute, state.sortBy, browse.pinyin]);

  const jumpToLetter = useCallback(
    (letter: string, smooth = true) => {
      const grid = resultsGrid.current;
      if (state.sortBy === 'sort_title' && !state.desc && grid) {
        const existing = grid.querySelector<HTMLElement>(`[data-catalog-letter="${letter}"]`);
        if (existing) {
          const offsetTop = (toolbarRef.current?.getBoundingClientRect().bottom ?? 120) + 16;
          const targetY = Math.max(0, window.scrollY + existing.getBoundingClientRect().top - offsetTop);
          azLockUntilRef.current = Date.now() + (smooth ? 700 : 120);
          setVisibleLetter({ route: encodedRoute, letter });
          window.scrollTo({ top: targetY, behavior: smooth ? 'smooth' : 'auto' });
          pulseCardArtwork(existing);
          return;
        }
      }
      pendingPulseLetterRef.current = letter;
      azLockUntilRef.current = Date.now() + (smooth ? 700 : 120);
      if (state.sortBy !== 'sort_title' || state.desc || state.startLetter !== letter) {
        change({ sortBy: 'sort_title', desc: false, startLetter: letter });
      } else {
        window.scrollTo({ top: 0, behavior: smooth ? 'smooth' : 'auto' });
      }
    },
    [state.sortBy, state.desc, state.startLetter, encodedRoute, change],
  );

  // Determine which empty-state proposal applies.
  const esLib =
    isCategoryEmptyNoLibs ||
    allMultiLibsEmpty ||
    (!isMultiLib &&
      !hasFilters &&
      !state.startLetter &&
      !libraryQuery.isLoading &&
      !isStaleRouteData &&
      !libraryQuery.error &&
      result !== undefined &&
      total === 0);

  const esTab =
    !esLib &&
    isMultiLib &&
    selectedLibId !== undefined &&
    !hasFilters &&
    !state.startLetter &&
    (activeLibrary?.item_count === 0 ||
      (!libraryQuery.isLoading &&
        !isStaleRouteData &&
        !libraryQuery.error &&
        result !== undefined &&
        items.length === 0));

  const esWatched =
    !esLib &&
    !esTab &&
    !libraryQuery.isLoading &&
    !isStaleRouteData &&
    !libraryQuery.error &&
    items.length === 0 &&
    onlyUnwatchedActive;

  const esFilter =
    !esLib &&
    !esTab &&
    !esWatched &&
    !libraryQuery.isLoading &&
    !isStaleRouteData &&
    !libraryQuery.error &&
    items.length === 0 &&
    (hasFilters || Boolean(state.startLetter));

  const activeChips: EmptyStateChip[] = [];
  if (state.minHeight) {
    activeChips.push({
      key: 'res',
      label: resolutionLabel(state.minHeight),
      onRemove: () => change({ minHeight: '' }),
    });
  }
  if (state.videoRange) {
    activeChips.push({
      key: 'range',
      label: VIDEO_RANGE_LABELS[state.videoRange],
      onRemove: () => change({ videoRange: '' }),
    });
  }
  if (state.status === 'unwatched') {
    activeChips.push({
      key: 'unwatched',
      label: '只看未看完',
      onRemove: () => change({ status: '' }),
    });
  } else if (state.status === 'watched') {
    activeChips.push({
      key: 'watched',
      label: '已看完',
      onRemove: () => change({ status: '' }),
    });
  }
  if (state.codec) {
    activeChips.push({
      key: 'codec',
      label: CODEC_LABELS[state.codec] ?? state.codec.toUpperCase(),
      onRemove: () => change({ codec: '' }),
    });
  }
  if (state.decade) {
    activeChips.push({
      key: 'decade',
      label: DECADE_LABELS[state.decade] ?? state.decade,
      onRemove: () => change({ decade: '' }),
    });
  }
  if (state.genre) {
    activeChips.push({
      key: 'genre',
      label: state.genre,
      onRemove: () => change({ genre: '' }),
    });
  }
  if (state.tag) {
    activeChips.push({
      key: 'tag',
      label: state.tag,
      onRemove: () => change({ tag: '' }),
    });
  }
  if (state.startLetter) {
    activeChips.push({
      key: 'letter',
      label: `首字母 ${state.startLetter}`,
      onRemove: () => change({ startLetter: '' }),
    });
  }

  const clearFilters = () => {
    const { kind, status, favoriteOnly, minHeight, videoRange, codec, decade, genre, tag } = DEFAULT_LIBRARY_QUERY;
    change({ kind, status, favoriteOnly, minHeight, videoRange, codec, decade, genre, tag, startLetter: '' });
  };

  const sortOption =
    SORT_OPTIONS.find((option) => option.field === state.sortBy) ?? SORT_OPTIONS[0]!;

  const libTabCounts = useMemo(() => {
    const perLib: Record<number, number> = {};
    for (const entry of matchingLibraries) {
      perLib[entry.id] = hasFilters
        ? tabCountsQuery.data?.[entry.id] ?? entry.item_count
        : entry.item_count;
    }
    const allTotal =
      selectedLibId === undefined && !isStaleRouteData && result?.total !== undefined
        ? result.total
        : Object.values(perLib).reduce((sum, count) => sum + count, 0);
    return { perLib, allTotal };
  }, [matchingLibraries, hasFilters, tabCountsQuery.data, selectedLibId, isStaleRouteData, result?.total]);

  const showPinyinRail =
    !esLib &&
    !esTab &&
    !libraryQuery.isLoading &&
    !libraryQuery.error &&
    items.length > 0 &&
    activeLibrary?.kind !== 'music' &&
    Boolean(letters?.length);

  const toolbarClasses = [
    'catalog-toolbar',
    esLib ? 'is-hidden' : '',
    esTab ? 'no-tools' : '',
  ]
    .filter(Boolean)
    .join(' ');

  const tabWrapClasses = [
    'catalog-genres-wrap',
    railEdges.left ? 'has-left' : '',
    railEdges.right ? 'has-right' : '',
  ]
    .filter(Boolean)
    .join(' ');

  return (
    <div className="page page--library catalog-handoff catalog-handoff--library">
      <div className="cat-bg" ref={bgRef} aria-hidden="true">
        {!esLib && !esTab && (bgSlots.a || bgSlots.b) && (
          <div className="cat-art">
            {bgSlots.a && (
              <img
                src={bgSlots.a}
                alt=""
                decoding="async"
                className={bgSlots.top === 'a' ? 'is-active' : undefined}
                onError={(event) => {
                  event.currentTarget.style.opacity = '0';
                }}
              />
            )}
            {bgSlots.b && (
              <img
                src={bgSlots.b}
                alt=""
                decoding="async"
                className={bgSlots.top === 'b' ? 'is-active' : undefined}
                onError={(event) => {
                  event.currentTarget.style.opacity = '0';
                }}
              />
            )}
          </div>
        )}
        <div className="cat-shade" />
        <div className="cat-veil" />
      </div>

      <h1 className="sr-only">{srTitle}</h1>

      <div
        className={toolbarClasses}
        ref={toolbarRef}
        data-scrolled={scrolled ? 'true' : 'false'}
      >
        {isMultiLib ? (
          <div className={tabWrapClasses}>
            {railEdges.left && (
              <button
                type="button"
                className="catalog-rail-arrow is-left"
                aria-label="向左滚动媒体库"
                onClick={() => moveTabRail(-1)}
              >
                <Icon name="back" size={14} />
              </button>
            )}
            <div className="catalog-genres" role="tablist" aria-label="媒体库" ref={tabRailRef}>
              <button
                type="button"
                role="tab"
                aria-selected={selectedLibId === undefined}
                className={
                  selectedLibId === undefined
                    ? 'is-active'
                    : libTabCounts.allTotal === 0
                      ? 'is-zero'
                      : undefined
                }
                onClick={() => change({ libId: undefined })}
              >
                全部
                <small className="catalog-tab-n">
                  {libTabCounts.allTotal.toLocaleString('zh-CN')}
                </small>
                <span className="catalog-tab-line" aria-hidden="true" />
              </button>
              {matchingLibraries.map((entry) => {
                const count = libTabCounts.perLib[entry.id] ?? entry.item_count;
                const isActive = selectedLibId === entry.id;
                const cls = [isActive ? 'is-active' : '', !isActive && count === 0 ? 'is-zero' : '']
                  .filter(Boolean)
                  .join(' ');
                return (
                  <button
                    type="button"
                    role="tab"
                    key={entry.id}
                    aria-selected={isActive}
                    className={cls || undefined}
                    onClick={() => change({ libId: entry.id })}
                  >
                    {entry.name}
                    <small className="catalog-tab-n">{count.toLocaleString('zh-CN')}</small>
                    <span className="catalog-tab-line" aria-hidden="true" />
                  </button>
                );
              })}
            </div>
            {railEdges.right && (
              <button
                type="button"
                className="catalog-rail-arrow is-right"
                aria-label="向右滚动媒体库"
                onClick={() => moveTabRail(1)}
              >
                <Icon name="chevronRight" size={14} />
              </button>
            )}
          </div>
        ) : (
          <span
            className={`catalog-total${total === undefined || total === 0 ? ' is-hidden' : ''}`}
            aria-live="polite"
          >
            {total !== undefined ? `共 ${total.toLocaleString('zh-CN')} 部` : ''}
          </span>
        )}

        <div className="catalog-tools" ref={panelAnchor}>
          {offset > 0 && (
            <button
              type="button"
              className="catalog-tool catalog-tool--chip"
              onClick={() => change({ page: 1 })}
            >
              <span>返回开头</span>
            </button>
          )}
          {state.startLetter && (
            <button
              type="button"
              className="catalog-tool catalog-tool--chip"
              aria-label="清除字母跳转"
              onClick={() => change({ startLetter: '' })}
            >
              <span>{state.startLetter}</span>
              <Icon name="close" size={14} />
            </button>
          )}
          <div className="catalog-menu-anchor">
            <button
              type="button"
              ref={sortButton}
              className={`catalog-tool${panel === 'sort' ? ' is-open' : ''}`}
              aria-label={`排序：${sortOption.label}`}
              aria-haspopup="menu"
              aria-expanded={panel === 'sort'}
              aria-controls={panel === 'sort' ? 'library-sort-menu' : undefined}
              onClick={() => setPanel(panel === 'sort' ? null : 'sort')}
            >
              <Icon name="sortLines" size={16} />
              <span>{sortOption.label}</span>
              <Icon name="chevronDown" size={14} />
            </button>
            {panel === 'sort' && (
              <div
                id="library-sort-menu"
                className="catalog-menu catalog-menu--sort"
                role="menu"
                aria-label="排序方式"
              >
                <div className="catalog-menu-label">排序方式</div>
                {SORT_OPTIONS.map((option) => {
                  const selected = state.sortBy === option.field;
                  return (
                    <button
                      key={option.field}
                      type="button"
                      role="menuitemradio"
                      aria-checked={selected}
                      onClick={() => {
                        setPanel(null);
                        change({ sortBy: option.field, desc: option.desc });
                      }}
                    >
                      <span>{option.label}</span>
                      {selected && <Icon name="check" size={16} />}
                    </button>
                  );
                })}
              </div>
            )}
          </div>

          <div className="catalog-menu-anchor">
            <button
              type="button"
              ref={filterButton}
              className={`catalog-tool${panel === 'filter' ? ' is-open' : ''}`}
              aria-label={hasFilters ? '筛选（已启用）' : '筛选'}
              aria-expanded={panel === 'filter'}
              aria-controls={panel === 'filter' ? 'library-filter-menu' : undefined}
              onClick={() => setPanel(panel === 'filter' ? null : 'filter')}
            >
              <span className="catalog-filter-icon">
                <Icon name="sliders" size={16} />
                {hasFilters && <i aria-hidden="true" />}
              </span>
              <span>筛选</span>
            </button>
            {panel === 'filter' && (
              <div
                id="library-filter-menu"
                className="catalog-menu catalog-menu--filter"
                role="dialog"
                aria-label="筛选"
              >
                <div className="catalog-menu-label">画质</div>
                <div className="catalog-resolution" role="group" aria-label="画质">
                  {QUALITY_OPTIONS.map((option) => {
                    const isActive =
                      state.minHeight === option.minHeight && state.videoRange === option.videoRange;
                    return (
                      <button
                        key={option.key}
                        type="button"
                        className={isActive ? 'is-active' : undefined}
                        aria-pressed={isActive}
                        onClick={() =>
                          change({ minHeight: option.minHeight, videoRange: option.videoRange })
                        }
                      >
                        {option.label}
                      </button>
                    );
                  })}
                </div>
                <button
                  type="button"
                  role="switch"
                  aria-checked={isUnwatchedOnly}
                  className="catalog-unwatched"
                  onClick={() => change({ status: isUnwatchedOnly ? '' : 'unwatched' })}
                >
                  <span>只看未看完</span>
                  <span
                    className={`catalog-switch${isUnwatchedOnly ? ' is-on' : ''}`}
                    aria-hidden="true"
                  >
                    <i />
                  </span>
                </button>
                {hasFilters && (
                  <button type="button" className="catalog-clear" onClick={clearFilters}>
                    清除筛选
                  </button>
                )}
              </div>
            )}
          </div>
        </div>
      </div>

      <div className="catalog-results">
        {showPinyinRail && letters && (
          <PinyinRail letters={letters} active={activeLetter} onJump={jumpToLetter} />
        )}

        {esLib ? (
          <EmptyState
            variant="catalog"
            icon={emptyIcon}
            title={isSeries ? '还没有剧集' : '还没有电影'}
            actions={
              isAdmin
                ? [
                    {
                      label: '去管理后台添加媒体库',
                      icon: 'externalLink',
                      href: '/admin/',
                      target: '_blank',
                      title: '在新标签页打开管理端',
                      variant: 'primary',
                    },
                  ]
                : undefined
            }
          />
        ) : esTab ? (
          <EmptyState
            variant="catalog"
            icon={emptyIcon}
            title={`「${activeLibrary?.name ?? ''}」里还没有${noun}`}
            actions={[
              {
                label: `查看全部${noun}`,
                variant: 'primary',
                onClick: () => change({ libId: undefined }),
              },
            ]}
          />
        ) : libraryQuery.error ? (
          <CatalogError retry={() => void libraryQuery.refetch()} />
        ) : libraryQuery.isLoading || (isStaleRouteData && items.length === 0) ? (
          <div className="catalog-skeleton-grid" aria-busy="true" aria-label="正在加载媒体库">
            <CatalogSkeletonCards count={INITIAL_SKELETON_COUNT} />
          </div>
        ) : items.length > 0 ? (
          <div className="media-grid catalog-handoff__posters" ref={resultsGrid}>
            <PosterPage
              key={settledRouteKeyRef.current}
              libraryId={selectedLibId}
              category={category}
              browse={browse}
              queryKey={queryKey}
              items={items}
              cursor={isStaleRouteData ? undefined : result?.next_cursor}
              nextOffset={
                isStaleRouteData
                  ? undefined
                  : selectedLibId === undefined
                    ? offset + items.length
                    : undefined
              }
              total={result?.total}
              onOpenItem={onOpenItem}
              onPlayItem={onPlayItem}
              onHoverItem={handleHoverItem}
              onLeaveItem={handleLeaveItem}
            />
          </div>
        ) : esWatched ? (
          <EmptyState
            variant="catalog"
            icon="checkCircle"
            title={`这里的${noun}都看完了`}
            actions={[
              {
                label: '显示已看完的',
                variant: 'primary',
                onClick: () => change({ status: '' }),
              },
            ]}
          />
        ) : esFilter ? (
          <EmptyState
            variant="catalog"
            icon="sliders"
            title={`没有符合条件的${noun}`}
            chips={activeChips}
            actions={[
              {
                label: '清除全部筛选',
                variant: 'secondary',
                onClick: clearFilters,
              },
            ]}
          />
        ) : (
          <EmptyState
            variant="catalog"
            icon={emptyIcon}
            title={`「${srTitle}」里还没有${noun}`}
          />
        )}
      </div>
    </div>
  );
}
