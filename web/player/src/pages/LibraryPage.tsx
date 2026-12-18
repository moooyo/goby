import { useCallback, useEffect, useRef, useState } from 'react';
import { useQuery, useQueryCache } from '@goby/shared/queryCache';
import {
  api,
  type BrowseLibraryOptions,
  type ItemSummary,
  type LibraryView,
  type SortField,
} from '../lib/api.ts';
import {
  DEFAULT_LIBRARY_QUERY,
  parseLibraryQuery,
  serializeLibraryQuery,
  type LibraryDecadeFilter,
  type LibraryQueryState,
  type VideoBrowseKind,
} from '../lib/routeQuery.ts';
import { Icon } from '../components/Icons';
import { MediaCard } from '../components/MediaCard';
import { PosterPreviewProvider } from '../components/PosterPreview';
import '../styles/catalog-handoff.css';
import { PinyinRail } from './PinyinRail.tsx';
import { pinyinLetter } from '../lib/pinyinLetter.ts';
import './library-pinyin.css';

const PAGE_SIZE = 48;
const TEXT_FILTER_DEBOUNCE_MS = 250;
const QUERY_OPTIONS = { staleTimeMs: 30_000 };
const KINDS = [
  ['', '全部'], ['movie', '电影'], ['series', '剧集'], ['episode', '单集'],
  ['album', '专辑'], ['track', '曲目'],
] as const;
const SORTS: Record<SortField, string> = {
  sort_title: '片名', added_at: '入库时间', premiere_date: '发行日期', community_rating: '评分',
};
const STATUSES = [['', '不限'], ['unwatched', '未看完'], ['watched', '已看完']] as const;
const RESOLUTIONS = [['', '不限'], ['2160', '4K (2160p) 及以上'], ['1080', '1080p 及以上'], ['720', '720p 及以上']] as const;
const CODECS = [['', '不限'], ['hevc', 'HEVC'], ['h264', 'H.264'], ['av1', 'AV1']] as const;
const DECADES = [['', '不限'], ['2020s', '2020 年代'], ['2010s', '2010 年代'], ['2000s', '2000 年代'], ['1990s', '1990 年代'], ['classic', '1990 年以前']] as const;

type CatalogRoute = LibraryQueryState & { startLetter: string };

