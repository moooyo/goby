import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState, type PointerEvent as ReactPointerEvent, type RefObject } from 'react';
import { EmptyState, Icon, MediaImage, PosterGrid } from '../components';
import { useApp } from '../context';
import { api, ApiError } from '../lib/api';
import { useLibraryRefresh } from '../lib/libraryRefresh';
import type { ItemQuery, ItemsResponse, MediaItem, SearchHint } from '../types';
import './catalog.css';

type CatalogKind = 'movies' | 'series' | 'favorites' | 'search';
type SortKey = 'DateCreated' | 'CommunityRating' | 'ProductionYear' | 'SortName';
type FavoriteKind = 'all' | 'Movie' | 'Series';
type VideoFilter = 'all' | '4k' | 'hdr' | 'hlg' | 'dolby-vision';
type CatalogResponse = ItemsResponse & { hints?: SearchHint[]; received: number };
type ListRead = 'initial' | 'more' | 'refresh';
type GenreCard = { image?: MediaItem; count: number };
interface PinyinEntry { id: string; name: string; letter: string }
interface PinyinIndex { entries: PinyinEntry[]; firstIndex: Map<string, number>; letters: Set<string>; total: number }

const PAGE_SIZE = 48;
const WALL_PAGE_SIZE_DESKTOP = 36;
const WALL_PAGE_SIZE_MOBILE = 12;
const CATALOG_FIELDS = 'ProductionYear,Genres,PrimaryImageAspectRatio,ChildCount,DateCreated';
const MAX_ITEM_LIMIT = 1000;
const AZ_LETTERS = ['#', ...'ABCDEFGHIJKLMNOPQRSTUVWXYZ'];
const PINYIN_ANCHORS = ['阿', '芭', '擦', '搭', '蛾', '发', '噶', '哈', '击', '喀', '垃', '妈', '拿', '哦', '啪', '期', '然', '撒', '塌', '挖', '昔', '压', '匝'];
const PINYIN_INITIALS = 'ABCDEFGHJKLMNOPQRSTWXYZ';
const ZH_COLLATOR = new Intl.Collator('zh-Hans-CN-u-co-pinyin', { sensitivity: 'base', numeric: true });

const VIDEO_FILTERS: Array<{ value: VideoFilter; label: string; range?: string }> = [
  { value: 'all', label: '全部' },
  { value: '4k', label: '4K' },
  { value: 'hdr', label: 'HDR', range: 'Hdr10,Hdr10Plus' },
  { value: 'hlg', label: 'HLG', range: 'HyperLogGamma' },
  { value: 'dolby-vision', label: 'Dolby Vision', range: 'DolbyVision' },
];
const SORTS: Array<{ value: SortKey; label: string }> = [
  { value: 'DateCreated', label: '最近添加' },
  { value: 'CommunityRating', label: '评分' },
  { value: 'ProductionYear', label: '年份' },
  { value: 'SortName', label: '名称' },
];

function itemInitial(item: { Name?: string; SortName?: string }): string {
  const raw = (item.Name || item.SortName || '').trim();
  if (!raw) return '#';
  const ch = raw[0];
  if (/[A-Za-z]/.test(ch)) return ch.toUpperCase();
  if (/[0-9]/.test(ch)) return '#';
  if (/[一-鿿]/.test(ch)) {
    if (ZH_COLLATOR.compare(ch, PINYIN_ANCHORS[0]) < 0) return '#';
    for (let i = PINYIN_ANCHORS.length - 1; i >= 0; i--) {
      if (ZH_COLLATOR.compare(ch, PINYIN_ANCHORS[i]) >= 0) return PINYIN_INITIALS[i];
    }
    return '#';
  }
  return '#';
}

function pickRandomHero(list: MediaItem[]): MediaItem | null {
  if (!list.length) return null;
  const withBackdrop = list.filter(item => item.BackdropImageTags?.length);
  const pool = withBackdrop.length ? withBackdrop : list;
  return pool[Math.floor(Math.random() * pool.length)] ?? null;
}

function readStored<T,>(key: string, fallback: T): T {
  try {
    const raw = localStorage.getItem(key);
    return raw ? JSON.parse(raw) as T : fallback;
  } catch {
    return fallback;
  }
}

function saveStored(key: string, value: unknown) {
  try { localStorage.setItem(key, JSON.stringify(value)); } catch { /* Preferences remain usable without browser storage. */ }
}

function accessLost(reason: unknown) {
  return reason instanceof ApiError && (reason.status === 403 || reason.status === 404);
}

function loadingError(reason: unknown, background: boolean) {
  if (reason instanceof ApiError && reason.status === 403) return '没有访问这些影片的权限。';
  if (reason instanceof ApiError && reason.status === 401) return '登录已过期，请重新登录。';
  return background ? '暂时无法刷新影片，请检查服务器连接后重试。' : '暂时无法加载影片，请检查服务器连接后重试。';
}

function appendUnique<T>(previous: T[], next: T[], key: (entry: T) => string) {
  const seen = new Set(previous.map(key));
  return [...previous, ...next.filter(entry => {
    const id = key(entry);
    if (seen.has(id)) return false;
    seen.add(id);
    return true;
  })];
}

function hintKey(hint: SearchHint): string { return `${hint.GobyReference.Kind}:${hint.GobyReference.Id}`; }

function hintItem(hint: SearchHint): MediaItem {
  return { Id: hint.GobyReference.Id, Name: hint.Name, Type: hint.Type, ProductionYear: hint.ProductionYear,
    ImageTags: { ...(hint.PrimaryImageTag ? { Primary: hint.PrimaryImageTag } : {}), ...(hint.ThumbImageTag ? { Thumb: hint.ThumbImageTag } : {}) },
    BackdropImageTags: hint.BackdropImageTag ? [hint.BackdropImageTag] : undefined, PrimaryImageAspectRatio: hint.PrimaryImageAspectRatio };
}

function SearchEntityImage({ hint }: { hint: SearchHint }) {
  const [failed, setFailed] = useState(false);
  const path = hint.PrimaryImageUrl || hint.ThumbImageUrl;
  useEffect(() => setFailed(false), [path]);
  return <span className="catalog-entity-image">{path && !failed ? <img src={api.mediaUrl(path)} alt="" loading="lazy" onError={() => setFailed(true)} /> : hint.Type === 'Person' ? Array.from(hint.Name)[0] : <Icon name="film" size={18} />}</span>;
}

function VideoFilterOptions({ value, onChange }: { value: VideoFilter; onChange: (value: VideoFilter) => void }) {
  return <div className="catalog-resolution" aria-label="画质筛选">{VIDEO_FILTERS.map(option => <button key={option.value} className={value === option.value ? 'is-active' : ''} aria-pressed={value === option.value} onClick={() => onChange(option.value)}>{option.label}</button>)}</div>;
}

function useRailControls(ref: RefObject<HTMLDivElement | null>, contentKey: string) {
  const [edges, setEdges] = useState({ left: false, right: false });
  useEffect(() => {
    const rail = ref.current;
    if (!rail) return;
    const update = () => {
      const left = rail.scrollLeft > 1;
      const right = rail.scrollWidth - rail.clientWidth - rail.scrollLeft > 2;
      setEdges(previous => previous.left === left && previous.right === right ? previous : { left, right });
    };
    update();
    const observer = new ResizeObserver(update);
    observer.observe(rail);
    Array.from(rail.children).forEach(child => observer.observe(child));
    rail.addEventListener('scroll', update, { passive: true });
    return () => { observer.disconnect(); rail.removeEventListener('scroll', update); };
  }, [ref, contentKey]);
  const move = (direction: number) => {
    const rail = ref.current;
    rail?.scrollBy({ left: direction * rail.clientWidth * .7, behavior: matchMedia('(prefers-reduced-motion: reduce)').matches ? 'auto' : 'smooth' });
  };
  return { ...edges, move };
}