function decodeRoute(query?: string): CatalogRoute {
  const state = parseLibraryQuery(query);
  const startLetter = new URLSearchParams(query).get('start_letter')?.toUpperCase() ?? '';
  return { ...state, startLetter: state.sortBy === 'sort_title' && /^[A-Z#]$/.test(startLetter) ? startLetter : '' };
}

function encodeRoute(state: CatalogRoute): string {
  const params = new URLSearchParams(serializeLibraryQuery(state));
  if (state.startLetter) params.set('start_letter', state.startLetter);
  return params.toString();
}

function decadeRange(decade: LibraryDecadeFilter): { year_min?: number; year_max?: number } {
  if (!decade) return {};
  if (decade === 'classic') return { year_max: 1989 };
  const year = Number(decade.slice(0, 4));
  return { year_min: year, year_max: year + 9 };
}

interface LibraryPageProps {
  libraryId: number;
  library?: LibraryView;
  routeQuery?: string;
  onQueryChange?: (libraryId: number, query: string) => void;
  onBrowseVideos?: (kind?: VideoBrowseKind) => void;
  onOpenItem: (item: ItemSummary) => void;
  onPlayItem: (item: ItemSummary, restart?: boolean) => void;
}

type LibraryKey = readonly ['library', number, string];

interface PosterPageProps {
  libraryId: number;
  browse: BrowseLibraryOptions;
  queryKey: LibraryKey;
  onOpenItem: LibraryPageProps['onOpenItem'];
  onPlayItem: LibraryPageProps['onPlayItem'];
}

function PosterPage({ items, cursor, ...props }: PosterPageProps & { items: ItemSummary[]; cursor?: string }) {
  return (
    <>
      {items.map((item) => (
        <MediaCard key={item.id} item={item} language="zh-CN" onSelect={props.onOpenItem}
          catalogLetter={props.browse.pinyin && props.browse.sort_by === 'sort_title' ? pinyinLetter(item.title, item.sort_title) : undefined}
          onQuickPlay={(entry) => props.onPlayItem(entry, false)} />
      ))}
      {cursor && <PosterContinuation key={cursor} {...props} cursor={cursor} />}
    </>
  );
}

function PosterContinuation({ cursor, ...props }: PosterPageProps & { cursor: string }) {
  const cache = useQueryCache();
  const pageKey = [...props.queryKey, 'cursor', cursor] as const;
  // Reuse previously traversed pages when returning from an item so scroll restoration has its full grid.
  const [requested, setRequested] = useState(() => cache.getSnapshot(pageKey).hasData);
  const sentinel = useRef<HTMLDivElement>(null);
  const page = useQuery(
    requested ? pageKey : null,
    (signal) => api.browseLibrary(props.libraryId, { ...props.browse, cursor, skip_total: true }, signal),
    QUERY_OPTIONS,
  );

  useEffect(() => {
    if (requested || !sentinel.current || typeof IntersectionObserver === 'undefined') return;
    const observer = new IntersectionObserver(([entry]) => {
      if (entry.isIntersecting) setRequested(true);
    }, { rootMargin: '400px' });
    observer.observe(sentinel.current);
    return () => observer.disconnect();
  }, [requested]);

  if (page.data) {
    return (
      <>
        <PosterPage {...props} items={page.data.items} cursor={page.data.next_cursor} />
        {page.error && <div className="catalog-handoff__tail"><CatalogError retry={() => void page.refetch()} /></div>}
      </>
    );
  }
  return (
    <div className="catalog-handoff__tail" ref={sentinel}>
      {page.error ? <CatalogError retry={() => void page.refetch()} />
        : requested ? <span role="status">正在加载更多作品…</span>
        : <button type="button" className="catalog-handoff__text-button" onClick={() => setRequested(true)}>继续浏览</button>}
    </div>
  );
}

function CatalogError({ retry }: { retry: () => void }) {
  return (
    <div className="catalog-handoff__error" role="alert">
      <span>媒体库加载失败，请重试。</span>
      <button type="button" className="catalog-handoff__text-button" onClick={retry}>重新加载</button>
    </div>
  );
}

function FilterField<T extends string>({ label, value, options, onChange }: {
  label: string;
  value: T;
  options: readonly (readonly [T, string])[];
  onChange: (value: T) => void;
}) {
  return (
    <label className="catalog-handoff__field">
      <span>{label}</span>
      <select value={value} onChange={(event) => onChange(event.target.value as T)}>
        {options.map(([key, name]) => <option key={key} value={key}>{name}</option>)}
      </select>
    </label>
  );
}

export function LibraryPage(props: LibraryPageProps) {
  return (
    <PosterPreviewProvider key={`${props.libraryId}?${props.routeQuery ?? ''}`}>
      <LibraryCatalog {...props} />
    </PosterPreviewProvider>
  );
}

function LibraryCatalog({ libraryId, library, routeQuery, onQueryChange, onBrowseVideos, onOpenItem, onPlayItem }: LibraryPageProps) {
  const [state, setState] = useState(() => decodeRoute(routeQuery));
  const [genreInput, setGenreInput] = useState(state.genre);
  const [tagInput, setTagInput] = useState(state.tag);
  const [panel, setPanel] = useState<'sort' | 'filter' | null>(null);
  const panelAnchor = useRef<HTMLDivElement>(null);
  const resultsGrid = useRef<HTMLDivElement>(null);
  const sortButton = useRef<HTMLButtonElement>(null);
  const filterButton = useRef<HTMLButtonElement>(null);

  const change = useCallback((patch: Partial<CatalogRoute>) => {
    const next = { ...state, page: 1, ...patch };
    if (next.sortBy !== 'sort_title') next.startLetter = '';
    if (!('startLetter' in patch) && (
      next.kind !== state.kind || next.status !== state.status || next.favoriteOnly !== state.favoriteOnly ||
      next.minHeight !== state.minHeight || next.codec !== state.codec || next.decade !== state.decade ||
      next.genre !== state.genre || next.tag !== state.tag
    )) next.startLetter = '';
    const query = encodeRoute(next);
    if (query === encodeRoute(state)) return;
    setState(next);
    window.scrollTo({ top: 0 });
    onQueryChange?.(libraryId, query);
  }, [state, onQueryChange, libraryId]);

  const commitText = useCallback(() => {
    const genre = genreInput.trim();
    const tag = tagInput.trim();
    if (genre !== state.genre || tag !== state.tag) change({ genre, tag });
  }, [genreInput, tagInput, state.genre, state.tag, change]);

  useEffect(() => {
    const timer = window.setTimeout(commitText, TEXT_FILTER_DEBOUNCE_MS);
    return () => window.clearTimeout(timer);
  }, [commitText]);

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

  const queryKey: LibraryKey = ['library', libraryId, encodeRoute(state)];
  const [lastLetters, setLastLetters] = useState<{ scope: string; letters: string[] }>();
  const letterScope = `${libraryId}/${encodeRoute({ ...state, startLetter: '', sortBy: 'sort_title', desc: false, page: 1 })}`;
  const offset = (state.page - 1) * PAGE_SIZE;
  const browse: BrowseLibraryOptions = {
    kind: state.kind || undefined,
    sort_by: state.sortBy,
    desc: state.desc,
    limit: PAGE_SIZE,
    watched: state.status ? state.status === 'watched' : undefined,
    favorite: state.favoriteOnly || undefined,
    min_height: state.minHeight ? Number(state.minHeight) : undefined,
    codec: state.codec || undefined,
    ...decadeRange(state.decade),
    genre: state.genre || undefined,
    tag: state.tag || undefined,
    pinyin: library?.kind !== 'music',
    start_letter: library?.kind !== 'music' ? state.startLetter || undefined : undefined,
  };
  const libraryQuery = useQuery(
    queryKey,
    (signal) => api.browseLibrary(libraryId, { ...browse, offset }, signal),
    QUERY_OPTIONS,
  );
  const result = libraryQuery.data;
  const items = result?.items ?? [];
  const backdrop = items.find((item) => item.backdrop_url)?.backdrop_url;
  const total = result?.total;
  const letters = result ? result.letters : lastLetters?.scope === letterScope ? lastLetters.letters : undefined;
  useEffect(() => {
    if (result) setLastLetters({ scope: letterScope, letters: result.letters ?? [] });
  }, [letterScope, result]);
  const [visibleLetter, setVisibleLetter] = useState<{ route: string; letter: string }>();
  const route = queryKey[2];
  const activeLetter = state.sortBy === 'sort_title'
    ? (visibleLetter?.route === route ? visibleLetter.letter : state.startLetter) : '';
  useEffect(() => {
    if (!result?.items.length || state.sortBy !== 'sort_title' || !browse.pinyin) return;
    const grid = resultsGrid.current;
    if (!grid) return;
    let frame = 0;
    const update = () => {
      frame = 0;
      const top = panelAnchor.current?.getBoundingClientRect().bottom ?? 0;
      const cards = grid.querySelectorAll<HTMLElement>('[data-catalog-letter]');
      let low = 0;
      let high = cards.length;
      // Grid rows have equal heights, so find the first visible card by row.
      while (low < high) {
        const middle = Math.floor((low + high) / 2);
        if (cards[middle]!.getBoundingClientRect().bottom > top) high = middle;
        else low = middle + 1;
      }
      const viewport = document.scrollingElement;
      const atEnd = viewport && viewport.scrollHeight > viewport.clientHeight && viewport.scrollTop + viewport.clientHeight >= viewport.scrollHeight - 1;
      const letter = cards[atEnd ? cards.length - 1 : Math.min(low, cards.length - 1)]?.dataset.catalogLetter;
      if (letter) setVisibleLetter((previous) => previous?.route === route && previous.letter === letter ? previous : { route, letter });
    };
    const schedule = () => { if (!frame) frame = requestAnimationFrame(update); };
    schedule();
    const resize = new ResizeObserver(schedule);
    resize.observe(grid);
    window.addEventListener('scroll', schedule, { passive: true });
    return () => {
      cancelAnimationFrame(frame);
      resize.disconnect();
      window.removeEventListener('scroll', schedule);
    };
  }, [result, route, state.sortBy, browse.pinyin]);
  const jumpToLetter = (startLetter: string) => {
    if (state.sortBy !== 'sort_title' || state.startLetter !== startLetter) change({ sortBy: 'sort_title', startLetter });
    else window.scrollTo({ top: 0 });
  };
  const title = library?.name ?? `媒体库 #${libraryId}`;
  const facets = [
    { key: 'status', label: STATUSES.find(([key]) => key === state.status)?.[1], active: state.status, remove: () => change({ status: '' }) },
    { key: 'resolution', label: RESOLUTIONS.find(([key]) => key === state.minHeight)?.[1], active: state.minHeight, remove: () => change({ minHeight: '' }) },
    { key: 'codec', label: CODECS.find(([key]) => key === state.codec)?.[1], active: state.codec, remove: () => change({ codec: '' }) },
    { key: 'decade', label: DECADES.find(([key]) => key === state.decade)?.[1], active: state.decade, remove: () => change({ decade: '' }) },
    { key: 'genre', label: `类型：${state.genre}`, active: state.genre, remove: () => { setGenreInput(''); change({ genre: '' }); } },
    { key: 'tag', label: `标签：${state.tag}`, active: state.tag, remove: () => { setTagInput(''); change({ tag: '' }); } },
  ].filter((facet) => facet.active);
  const clearFacets = (includeKindAndPrefix = false) => {
    setGenreInput('');
    setTagInput('');
    const { status, minHeight, codec, decade, genre, tag } = DEFAULT_LIBRARY_QUERY;
    change({ status, minHeight, codec, decade, genre, tag, ...(includeKindAndPrefix ? { kind: '', startLetter: '' } : {}) });
  };
  const isConstrained = Boolean(facets.length || state.kind || state.startLetter);
  const emptyTitle = offset && total ? '这一页没有作品'
    : isConstrained ? (state.favoriteOnly ? '没有符合条件的收藏' : '没有符合条件的作品')
    : state.favoriteOnly ? '还没有收藏' : `「${title}」里还没有作品`;

  return (
    <div className="page page--library catalog-handoff catalog-handoff--library">
      {backdrop && (
        <div className="catalog-handoff__backdrop" aria-hidden="true">
          <img key={backdrop} src={api.resolveMediaUrl(backdrop)} alt="" decoding="async"
            onError={(event) => { event.currentTarget.hidden = true; }} />
        </div>
      )}
      <header className="catalog-handoff__heading">
        <div>
          {state.favoriteOnly && <p className="catalog-handoff__eyebrow">{title}</p>}
          <h1>{state.favoriteOnly ? '收藏' : title}</h1>
        </div>
        <div className="catalog-handoff__view-actions">
          <div className="catalog-handoff__segments" role="group" aria-label="媒体库视图">
            <button type="button" aria-pressed={!state.favoriteOnly} onClick={() => change({ favoriteOnly: false })}>媒体库</button>
            <button type="button" aria-pressed={state.favoriteOnly} onClick={() => change({ favoriteOnly: true })}>
              <Icon name={state.favoriteOnly ? 'heartFilled' : 'heart'} size={15} />收藏
            </button>
          </div>
          {!state.favoriteOnly && library?.kind !== 'music' && onBrowseVideos && (
            <button type="button" className="catalog-handoff__tool" onClick={() => onBrowseVideos(
              state.kind === 'movie' || state.kind === 'series' ? state.kind : library?.kind === 'movie' ? 'movie' : library?.kind === 'tv' ? 'series' : undefined,
            )}>跨片库浏览<Icon name="chevronRight" size={14} /></button>
          )}
        </div>
      </header>

      <div className="catalog-handoff__toolbar">
        <div className="catalog-handoff__kinds" role="group" aria-label="作品类型">
          {KINDS.map(([kind, label]) => (
            <button type="button" key={kind} aria-pressed={state.kind === kind} onClick={() => change({ kind })}>{label}</button>
          ))}
        </div>
        <div className="catalog-handoff__tools" ref={panelAnchor}>
          <button type="button" className="catalog-handoff__tool" ref={sortButton} aria-label={`排序：${SORTS[state.sortBy]}`}
            aria-expanded={panel === 'sort'} aria-controls={panel === 'sort' ? 'library-sort' : undefined}
            onClick={() => setPanel(panel === 'sort' ? null : 'sort')}>
            <Icon name={state.desc ? 'arrowDown' : 'arrowUp'} size={16} />{SORTS[state.sortBy]}
          </button>
          <button type="button" className="catalog-handoff__tool" ref={filterButton}
            aria-expanded={panel === 'filter'} aria-controls={panel === 'filter' ? 'library-filters' : undefined}
            onClick={() => setPanel(panel === 'filter' ? null : 'filter')}>
            <Icon name="settings" size={17} />筛选{facets.length > 0 && <span className="catalog-handoff__filter-dot">{facets.length}</span>}
          </button>
          {panel === 'sort' && (
            <div className="catalog-handoff__panel catalog-handoff__panel--sort" id="library-sort" role="group" aria-label="排序方式">
              <p>排序方式</p>
              {(Object.entries(SORTS) as [SortField, string][]).map(([field, label]) => (
                <button key={field} type="button" aria-pressed={state.sortBy === field}
                  onClick={() => change({ sortBy: field })}>
                  {label}{state.sortBy === field && <Icon name="check" size={16} />}
                </button>
              ))}
              <button type="button" onClick={() => change({ desc: !state.desc })}>
                {state.desc ? '降序' : '升序'}<Icon name={state.desc ? 'arrowDown' : 'arrowUp'} size={16} />
              </button>
            </div>
          )}
          {panel === 'filter' && (
            <div className="catalog-handoff__panel" id="library-filters" role="group" aria-label="筛选作品">
              <p>筛选作品</p>
              <form className="catalog-handoff__fields" onSubmit={(event) => { event.preventDefault(); commitText(); }}>
                <FilterField label="观看状态" value={state.status} options={STATUSES} onChange={(status) => change({ status })} />
                <FilterField label="画质" value={state.minHeight} options={RESOLUTIONS} onChange={(minHeight) => change({ minHeight })} />
                <FilterField label="编码" value={state.codec} options={CODECS} onChange={(codec) => change({ codec })} />
                <FilterField label="发行年份" value={state.decade} options={DECADES} onChange={(decade) => change({ decade })} />
                <label className="catalog-handoff__field"><span>类型</span>
                  <input value={genreInput} placeholder="例如：科幻" onChange={(event) => setGenreInput(event.target.value)} onBlur={commitText} />
                </label>
                <label className="catalog-handoff__field"><span>标签</span>
                  <input value={tagInput} placeholder="例如：HDR" onChange={(event) => setTagInput(event.target.value)} onBlur={commitText} />
                </label>
                {facets.length > 0 && <button type="button" className="catalog-handoff__text-button" onClick={() => clearFacets()}>清除筛选</button>}
                <button type="submit" className="catalog-handoff__text-button">应用筛选</button>
              </form>
            </div>
          )}
        </div>
      </div>

      <div className="catalog-handoff__results">
        <div className="catalog-handoff__results-bar">
          <span aria-live="polite">{total !== undefined && `共 ${total} 项作品`}</span>
          {state.page > 2 && <button type="button" className="catalog-handoff__text-button" onClick={() => change({ page: state.page - 1 })}>上一批</button>}
          {offset > 0 && <button type="button" className="catalog-handoff__text-button" onClick={() => change({ page: 1 })}>返回开头</button>}
          <div className="catalog-handoff__chips">
            {state.startLetter && (
              <button type="button" onClick={() => change({ startLetter: '' })} aria-label="清除字母跳转">
                {state.startLetter}<Icon name="close" size={13} />
              </button>
            )}
            {facets.map((facet) => (
              <button type="button" key={facet.key} onClick={facet.remove} aria-label={`移除筛选：${facet.label}`}>
                {facet.label}<Icon name="close" size={13} />
              </button>
            ))}
          </div>
        </div>
        {!!letters?.length && <PinyinRail letters={letters} active={activeLetter} onJump={jumpToLetter} />}
        {libraryQuery.error && <CatalogError retry={() => void libraryQuery.refetch()} />}
        {libraryQuery.isLoading ? (
          <div className="media-grid catalog-handoff__posters" aria-busy="true" aria-label="正在加载媒体库">
            {Array.from({ length: 18 }, (_, i) => <div key={i}><div className="skeleton-block skeleton-art--poster" /><div className="skeleton-block skeleton-line" /></div>)}
          </div>
        ) : items.length > 0 ? (
          <div className="media-grid catalog-handoff__posters" ref={resultsGrid}>
            <PosterPage key={encodeRoute(state)} libraryId={libraryId} browse={browse} queryKey={queryKey}
              items={items} cursor={result?.next_cursor} onOpenItem={onOpenItem} onPlayItem={onPlayItem} />
          </div>
        ) : !libraryQuery.error && (
          <section className="catalog-handoff__empty">
            <span className="catalog-handoff__empty-icon"><Icon name={isConstrained ? 'settings' : state.favoriteOnly ? 'heart' : 'library'} size={26} /></span>
            <h2>{emptyTitle}</h2>
            {isConstrained && <button type="button" className="catalog-handoff__tool" onClick={() => clearFacets(true)}>清除全部筛选</button>}
            {!isConstrained && state.favoriteOnly && <p>在作品详情里点亮爱心，收藏便会出现在这里。</p>}
          </section>
        )}
      </div>
    </div>
  );
}