function RailArrows({ label, controls }: { label: string; controls: ReturnType<typeof useRailControls> }) {
  return <>{([-1, 1] as const).map(direction => {
    const available = direction < 0 ? controls.left : controls.right;
    return <button key={direction} className={`catalog-rail-arrow ${direction < 0 ? 'is-left' : 'is-right'}`} hidden={!available} aria-label={`向${direction < 0 ? '左' : '右'}浏览${label}`} onClick={() => controls.move(direction)}><Icon name={direction < 0 ? 'chevronLeft' : 'chevronRight'} size={16}/></button>;
  })}</>;
}

function CatalogView({ kind }: { kind: CatalogKind }) {
  const { session, revision, setBackdrop } = useApp();
  const storagePrefix = `goby.catalog.${session?.ServerId ?? ''}.${session?.User.Id ?? ''}`;
  const wall = kind === 'movies' || kind === 'series';
  const isSearch = kind === 'search';
  const isFavorites = kind === 'favorites';
  const wallPageSize = typeof window !== 'undefined' && window.innerWidth < 720 ? WALL_PAGE_SIZE_MOBILE : WALL_PAGE_SIZE_DESKTOP;
  const pageSize = wall ? wallPageSize : PAGE_SIZE;

  const [library, setLibrary] = useState(() => readStored(`${storagePrefix}.${kind}.library`, ''));
  const [libraries, setLibraries] = useState<MediaItem[]>([]);
  const [libraryCounts, setLibraryCounts] = useState<Record<string, number>>({});
  const [allLibraryTotal, setAllLibraryTotal] = useState<number>();
  const [libraryTotal, setLibraryTotal] = useState<number>();
  const [genres, setGenres] = useState<MediaItem[]>([]);
  const [genreFilter, setGenreFilter] = useState({ name: '', id: '' });
  const genre = genreFilter.name;
  const setGenre = (name: string, id = '') => setGenreFilter({ name, id });
  const [sort, setSort] = useState<SortKey>('DateCreated');
  const [unwatched, setUnwatched] = useState(false);
  const [videoFilter, setVideoFilter] = useState<VideoFilter>('all');
  const [favoriteKind, setFavoriteKind] = useState<FavoriteKind>('all');
  const [favoriteCounts, setFavoriteCounts] = useState<{ all?: number; Movie?: number; Series?: number }>({});
  const [term, setTerm] = useState('');
  const [query, setQuery] = useState('');
  const [hints, setHints] = useState<SearchHint[]>([]);
  const [person, setPerson] = useState<MediaItem | null>(null);
  const [year, setYear] = useState('');
  const [yearInput, setYearInput] = useState('');
  const [recentSearches, setRecentSearches] = useState<string[]>(() => readStored(`${storagePrefix}.searches`, []));
  const [genreCards, setGenreCards] = useState<Record<string, GenreCard>>({});
  const [searchLibraryTotal, setSearchLibraryTotal] = useState<number>();
  const [items, setItems] = useState<MediaItem[]>([]);
  const [total, setTotal] = useState(0);
  const [browseBackdrop, setBrowseBackdrop] = useState<MediaItem | null>(null);
  const [received, setReceived] = useState(0);
  const [reading, setReading] = useState<ListRead | null>(null);
  const loading = reading === 'initial';
  const loadingMore = reading === 'more';
  const [error, setError] = useState<{ message: string; retry: ListRead } | null>(null);
  const [menu, setMenu] = useState<'sort' | 'filter' | 'year' | null>(null);
  const [azIndex, setAzIndex] = useState<PinyinIndex | null>(null);
  const [currentLetter, setCurrentLetter] = useState('');
  const [azBubble, setAzBubble] = useState<{ letter: string; y: number } | null>(null);

  const listRead = useRef<AbortController | null>(null);
  const metaRead = useRef<AbortController | null>(null);
  const countsRead = useRef<AbortController | null>(null);
  const pinyinCache = useRef<{ key: string; controller: AbortController; promise: Promise<PinyinIndex> } | null>(null);
  const pagination = useRef({ received: 0, depth: pageSize });
  const genreScope = useRef('');
  const libraryTabsRef = useRef<HTMLDivElement>(null);
  const menuRef = useRef<HTMLDivElement>(null);
  const searchRef = useRef<HTMLInputElement>(null);
  const sentinelRef = useRef<HTMLDivElement>(null);
  const azRailRef = useRef<HTMLDivElement>(null);
  const azDragging = useRef(false);
  const azLastDragLetter = useRef('');
  const azBubbleTimer = useRef<ReturnType<typeof setTimeout> | undefined>(undefined);
  const azLockUntil = useRef(0);
  const hoverBackdropTimer = useRef<ReturnType<typeof setTimeout> | undefined>(undefined);
  const hoverPreloadToken = useRef(0);
  const currentHero = useRef<MediaItem | null>(null);
  const heroLibrary = useRef<string | null>(null);
  const pendingJump = useRef<{ letter: string; smooth: boolean } | null>(null);
  const pendingScrollTarget = useRef<{ id: string; smooth: boolean } | null>(null);

  const hasSearchFilters = Boolean(genre || person || year || videoFilter !== 'all');
  const hasSearch = Boolean(query || hasSearchFilters);
  const showingHints = isSearch && Boolean(query) && !hasSearchFilters;
  const entities = showingHints ? hints.filter(entry => entry.GobyReference.Kind === 'Entity') : [];
  const activeFilterCount = Number(unwatched) + Number(videoFilter !== 'all');
  const orderedGenres = useMemo(
    () => [...genres].sort((first, second) => (genreCards[second.Id || second.Name]?.count ?? -1) - (genreCards[first.Id || first.Name]?.count ?? -1)),
    [genres, genreCards],
  );
  const libraryControls = useRailControls(libraryTabsRef, libraries.map(item => `${item.Id}:${item.Name}:${libraryCounts[item.Id] ?? ''}`).join('\0'));
  const videoFilterLabel = VIDEO_FILTERS.find(option => option.value === videoFilter)?.label ?? '全部';
  const searchContext = [person ? `${person.Name}的作品` : '', genre, year ? `${year} 年` : '', videoFilter !== 'all' ? videoFilterLabel : ''].filter(Boolean).join(' · ');

  const scope = `${kind}:${library}`;
  const itemTypes = kind === 'movies' ? 'Movie' : kind === 'series' ? 'Series' : 'Movie,Series';
  const indexKey = `${kind}:${library}:${unwatched ? '1' : '0'}:${videoFilter}`;

  useLayoutEffect(() => {
    setBackdrop(null, wall ? 'catalog' : 'blur');
  }, [setBackdrop, wall]);

  useEffect(() => () => {
    clearTimeout(hoverBackdropTimer.current);
    clearTimeout(azBubbleTimer.current);
    pinyinCache.current?.controller.abort();
    pinyinCache.current = null;
  }, []);

  const readMetadata = useCallback(async (connection?: AbortSignal, current: () => boolean = () => true) => {
    if (!api.matchesSession(session) || connection?.aborted || !current()) return;
    metaRead.current?.abort();
    const request = new AbortController();
    metaRead.current = request;
    const signal = AbortSignal.any([request.signal, connection ?? AbortSignal.timeout(15_000)]);
    const active = () => !signal.aborted && api.matchesSession(session) && current();
    const reads: Promise<unknown>[] = [];
    if (wall) {
      reads.push(api.views(signal).then(response => {
        if (!active()) return;
        const relevant = response.Items.filter(item => !item.CollectionType || item.CollectionType === 'mixed' || item.CollectionType === (kind === 'movies' ? 'movies' : 'tvshows'));
        setLibraries(relevant);
        if (library && !relevant.some(item => item.Id === library)) {
          setLibrary('');
          saveStored(`${storagePrefix}.${kind}.library`, '');
        }
      }));
      reads.push(api.items({ IncludeItemTypes: itemTypes, Recursive: true, Limit: 0 }, signal).then(response => {
        if (!active()) return;
        setAllLibraryTotal(response.TotalRecordCount);
        if (!library) setLibraryTotal(response.TotalRecordCount);
      }).catch(reason => {
        if (!active() || !accessLost(reason)) return;
        setAllLibraryTotal(undefined);
        if (!library) setLibraryTotal(undefined);
      }));
      if (library) {
        reads.push(api.items({ ParentId: library, IncludeItemTypes: itemTypes, Recursive: true, Limit: 0 }, signal).then(response => {
          if (active()) setLibraryTotal(response.TotalRecordCount);
        }).catch(reason => { if (active() && accessLost(reason)) setLibraryTotal(undefined); }));
      }
    }
    if (isSearch) {
      reads.push(api.genres(undefined, itemTypes, signal).then(response => {
        if (active()) { genreScope.current = scope; setGenres(response.Items); }
      }).catch(reason => { if (active() && accessLost(reason)) { setGenres([]); setGenreCards({}); } }));
    }
    if (isSearch || isFavorites) {
      reads.push(api.items({ IncludeItemTypes: 'Movie,Series', Recursive: true, Limit: 1, SortBy: 'DateCreated', SortOrder: 'Descending' }, signal).then(response => {
        if (!active()) return;
        setBrowseBackdrop(response.Items[0] ?? null);
        if (isSearch) setSearchLibraryTotal(response.TotalRecordCount);
      }).catch(reason => { if (active() && accessLost(reason)) setBrowseBackdrop(null); }));
    }
    if (isFavorites) {
      reads.push(Promise.all([
        api.favorites({ IncludeItemTypes: 'Movie,Series', Limit: 0 }, signal),
        api.favorites({ IncludeItemTypes: 'Movie', Limit: 0 }, signal),
        api.favorites({ IncludeItemTypes: 'Series', Limit: 0 }, signal),
      ]).then(([all, movies, series]) => {
        if (active()) setFavoriteCounts({ all: all.TotalRecordCount, Movie: movies.TotalRecordCount, Series: series.TotalRecordCount });
      }).catch(reason => { if (active() && accessLost(reason)) setFavoriteCounts({}); }));
    }
    await Promise.allSettled(reads);
  }, [wall, isSearch, isFavorites, kind, library, itemTypes, scope, session, storagePrefix]);

  useLayoutEffect(() => {
    genreScope.current = '';
    if (isSearch) {
      setGenres([]);
      setGenreCards({});
    }
    setLibraryTotal(undefined);
  }, [scope, isSearch]);

  useLayoutEffect(() => {
    void readMetadata();
    return () => metaRead.current?.abort();
  }, [readMetadata, revision]);
  useLibraryRefresh(true, readMetadata);

  // Filtered counts per library tab on Movies / Series.
  useEffect(() => {
    if (!wall || libraries.length <= 1 || !api.matchesSession(session)) return;
    countsRead.current?.abort();
    const request = new AbortController();
    countsRead.current = request;
    const active = () => !request.signal.aborted && api.matchesSession(session);
    const tabs = [{ Id: '' }, ...libraries];
    const range = VIDEO_FILTERS.find(option => option.value === videoFilter)?.range;
    void Promise.all(tabs.map(tab => api.items({
      ParentId: tab.Id || undefined,
      IncludeItemTypes: itemTypes,
      Recursive: true,
      Limit: 0,
      IsPlayed: unwatched ? false : undefined,
      Is4K: videoFilter === '4k' ? true : undefined,
      ExtendedVideoTypes: range,
      GobyAggregateVideoFilters: kind === 'series' && videoFilter !== 'all' ? true : undefined,
    }, request.signal).then(response => [tab.Id, response.TotalRecordCount] as const).catch(() => null))).then(results => {
      if (!active()) return;
      const next: Record<string, number> = {};
      for (const entry of results) {
        if (entry) next[entry[0]] = entry[1];
      }
      setLibraryCounts(next);
    });
    return () => request.abort();
  }, [wall, libraries, itemTypes, kind, unwatched, videoFilter, revision, session]);

  // Lightweight pinyin index for Movies / Series (powers both A-Z rail availability and SortName pagination).
  const getPinyinIndex = useCallback((force = false): Promise<PinyinIndex> => {
    if (!force && pinyinCache.current && pinyinCache.current.key === indexKey) {
      return pinyinCache.current.promise;
    }
    pinyinCache.current?.controller.abort();
    const controller = new AbortController();
    const range = VIDEO_FILTERS.find(option => option.value === videoFilter)?.range;
    const promise = (async (): Promise<PinyinIndex> => {
      const collected: MediaItem[] = [];
      let start = 0;
      let totalCount = 0;
      const batchLimit = 500;
      while (start < 5000) {
        const response = await api.items({
          ParentId: library || undefined,
          IncludeItemTypes: itemTypes,
          Recursive: true,
          Limit: batchLimit,
          StartIndex: start,
          EnableImages: false,
          EnableUserData: false,
          Fields: '',
          IsPlayed: unwatched ? false : undefined,
          Is4K: videoFilter === '4k' ? true : undefined,
          ExtendedVideoTypes: range,
          GobyAggregateVideoFilters: kind === 'series' && videoFilter !== 'all' ? true : undefined,
        }, controller.signal);
        totalCount = response.TotalRecordCount;
        collected.push(...response.Items);
        start += response.Items.length;
        if (!response.Items.length || start >= totalCount) break;
      }
      const unique = appendUnique([], collected, item => item.Id);
      unique.sort((a, b) => ZH_COLLATOR.compare(a.Name || a.SortName || '', b.Name || b.SortName || '') || a.Id.localeCompare(b.Id));
      const entries: PinyinEntry[] = [];
      const firstIndex = new Map<string, number>();
      const letters = new Set<string>();
      unique.forEach((item, idx) => {
        const letter = itemInitial(item);
        entries.push({ id: item.Id, name: item.Name, letter });
        letters.add(letter);
        if (!firstIndex.has(letter)) firstIndex.set(letter, idx);
      });
      const index = { entries, firstIndex, letters, total: unique.length };
      if (!controller.signal.aborted) setAzIndex(index);
      return index;
    })();
    pinyinCache.current = { key: indexKey, controller, promise };
    return promise;
  }, [indexKey, library, itemTypes, unwatched, videoFilter, kind]);

  useEffect(() => {
    if (!wall || !api.matchesSession(session)) return;
    setAzIndex(null);
  }, [wall, session, indexKey]);

  // Populate the A-Z rail index in the background once the initial poster page
  // has landed so it never contends with first-paint artwork or list queries.
  useEffect(() => {
    if (!wall || loading || !items.length || azIndex || !api.matchesSession(session)) return;
    let active = true;
    const timer = window.setTimeout(() => {
      if (!active) return;
      void getPinyinIndex().then(index => {
        if (active) setAzIndex(index);
      }).catch(() => {});
    }, 120);
    return () => { active = false; window.clearTimeout(timer); };
  }, [wall, loading, items.length, azIndex, session, getPinyinIndex]);

  useLayoutEffect(() => {
    if (isFavorites && !loading) {
      if (favoriteCounts.all === 0) setBackdrop(null, 'none');
      else setBackdrop(items[0] ?? browseBackdrop, 'blur');
    } else if (isSearch && !loading) {
      if (searchLibraryTotal === 0 && !hasSearch) setBackdrop(null, 'none');
      else setBackdrop(items[0] ?? browseBackdrop, 'blur');
    }
  }, [isSearch, isFavorites, loading, items, browseBackdrop, favoriteCounts.all, searchLibraryTotal, hasSearch, setBackdrop]);

  useEffect(() => {
    if (isSearch) searchRef.current?.focus();
  }, [isSearch]);

  useEffect(() => {
    if (!isSearch) return;
    const timer = window.setTimeout(() => setQuery(term.trim()), 350);
    return () => window.clearTimeout(timer);
  }, [term, isSearch]);

  useLayoutEffect(() => {
    if (!isSearch || !genres.length || genreScope.current !== scope) return;
    const request = new AbortController();
    const active = () => !request.signal.aborted && api.matchesSession(session);
    let next = 0;
    const cards: Record<string, GenreCard> = {};
    const collect = async () => {
      while (active() && next < genres.length) {
        const item = genres[next++];
        const supplied = item as MediaItem & { ItemCount?: number };
        const count = supplied.ItemCount ?? item.ChildCount ?? item.RecursiveItemCount;
        try {
          const response = await api.items({
            GenreIds: item.Id || undefined, Genres: item.Id ? undefined : item.Name,
            IncludeItemTypes: itemTypes,
            Recursive: true, Limit: 1, SortBy: 'DateCreated', SortOrder: 'Descending',
          }, request.signal);
          if (active()) cards[item.Id || item.Name] = { image: response.Items[0], count: count ?? response.TotalRecordCount };
        } catch { /* Keep the server order when an individual genre count is unavailable. */ }
      }
    };
    void Promise.all(Array.from({ length: Math.min(4, genres.length) }, collect)).then(() => { if (active()) setGenreCards(cards); });
    return () => request.abort();
  }, [genres, isSearch, itemTypes, scope, session]);

  useEffect(() => {
    const tabs = libraryTabsRef.current;
    if (!wall || !tabs) return;
    const revealSelection = () => {
      const selected = tabs.querySelector<HTMLButtonElement>('button[aria-pressed="true"]');
      if (!selected) return;
      const container = tabs.getBoundingClientRect();
      const button = selected.getBoundingClientRect();
      if (button.left < container.left) tabs.scrollLeft += button.left - container.left;
      else if (button.right > container.right - 40) tabs.scrollLeft += button.right - container.right + 40;
    };
    revealSelection();
    const observer = new ResizeObserver(revealSelection);
    observer.observe(tabs);
    return () => observer.disconnect();
  }, [wall, library, libraries.length]);

  useEffect(() => {
    if (!menu) return;
    const close = (event: PointerEvent) => { if (!menuRef.current?.contains(event.target as Node)) setMenu(null); };
    const escape = (event: KeyboardEvent) => { if (event.key === 'Escape') { menuRef.current?.querySelector<HTMLButtonElement>('button[aria-expanded="true"]')?.focus(); setMenu(null); } };
    document.addEventListener('pointerdown', close);
    document.addEventListener('keydown', escape);
    return () => {
      document.removeEventListener('pointerdown', close);
      document.removeEventListener('keydown', escape);
    };
  }, [menu]);

  const personId = person?.Id;
  const fetchPage = useCallback(async (startIndex: number, limit: number, signal: AbortSignal, current: () => boolean, forceIndex = false): Promise<CatalogResponse | undefined> => {
    if (showingHints) {
      const response = await api.searchHints(query, startIndex, limit, signal);
      signal.throwIfAborted();
      if (!current()) return;
      const physical = response.SearchHints.filter(entry => entry.GobyReference.Kind === 'Item');
      const details = physical.length ? await api.items({ Ids: physical.map(entry => entry.GobyReference.Id).join(','), Limit: physical.length }, signal) : undefined;
      const indexed = new Map(details?.Items.map(item => [item.Id, item]));
      const resolvedItems = physical.flatMap(entry => {
        const item = indexed.get(entry.GobyReference.Id);
        return item ? [item] : [];
      });
      return { Items: resolvedItems, hints: response.SearchHints, received: response.SearchHints.length, TotalRecordCount: response.TotalRecordCount };
    }
    if (wall && sort === 'SortName') {
      const index = await getPinyinIndex(forceIndex);
      signal.throwIfAborted();
      if (!current()) return;
      const slice = index.entries.slice(startIndex, startIndex + limit);
      if (!slice.length) return { Items: [], TotalRecordCount: index.total, received: 0 };
      const details = await api.items({ Ids: slice.map(entry => entry.id).join(','), Limit: slice.length, Fields: CATALOG_FIELDS }, signal);
      signal.throwIfAborted();
      if (!current()) return;
      const byId = new Map(details.Items.map(item => [item.Id, item]));
      const ordered = slice.map(entry => byId.get(entry.id)).filter((item): item is MediaItem => Boolean(item));
      return { Items: ordered.length ? ordered : details.Items, TotalRecordCount: index.total, received: slice.length };
    }
    const parameters: ItemQuery = {
      IncludeItemTypes: isFavorites && favoriteKind !== 'all' ? favoriteKind : itemTypes,
      Recursive: true, Limit: limit, StartIndex: startIndex, ParentId: wall ? library || undefined : undefined,
      Fields: CATALOG_FIELDS,
      Genres: isSearch && !genreFilter.id ? genre || undefined : undefined, GenreIds: isSearch ? genreFilter.id || undefined : undefined,
      PersonIds: isSearch ? personId : undefined, Years: isSearch ? year || undefined : undefined, IsPlayed: wall && unwatched ? false : undefined,
      Is4K: videoFilter === '4k' ? true : undefined, ExtendedVideoTypes: VIDEO_FILTERS.find(option => option.value === videoFilter)?.range,
      GobyAggregateVideoFilters: (kind === 'series' || isSearch) && videoFilter !== 'all' ? true : undefined,
      SortBy: isSearch ? 'SortName' : sort, SortOrder: isSearch || sort === 'SortName' ? 'Ascending' : 'Descending',
    };
    const response = await (isFavorites ? api.favorites(parameters, signal) : api.items(parameters, signal));
    return { ...response, received: response.Items.length };
  }, [showingHints, query, wall, sort, getPinyinIndex, isFavorites, favoriteKind, itemTypes, library, isSearch, genreFilter.id, genre, personId, year, unwatched, videoFilter, kind]);

  const readResults = useCallback(async (mode: ListRead, connection?: AbortSignal, current: () => boolean = () => true, desiredTarget?: number) => {
    if (!api.matchesSession(session) || connection?.aborted || !current()) return;
    listRead.current?.abort();
    const request = new AbortController();
    listRead.current = request;
    const ownsRequest = () => !request.signal.aborted && api.matchesSession(session);
    const active = () => ownsRequest() && current();
    const signal = AbortSignal.any([request.signal, connection ?? AbortSignal.timeout(15_000)]);
    const clear = () => {
      setItems([]);
      setHints([]);
      setReceived(0);
      setTotal(0);
      if (wall && heroLibrary.current !== library) {
        currentHero.current = null;
        heroLibrary.current = null;
        setBackdrop(null, 'catalog');
      }
    };
    setError(null);
    if (mode === 'initial') {
      pagination.current = { received: 0, depth: pageSize };
      clear();
    }
    try {
      if (isSearch && !hasSearch) return;
      setReading(mode);
      const { received: start, depth } = pagination.current;
      const startIndex = mode === 'more' ? start : 0;
      const target = desiredTarget != null
        ? Math.max(depth, desiredTarget)
        : mode === 'refresh'
          ? depth
          : startIndex + pageSize;
      if (mode === 'more') pagination.current.depth = Math.max(depth, target);
      const limit = showingHints ? pageSize : wall && sort === 'SortName' ? Math.min(pageSize * 4, 120) : MAX_ITEM_LIMIT;
      let offset = startIndex;
      let latest: CatalogResponse;
      let nextItems: MediaItem[] = [];
      let nextHints: SearchHint[] = [];
      let forceIndex = mode === 'refresh';
      do {
        const page = await fetchPage(offset, Math.min(target - offset, limit), signal, active, forceIndex);
        forceIndex = false;
        signal.throwIfAborted();
        if (!page || !active()) return;
        latest = page;
        nextItems = appendUnique(nextItems, latest.Items, item => item.Id);
        nextHints = appendUnique(nextHints, latest.hints ?? [], hintKey);
        offset += latest.received;
      } while (latest.received && offset < target && offset < latest.TotalRecordCount);
      pagination.current = { received: offset, depth: Math.max(depth, target) };
      setItems(previous => mode === 'more' ? appendUnique(previous, nextItems, item => item.Id) : nextItems);
      setHints(previous => mode === 'more' ? appendUnique(previous, nextHints, hintKey) : nextHints);
      setReceived(offset);
      setTotal(latest.TotalRecordCount);
      if (wall && mode !== 'more') {
        if (!nextItems.length) {
          currentHero.current = null;
          heroLibrary.current = null;
          setBackdrop(null, 'catalog');
        } else {
          const sameLibrary = heroLibrary.current === library && currentHero.current !== null;
          if (!sameLibrary) {
            const hero = pickRandomHero(nextItems);
            currentHero.current = hero;
            heroLibrary.current = library;
            setBackdrop(hero, 'catalog');
          }
        }
      }
    } catch (reason) {
      if (!ownsRequest() || !current()) return;
      if (accessLost(reason)) {
        clear();
        pagination.current.received = 0;
      }
      setError({ message: loadingError(reason, mode === 'refresh'), retry: accessLost(reason) ? 'refresh' : mode });
    } finally {
      if (listRead.current === request) {
        listRead.current = null;
        if (ownsRequest()) setReading(null);
      }
      request.abort();
    }
  }, [session, wall, setBackdrop, isSearch, hasSearch, showingHints, fetchPage, pageSize, sort]);

  const lastReadResults = useRef<typeof readResults | null>(null);
  useLayoutEffect(() => {
    const mode: ListRead = lastReadResults.current === readResults ? 'refresh' : 'initial';
    lastReadResults.current = readResults;
    void readResults(mode);
    return () => listRead.current?.abort();
  }, [readResults, revision]);
  const refreshResults = useCallback((signal: AbortSignal, current: () => boolean) => readResults('refresh', signal, current), [readResults]);
  useLibraryRefresh(!isSearch || hasSearch, refreshResults);

  const loadMore = useCallback(() => {
    if (!listRead.current) void readResults('more');
  }, [readResults]);

  // Auto-load next page via IntersectionObserver on Movies / Series.
  useEffect(() => {
    if (!wall || loading || error || received <= 0 || received >= total) return;
    const node = sentinelRef.current;
    if (!node) return;
    const observer = new IntersectionObserver(entries => {
      if (entries.some(entry => entry.isIntersecting)) loadMore();
    }, { rootMargin: '0px 0px 480px 0px' });
    observer.observe(node);
    return () => observer.disconnect();
  }, [wall, loading, error, received, total, loadMore]);

  // Hovering a poster on desktop Movies / Series transitions the immersive backdrop after 320ms.
  const handlePosterEnter = useCallback((item: MediaItem) => {
    if (!wall) return;
    if (matchMedia('(pointer: coarse)').matches || !matchMedia('(hover: hover)').matches) return;
    clearTimeout(hoverBackdropTimer.current);
    const token = ++hoverPreloadToken.current;
    hoverBackdropTimer.current = setTimeout(() => {
      if (hoverPreloadToken.current !== token) return;
      const src = api.imageUrl(item, 'Backdrop', 1280);
      if (!src) return;
      const img = new Image();
      img.crossOrigin = 'anonymous';
      const apply = () => {
        if (hoverPreloadToken.current !== token) return;
        currentHero.current = item;
        heroLibrary.current = library;
        setBackdrop(item, 'catalog');
      };
      img.onload = apply;
      img.onerror = apply;
      img.src = src;
      if (img.complete) apply();
    }, 320);
  }, [wall, library, setBackdrop]);

  const handlePosterLeave = useCallback(() => {
    clearTimeout(hoverBackdropTimer.current);
    hoverPreloadToken.current += 1;
  }, []);

  // Scroll to a specific poster card and optionally flash its border.
  const scrollToItem = useCallback((itemId: string, smooth: boolean) => {
    const el = document.querySelector<HTMLElement>(`[data-item-id="${CSS.escape(itemId)}"]`);
    if (!el) return false;
    const offset = window.innerWidth < 720 ? 68 : 92;
    const top = Math.max(0, window.scrollY + el.getBoundingClientRect().top - offset);
    const reduced = matchMedia('(prefers-reduced-motion: reduce)').matches;
    azLockUntil.current = performance.now() + (smooth ? 700 : 120);
    window.scrollTo({ top, behavior: smooth && !reduced ? 'smooth' : 'auto' });
    if (smooth && !reduced) {
      el.querySelector<HTMLElement>('.poster-art')?.animate([
        { boxShadow: '0 0 0 2px rgba(243,242,240,.95), 0 10px 30px rgba(0,0,0,.35)' },
        { boxShadow: '0 0 0 2px rgba(243,242,240,0), 0 10px 30px rgba(0,0,0,.35)' },
      ], { duration: 1400, easing: 'ease-out' });
    }
    return true;
  }, []);

  // Resolve a letter jump (auto-switching to SortName and/or loading more pages if needed).
  const jumpToLetter = useCallback((letter: string, smooth: boolean) => {
    if (!azIndex) {
      pendingJump.current = { letter, smooth };
      if (sort !== 'SortName') setSort('SortName');
      void getPinyinIndex().catch(() => {});
      return;
    }
    if (!azIndex.firstIndex.size) return;
    let targetLetter = letter;
    if (!azIndex.firstIndex.has(targetLetter)) {
      const start = AZ_LETTERS.indexOf(targetLetter);
      const nextAvailable = AZ_LETTERS.slice(start + 1).find(entry => azIndex.firstIndex.has(entry))
        ?? [...AZ_LETTERS.slice(0, start)].reverse().find(entry => azIndex.firstIndex.has(entry));
      if (!nextAvailable) return;
      targetLetter = nextAvailable;
    }
    if (sort !== 'SortName') {
      pendingJump.current = { letter: targetLetter, smooth };
      setSort('SortName');
      return;
    }
    const targetIdx = azIndex.firstIndex.get(targetLetter);
    if (targetIdx === undefined) return;
    const targetId = azIndex.entries[targetIdx]?.id;
    if (!targetId) return;
    setCurrentLetter(targetLetter);
    if (targetIdx >= pagination.current.received) {
      pendingScrollTarget.current = { id: targetId, smooth };
      const needed = Math.ceil((targetIdx + 1) / pageSize) * pageSize;
      void readResults('more', undefined, () => true, needed);
    } else {
      scrollToItem(targetId, smooth);
    }
  }, [azIndex, sort, pageSize, readResults, scrollToItem, getPinyinIndex]);

  // Execute pending letter jump after SortName switch finishes initial load.
  useEffect(() => {
    if (!pendingJump.current || sort !== 'SortName' || loading || !azIndex) return;
    const { letter, smooth } = pendingJump.current;
    pendingJump.current = null;
    jumpToLetter(letter, smooth);
  }, [sort, loading, azIndex, items.length, jumpToLetter]);

  // Execute pending scroll target once the required items render into the DOM.
  useEffect(() => {
    if (!pendingScrollTarget.current || loading) return;
    const { id, smooth } = pendingScrollTarget.current;
    if (items.some(item => item.Id === id)) {
      pendingScrollTarget.current = null;
      requestAnimationFrame(() => scrollToItem(id, smooth));
    }
  }, [items, loading, scrollToItem]);

  // Track active letter on scroll when sorted by SortName.
  useEffect(() => {
    if (!wall || sort !== 'SortName' || !items.length) {
      setCurrentLetter('');
      return;
    }
    let frame = 0;
    const update = () => {
      frame = 0;
      if (performance.now() < azLockUntil.current) return;
      const offset = (window.innerWidth < 720 ? 68 : 92) + 40;
      const cards = document.querySelectorAll<HTMLElement>('.poster-grid [data-item-id]');
      let activeId = items[0]?.Id ?? '';
      for (const card of cards) {
        const rect = card.getBoundingClientRect();
        if (rect.bottom > offset) {
          activeId = card.dataset.itemId ?? activeId;
          break;
        }
      }
      const matched = items.find(entry => entry.Id === activeId);
      if (matched) setCurrentLetter(itemInitial(matched));
    };
    update();
    const onScroll = () => {
      if (!frame) frame = requestAnimationFrame(update);
    };
    window.addEventListener('scroll', onScroll, { passive: true });
    window.addEventListener('resize', onScroll);
    return () => {
      if (frame) cancelAnimationFrame(frame);
      window.removeEventListener('scroll', onScroll);
      window.removeEventListener('resize', onScroll);
    };
  }, [wall, sort, items]);

  const azLetterFromPoint = (clientY: number) => {
    const rail = azRailRef.current;
    if (!rail) return null;
    const buttons = rail.querySelectorAll<HTMLButtonElement>('button[data-letter]');
    if (!buttons.length) return null;
    const first = buttons[0].getBoundingClientRect();
    const last = buttons[buttons.length - 1].getBoundingClientRect();
    const ratio = Math.max(0, Math.min(0.9999, (clientY - first.top) / Math.max(1, last.bottom - first.top)));
    const idx = Math.floor(ratio * buttons.length);
    const btn = buttons[idx];
    return btn ? { letter: btn.dataset.letter ?? '#', y: btn.offsetTop + btn.offsetHeight / 2 } : null;
  };

  const handleAzPointerDown = (event: ReactPointerEvent<HTMLDivElement>) => {
    event.preventDefault();
    event.currentTarget.setPointerCapture(event.pointerId);
    azDragging.current = true;
    clearTimeout(azBubbleTimer.current);
    const hit = azLetterFromPoint(event.clientY);
    if (!hit) return;
    azLastDragLetter.current = hit.letter;
    setAzBubble(hit);
    jumpToLetter(hit.letter, true);
  };

  const handleAzPointerMove = (event: ReactPointerEvent<HTMLDivElement>) => {
    const hit = azLetterFromPoint(event.clientY);
    if (!hit) return;
    clearTimeout(azBubbleTimer.current);
    if (azDragging.current) {
      setAzBubble(hit);
      if (hit.letter !== azLastDragLetter.current) {
        azLastDragLetter.current = hit.letter;
        jumpToLetter(hit.letter, false);
      }
    } else if (event.pointerType === 'mouse') {
      setAzBubble(hit);
    }
  };

  const handleAzPointerUp = () => {
    azDragging.current = false;
    azLastDragLetter.current = '';
    clearTimeout(azBubbleTimer.current);
    azBubbleTimer.current = setTimeout(() => setAzBubble(null), 450);
  };

  function chooseLibrary(value: string) {
    setLibrary(value);
    saveStored(`${storagePrefix}.${kind}.library`, value);
  }

  function clearVideoFilters() {
    setUnwatched(false);
    setVideoFilter('all');
  }

  function rememberSearch(value: string) {
    const normalized = value.trim();
    if (!normalized) return;
    const next = [normalized, ...recentSearches.filter((entry) => entry !== normalized)].slice(0, 8);
    setRecentSearches(next);
    saveStored(`${storagePrefix}.searches`, next);
  }

  function chooseSearch(value: string) {
    setGenre('');
    setPerson(null);
    setYear('');
    setYearInput('');
    setVideoFilter('all');
    setTerm(value);
    setQuery(value.trim());
    rememberSearch(value);
  }

  function clearSearchFilters() {
    setGenre('');
    setPerson(null);
    setYear('');
    setYearInput('');
    setVideoFilter('all');
  }

  function chooseSearchYear(value: string) {
    setTerm('');
    setQuery('');
    setYear(value);
    setYearInput(value);
    menuRef.current?.querySelector<HTMLButtonElement>('button[aria-expanded="true"]')?.focus();
    setMenu(null);
  }

  function chooseSearchVideo(value: VideoFilter) {
    setTerm('');
    setQuery('');
    setVideoFilter(value);
  }

  const isAdmin = Boolean(session?.User.Policy?.IsAdministrator);
  const wholeWallEmpty = wall && !loading && !error && allLibraryTotal === 0 && !items.length;
  const currentTabEmpty = wall && !loading && !error && !wholeWallEmpty && libraries.length > 1 && Boolean(library) && libraryTotal === 0 && !items.length;
  const activeLibraryName = libraries.find(entry => entry.Id === library)?.Name ?? '';
  const showAzRail = wall && !loading && !error && items.length > 0 && Boolean(azIndex?.letters.size);
  const favoritesEmpty = isFavorites && !loading && !error && favoriteCounts.all === 0 && !items.length;
  const searchLibraryEmpty = isSearch && !hasSearch && searchLibraryTotal === 0;

  const filterChips = [
    ...(videoFilter !== 'all' ? [{ key: 'video', label: videoFilterLabel, onRemove: () => setVideoFilter('all') }] : []),
    ...(unwatched ? [{ key: 'unwatched', label: '未看完', onRemove: () => setUnwatched(false) }] : []),
  ];

  const searchSuggestBlock = (recentSearches.length > 0 || genres.length > 0) && <>
    {recentSearches.length > 0 && <section className="catalog-recent-searches">
      <div className="catalog-section-heading"><h2>最近搜索</h2><button onClick={() => { setRecentSearches([]); saveStored(`${storagePrefix}.searches`, []); }}>清除</button></div>
      <div className="catalog-search-chips">{recentSearches.map((value) => <button key={value} onClick={() => chooseSearch(value)}><Icon name="search" size={15}/>{value}</button>)}</div>
    </section>}
    {genres.length > 0 && <section className="catalog-genre-browser">
      <h2>按类型浏览</h2>
      <div className="catalog-genre-tiles">{orderedGenres.slice(0, 8).map((item) => <button key={item.Id || item.Name} className="catalog-genre-tile" onClick={() => { setTerm(''); setQuery(''); setGenre(item.Name); }}>
        {genreCards[item.Id || item.Name]?.image && <MediaImage item={genreCards[item.Id || item.Name].image!} kind="Backdrop" />}
        <span className="catalog-genre-scrim" /><span className="catalog-genre-title">{item.Name}{genreCards[item.Id || item.Name] && <small>{genreCards[item.Id || item.Name].count} 部</small>}</span>
      </button>)}</div>
    </section>}
  </>;

  const renderEmptyState = () => {
    if (wall) {
      if (wholeWallEmpty) {
        return <>
          <div className="es-glow" aria-hidden="true"/>
          <EmptyState
            className="es-page"
            icon={kind === 'movies' ? 'film' : 'series'}
            title={kind === 'movies' ? '还没有电影' : '还没有剧集'}
            actions={isAdmin ? <a className="es-primary" href="/admin/" target="_blank" rel="noopener noreferrer">去管理后台添加媒体库<Icon name="external" size={16}/></a> : undefined}
          />
        </>;
      }
      if (currentTabEmpty) {
        return <EmptyState
          className="es-catalog"
          icon={kind === 'movies' ? 'film' : 'series'}
          title={`「${activeLibraryName}」里还没有${kind === 'movies' ? '电影' : '剧集'}`}
          actions={<button className="es-primary" onClick={() => chooseLibrary('')}>查看全部{kind === 'movies' ? '电影' : '剧集'}</button>}
        />;
      }
      if (unwatched && videoFilter === 'all') {
        return <EmptyState
          className="es-catalog"
          icon="checkCircle"
          title="都看完了"
          actions={<button className="es-primary" onClick={() => setUnwatched(false)}>显示已看完的</button>}
        />;
      }
      return <EmptyState
        className="es-catalog"
        icon="settings"
        title={`没有符合条件的${kind === 'movies' ? '电影' : '剧集'}`}
        chips={filterChips}
        actions={activeFilterCount > 0 ? <button className="es-secondary" onClick={clearVideoFilters}>清除全部筛选</button> : undefined}
      />;
    }
    if (isFavorites) {
      return <>
        <div className="es-glow" aria-hidden="true"/>
        <EmptyState className="es-catalog" icon="heart" title="还没有收藏"/>
      </>;
    }
    // Search no results
    if (person) {
      return <>
        <EmptyState
          className="es-search"
          icon="search"
          title={`没有找到「${person.Name}」的作品`}
          actions={<button className="es-secondary" onClick={clearSearchFilters}>清除筛选</button>}
        />
        {searchSuggestBlock && <div className="es-suggest">{searchSuggestBlock}</div>}
      </>;
    }
    if (hasSearchFilters) {
      return <EmptyState
        className="es-catalog"
        icon="settings"
        title={`没有 ${searchContext} 的影片`}
        actions={<button className="es-primary" onClick={clearSearchFilters}>清除筛选</button>}
      />;
    }
    return <>
      <EmptyState
        className="es-search"
        icon="search"
        title={`没有找到“${query}”`}
      />
      {searchSuggestBlock && <div className="es-suggest">{searchSuggestBlock}</div>}
    </>;
  };

  return (
    <main className={`catalog-page catalog-page--${kind}${wholeWallEmpty ? ' is-wall-empty' : ''}`}>
      {wall && <>
        <h1 className="catalog-title is-sr">{kind === 'movies' ? '电影' : '剧集'}</h1>
        {!wholeWallEmpty && <div className={`catalog-toolbar${currentTabEmpty ? ' no-tools' : ''}`}>
          {libraries.length > 1 ? <div className={`catalog-genres-wrap${libraryControls.left ? ' has-left' : ''}`}>
            <div className="catalog-genres" aria-label="媒体库" ref={libraryTabsRef}>
              {[{ Id: '', Name: '全部' }, ...libraries].map((item) => {
                const count = libraryCounts[item.Id];
                const isZero = count === 0 && library !== item.Id;
                return <button key={item.Id} className={`${library === item.Id ? 'is-active' : ''}${isZero ? ' is-zero' : ''}`} aria-pressed={library === item.Id} onClick={() => chooseLibrary(item.Id)}>
                  {item.Name}{count !== undefined && <small className="catalog-tab-n">{count}</small>}<span />
                </button>;
              })}
            </div>
            <RailArrows label="媒体库" controls={libraryControls}/>
          </div> : <span className="catalog-total" aria-live="polite">{loading ? '' : `共 ${total} 部`}</span>}
          <div className="catalog-tools" ref={menuRef}>
            <div className="catalog-menu-anchor">
              <button className={`catalog-tool${menu === 'sort' ? ' is-open' : ''}`} aria-label="排序" aria-expanded={menu === 'sort'} aria-haspopup="menu" onClick={() => setMenu(menu === 'sort' ? null : 'sort')}>
                <Icon name="sort" size={17} />
                <span className="catalog-tool-label">{SORTS.find((option) => option.value === sort)?.label}</span>
                <Icon name="chevronDown" size={14} className="catalog-tool-chevron" />
              </button>
              {menu === 'sort' && <div className="catalog-menu catalog-menu--sort" role="menu" aria-label="排序方式"><div className="catalog-menu-label">排序方式</div>{SORTS.map((option) => <button key={option.value} role="menuitemradio" aria-checked={sort === option.value} onClick={() => { setSort(option.value); setMenu(null); }}>{option.label}{sort === option.value && <Icon name="check" size={16} />}</button>)}</div>}
            </div>
            <div className="catalog-menu-anchor">
              <button className={`catalog-tool${menu === 'filter' ? ' is-open' : ''}`} aria-label="筛选" aria-expanded={menu === 'filter'} aria-haspopup="dialog" onClick={() => setMenu(menu === 'filter' ? null : 'filter')}>
                <span className="catalog-filter-icon"><Icon name="settings" size={17} />{activeFilterCount > 0 && <i />}</span>
                <span className="catalog-tool-label">筛选</span>
              </button>
              {menu === 'filter' && <div className="catalog-menu catalog-menu--filter" role="dialog" aria-label="筛选">
                <div className="catalog-menu-label">画质</div>
                <VideoFilterOptions value={videoFilter} onChange={setVideoFilter}/>
                <button className="catalog-unwatched" role="switch" aria-checked={unwatched} onClick={() => setUnwatched(!unwatched)}><span>只看未看完</span><span className={`catalog-switch${unwatched ? ' is-on' : ''}`}><i /></span></button>
                {activeFilterCount > 0 && <button className="catalog-clear" onClick={clearVideoFilters}>清除筛选</button>}
              </div>}
            </div>
          </div>
        </div>}
      </>}

      {isFavorites && <div className="catalog-favorites-heading">
        <h1 className="catalog-title">收藏</h1>
        {!favoritesEmpty && <div className="catalog-segments" aria-label="收藏类型">{([{ value: 'all', label: '全部' }, { value: 'Movie', label: '电影' }, { value: 'Series', label: '剧集' }] as const).map((option) => <button key={option.value} className={favoriteKind === option.value ? 'is-active' : ''} aria-pressed={favoriteKind === option.value} disabled={favoriteCounts[option.value] === 0} onClick={() => setFavoriteKind(option.value)}>{option.label} {favoriteCounts[option.value]}</button>)}</div>}
      </div>}

      {isSearch && <>
        <form className="catalog-search-box" role="search" onSubmit={(event) => { event.preventDefault(); chooseSearch(term); }}>
          <Icon name="search" size={22} />
          <input ref={searchRef} aria-label="搜索片名、演员、导演、类型或年份" placeholder="搜索片名、演员、导演、类型或年份" value={term} onChange={(event) => { clearSearchFilters(); setTerm(event.target.value); }} onBlur={() => rememberSearch(term)} />
          {term && <button type="button" aria-label="清除搜索" onClick={() => { chooseSearch(''); searchRef.current?.focus(); }}><Icon name="close" size={16} /></button>}
        </form>
        {!searchLibraryEmpty && <div className="catalog-search-filters" ref={menuRef}>
          <div className="catalog-menu-anchor">
            <button className={`catalog-tool${menu === 'year' ? ' is-open' : ''}`} aria-label="年份筛选" aria-expanded={menu === 'year'} aria-haspopup="dialog" onClick={() => { setYearInput(year); setMenu(menu === 'year' ? null : 'year'); }}>年份{year ? ` · ${year}` : ''}<Icon name="chevronDown" size={14}/></button>
            {menu === 'year' && <form className="catalog-menu catalog-menu--year" role="dialog" aria-label="年份筛选" onSubmit={event => { event.preventDefault(); if (/^\d{4}$/.test(yearInput) && Number(yearInput) > 0) chooseSearchYear(yearInput); }}>
              <label className="catalog-menu-label" htmlFor="catalog-search-year">上映年份</label>
              <input id="catalog-search-year" inputMode="numeric" pattern="[0-9]{4}" maxLength={4} placeholder="例如 2024" value={yearInput} onChange={event => setYearInput(event.target.value.replace(/\D/g, '').slice(0, 4))} autoFocus required/>
              {showingHints && <p className="catalog-filter-note">应用后将退出名称搜索，按年份和画质浏览影片。</p>}
              <div className="catalog-year-actions"><button type="button" onClick={() => chooseSearchYear('')}>全部年份</button><button type="submit" disabled={!/^\d{4}$/.test(yearInput) || Number(yearInput) === 0}>应用</button></div>
            </form>}
          </div>
          <div className="catalog-menu-anchor">
            <button className={`catalog-tool${menu === 'filter' ? ' is-open' : ''}`} aria-label="画质筛选" aria-expanded={menu === 'filter'} aria-haspopup="dialog" onClick={() => setMenu(menu === 'filter' ? null : 'filter')}>画质{videoFilter !== 'all' ? ` · ${videoFilterLabel}` : ''}<Icon name="chevronDown" size={14}/></button>
            {menu === 'filter' && <div className="catalog-menu catalog-menu--filter" role="dialog" aria-label="画质筛选"><div className="catalog-menu-label">画质</div><VideoFilterOptions value={videoFilter} onChange={chooseSearchVideo}/>{showingHints && <p className="catalog-filter-note">选择后将退出名称搜索，按年份和画质浏览影片。</p>}</div>}
          </div>
        </div>}
        {!hasSearch && (searchLibraryEmpty ? <EmptyState className="es-catalog" icon="search" title="片库还空着"/> : searchSuggestBlock)}
      </>}

      {(!isSearch || hasSearch) && <div className={`catalog-results${isSearch ? ' catalog-results--search' : ''}`}>
        {showingHints && <div className="catalog-people">
          {entities.map(entry => <button key={hintKey(entry)} aria-label={`${entry.Name}，${entry.Type === 'Person' ? '演职员作品' : '类型影片'}`} onClick={() => entry.Type === 'Person' ? setPerson(hintItem(entry)) : setGenre(entry.Name, entry.GobyReference.Id)}><SearchEntityImage hint={entry} /><strong>{entry.Name}</strong><small>{entry.Type === 'Person' ? '演职员' : '类型'}</small></button>)}
          {/^(19|20)\d{2}$/.test(query) && <button onClick={() => chooseSearchYear(query)}><Icon name="film" size={18} />浏览 {query} 年影片</button>}
        </div>}
        {isSearch && !loading && total > 0 && <div className="catalog-search-count" aria-live="polite"><span>{(() => { const prefix = [person ? `${person.Name}的作品` : '', genre].filter(Boolean).join(' · '); return `${prefix ? `${prefix} · ` : ''}${total} ${showingHints ? '条结果' : '部影片'}`; })()}</span>{hasSearchFilters && <button onClick={clearSearchFilters}>清除筛选 <Icon name="close" size={14} /></button>}</div>}
        {loading ? <div className="catalog-loading" role="status" aria-label="正在加载影片"><div className="catalog-skeleton-grid">{Array.from({ length: 12 }, (_, index) => <div className="catalog-skeleton" key={index}><div /><span /><span /></div>)}</div></div> : items.length > 0 && <PosterGrid items={items} variant={isFavorites ? 'favorites' : isSearch ? 'search' : 'catalog'} onPosterEnter={wall ? handlePosterEnter : undefined} onPosterLeave={wall ? handlePosterLeave : undefined} />}
        {error && <div className="catalog-error" role="alert"><p>{error.message}</p><button onClick={() => void readResults(error.retry)}>重新加载</button></div>}
        {!loading && !error && !items.length && !entities.length && renderEmptyState()}
        {wall && !loading && !error && received > 0 && received < total && <>
          <div ref={sentinelRef} className="catalog-sentinel" aria-hidden="true" />
          <div className="catalog-more-skel" aria-hidden="true">
            <div className="catalog-skeleton-grid">{Array.from({ length: 6 }, (_, index) => <div className="catalog-skeleton" key={index}><div /><span /><span /></div>)}</div>
          </div>
        </>}
        {!wall && !loading && received > 0 && received < total && <div className="catalog-more"><button disabled={reading !== null || error?.retry === 'refresh'} onClick={loadMore}>{loadingMore ? '正在加载…' : '加载更多'}{!loadingMore && <Icon name="chevronDown" size={16} />}</button><span>已显示 {showingHints ? hints.length : items.length} / {total}</span></div>}
      </div>}

      {showAzRail && <div
        ref={azRailRef}
        className="az-rail"
        role="navigation"
        aria-label="按首字母跳转"
        onPointerDown={handleAzPointerDown}
        onPointerMove={handleAzPointerMove}
        onPointerUp={handleAzPointerUp}
        onPointerCancel={handleAzPointerUp}
        onPointerLeave={() => { if (!azDragging.current) setAzBubble(null); }}
      >
        {AZ_LETTERS.map(letter => {
          const available = azIndex?.letters.has(letter) ?? false;
          const isCurrent = sort === 'SortName' && currentLetter === letter;
          return <button
            key={letter}
            type="button"
            data-letter={letter}
            className={`${isCurrent ? 'is-cur' : ''}${!available ? ' is-off' : ''}`}
            aria-label={letter === '#' ? '跳转到数字和符号' : `跳转到 ${letter}`}
            onClick={event => {
              // Keyboard activation (pointer clicks are handled in pointerdown).
              if (event.detail === 0) jumpToLetter(letter, true);
            }}
          >{letter}</button>;
        })}
        {azBubble && <span className="az-bubble" style={{ top: azBubble.y }} aria-hidden="true">{azBubble.letter}</span>}
      </div>}
    </main>
  );
}

export function CatalogPage({ kind }: { kind: CatalogKind }) {
  return <CatalogView key={kind} kind={kind} />;
}
