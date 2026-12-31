import { useCallback, useEffect, useRef, useState } from 'react';
import { useQuery } from '@goby/shared/queryCache';
import { api, type CatalogSuggestion, type ItemSummary, type VideoRange } from '../lib/api.ts';
import {
  GENRE_OFFSET_LIMIT,
  GENRE_PAGE_SIZE,
  parseBrowseYear,
  parseGenreQuery,
  parseSearchQuery,
  parseVideoBrowseQuery,
  serializeSearchQuery,
  serializeVideoBrowseQuery,
  type VideoBrowseKind,
} from '../lib/routeQuery.ts';
import {
  loadRecentSearches,
  rememberSearch,
  saveRecentSearches,
  SEARCH_INPUT_LIMIT,
} from '../lib/searchSuggestions.ts';
import { EmptyState } from '../components/EmptyState';
import { Icon } from '../components/Icons';
import { MediaCard } from '../components/MediaCard';
import { PosterPreviewProvider } from '../components/PosterPreview';
import { genreLabel, SearchGenreCards } from './SearchGenres';
import '../styles/catalog-handoff.css';

interface SearchPageProps {
  userId: number;
  suggestedTitles?: readonly string[];
  hasLibrary?: boolean;
  routeQuery?: string;
  onQueryChange?: (query: string) => void;
  onNavigateQuery: (query: string) => void;
  onOpenItem: (item: ItemSummary) => void;
  onPlayItem: (item: ItemSummary, restart?: boolean) => void;
}

interface SearchFilters {
  kind?: VideoBrowseKind;
  libraryId?: number;
  genre?: string;
  personId?: number;
  personName?: string;
  year?: number;
  minHeight?: number;
  videoRange?: VideoRange;
}

const SEARCH_PAGE_STEP = 40;
const SEARCH_MAX_LIMIT = 100;

const QUALITY_OPTIONS: readonly {
  key: string;
  height: number | undefined;
  videoRange: VideoRange | undefined;
  label: string;
}[] = [
  { key: 'all', height: undefined, videoRange: undefined, label: '全部' },
  { key: '4k', height: 2160, videoRange: undefined, label: '4K' },
  { key: 'hdr', height: undefined, videoRange: 'hdr', label: 'HDR' },
  { key: 'hlg', height: undefined, videoRange: 'hlg', label: 'HLG' },
  { key: 'dv', height: undefined, videoRange: 'dv', label: '杜比视界' },
];

const VIDEO_RANGE_LABELS: Record<VideoRange, string> = {
  hdr: 'HDR',
  hlg: 'HLG',
  dv: '杜比视界',
};

function qualityLabel(height?: number, videoRange?: VideoRange): string {
  const parts: string[] = [];
  if (height) parts.push(height === 2160 ? '4K' : `${height}p`);
  if (videoRange) parts.push(VIDEO_RANGE_LABELS[videoRange]);
  return parts.join(' · ') || '全部';
}

function decodeSearchRoute(routeQuery?: string): { q: string; filters: SearchFilters } {
  const browse = parseVideoBrowseQuery(routeQuery, true);
  if (browse) {
    return {
      q: '',
      filters: {
        kind: browse.kind,
        libraryId: browse.libraryId,
        genre: browse.genre,
        personId: browse.personId,
        personName: browse.personName,
        year: browse.year,
        minHeight: browse.minHeight,
        videoRange: browse.videoRange,
      },
    };
  }
  const genreOnly = parseGenreQuery(routeQuery);
  if (genreOnly) {
    return { q: '', filters: { genre: genreOnly.genre } };
  }
  const search = parseSearchQuery(routeQuery);
  return { q: search.q, filters: {} };
}

function hasAnyFilter(filters: SearchFilters): boolean {
  return Boolean(
    filters.year ||
      filters.minHeight ||
      filters.videoRange ||
      filters.genre ||
      filters.personId ||
      filters.kind ||
      filters.libraryId,
  );
}

type SearchResult =
  | { key: string; term: string; items: ItemSummary[] }
  | { key: string; term: string; error: true };

export function SearchPage(props: SearchPageProps) {
  return (
    <PosterPreviewProvider key={props.routeQuery ?? ''}>
      <CatalogSearch {...props} />
    </PosterPreviewProvider>
  );
}

function CatalogSearch({
  userId,
  hasLibrary = true,
  routeQuery,
  onQueryChange,
  onNavigateQuery,
  onOpenItem,
  onPlayItem,
}: SearchPageProps) {
  const initial = decodeSearchRoute(routeQuery);
  const [query, setQuery] = useState(initial.q);
  const [filters, setFilters] = useState<SearchFilters>(initial.filters);
  const [menu, setMenu] = useState<'year' | 'quality' | null>(null);
  const [yearInput, setYearInput] = useState(initial.filters.year?.toString() ?? '');
  const [searchLimit, setSearchLimit] = useState(SEARCH_PAGE_STEP);
  const [result, setResult] = useState<SearchResult>();
  const [lastKeywordItems, setLastKeywordItems] = useState<{
    term: string;
    items: ItemSummary[];
  } | null>(null);
  const [suggestions, setSuggestions] = useState<{ key: string; entries: CatalogSuggestion[] }>();
  const [retryNonce, setRetryNonce] = useState(0);
  const [recent, setRecent] = useState(() => loadRecentSearches(userId));
  const [extraBrowse, setExtraBrowse] = useState<{
    key: string;
    items: ItemSummary[];
    loading: boolean;
    error: boolean;
  }>({ key: '', items: [], loading: false, error: false });

  const inputRef = useRef<HTMLInputElement>(null);
  const filterBarRef = useRef<HTMLDivElement>(null);
  const yearButtonRef = useRef<HTMLButtonElement>(null);
  const qualityButtonRef = useRef<HTMLButtonElement>(null);
  const prevRouteQueryRef = useRef(routeQuery);
  const prevSearchTermRef = useRef('');

  // Sync external route query changes (e.g. browser back/forward).
  useEffect(() => {
    if (prevRouteQueryRef.current !== routeQuery) {
      prevRouteQueryRef.current = routeQuery;
      const decoded = decodeSearchRoute(routeQuery);
      setQuery(decoded.q);
      setFilters(decoded.filters);
      setYearInput(decoded.filters.year?.toString() ?? '');
      setSearchLimit(SEARCH_PAGE_STEP);
      setMenu(null);
    }
  }, [routeQuery]);

  // Dismiss open filter popover on outside pointerdown or Escape.
  useEffect(() => {
    if (!menu) return;
    const onOutside = (event: PointerEvent) => {
      if (!filterBarRef.current?.contains(event.target as Node)) setMenu(null);
    };
    const onEscape = (event: KeyboardEvent) => {
      if (event.key !== 'Escape') return;
      setMenu(null);
      (menu === 'year' ? yearButtonRef : qualityButtonRef).current?.focus();
    };
    document.addEventListener('pointerdown', onOutside);
    document.addEventListener('keydown', onEscape);
    return () => {
      document.removeEventListener('pointerdown', onOutside);
      document.removeEventListener('keydown', onEscape);
    };
  }, [menu]);

  const trimmed = query.trim();
  const isFilterMode = hasAnyFilter(filters);
  const showResultsArea = Boolean(trimmed || isFilterMode);

  const commitRoute = useCallback(
    (nextQuery: string, nextFilters: SearchFilters, push = false) => {
      const serialized = hasAnyFilter(nextFilters)
        ? serializeVideoBrowseQuery({ ...nextFilters, page: 1 }, true)
        : serializeSearchQuery({ q: nextQuery });
      prevRouteQueryRef.current = serialized || undefined;
      if (push) {
        onNavigateQuery(serialized);
      } else if (onQueryChange) {
        onQueryChange(serialized);
      } else {
        onNavigateQuery(serialized);
      }
    },
    [onNavigateQuery, onQueryChange],
  );

  function remember(term: string) {
    if (!term.trim() || term.trim().length > SEARCH_INPUT_LIMIT) return;
    const next = rememberSearch(recent, term);
    setRecent(next);
    saveRecentSearches(userId, next);
  }

  function updateKeyword(nextQuery: string) {
    setQuery(nextQuery);
    setSearchLimit(SEARCH_PAGE_STEP);
    if (isFilterMode) {
      setFilters({});
      setYearInput('');
    }
    commitRoute(nextQuery, {}, false);
  }

  function applyFilters(patch: Partial<SearchFilters>, options?: { replace?: boolean }) {
    const nextFilters: SearchFilters = options?.replace ? { ...patch } : { ...filters, ...patch };
    setQuery('');
    setFilters(nextFilters);
    setYearInput(nextFilters.year?.toString() ?? '');
    setMenu(null);
    commitRoute('', nextFilters, false);
  }

  function clearAllFilters() {
    setQuery('');
    setFilters({});
    setYearInput('');
    setMenu(null);
    commitRoute('', {}, false);
    inputRef.current?.focus();
  }

  function chooseRecentTerm(term: string) {
    setQuery(term);
    setFilters({});
    setYearInput('');
    setSearchLimit(SEARCH_PAGE_STEP);
    remember(term);
    commitRoute(term, {}, false);
    inputRef.current?.focus();
  }

  // Entity suggestions effect (/api/v1/search/suggestions), decoupled from searchLimit
  // so clicking "加载更多" never re-fetches or flashes the suggestions strip.
  const suggestionKey = JSON.stringify([trimmed, retryNonce]);
  useEffect(() => {
    if (!hasLibrary || !trimmed || isFilterMode) {
      setSuggestions(undefined);
      return;
    }
    if (trimmed.length < 2 || trimmed.length > 80) {
      setSuggestions({ key: suggestionKey, entries: [] });
      return;
    }
    const controller = new AbortController();
    const timer = window.setTimeout(() => {
      void api
        .v1('searchCatalogSuggestions', {
          query: { q: trimmed },
          options: { signal: controller.signal },
        })
        .then(({ suggestions: entries }) => {
          if (!controller.signal.aborted) {
            const valid = Array.isArray(entries)
              ? entries.filter(
                  (entry) =>
                    entry &&
                    typeof entry.name === 'string' &&
                    entry.name.trim().length > 0 &&
                    (entry.kind === 'person' || entry.kind === 'genre'),
                )
              : [];
            setSuggestions({ key: suggestionKey, entries: valid });
          }
        })
        .catch(() => {
          // Optional entity suggestions must not block search results.
        });
    }, 180);
    return () => {
      window.clearTimeout(timer);
      controller.abort();
    };
  }, [hasLibrary, trimmed, isFilterMode, suggestionKey]);

  // Keyword search effect (/api/v1/search); skip typing debounce when paginating or retrying the same term.
  const requestKey = JSON.stringify([trimmed, searchLimit, retryNonce]);
  useEffect(() => {
    if (!hasLibrary || !trimmed || isFilterMode) {
      prevSearchTermRef.current = '';
      setLastKeywordItems(null);
      return;
    }
    const isSameTerm = prevSearchTermRef.current === trimmed;
    prevSearchTermRef.current = trimmed;
    const controller = new AbortController();
    const runSearch = async () => {
      try {
        const response = await api.search(trimmed, { limit: searchLimit }, controller.signal);
        if (!controller.signal.aborted) {
          const nextItems = response.items ?? [];
          setResult({ key: requestKey, term: trimmed, items: nextItems });
          setLastKeywordItems(nextItems.length > 0 ? { term: trimmed, items: nextItems } : null);
        }
      } catch {
        if (!controller.signal.aborted) {
          setResult({ key: requestKey, term: trimmed, error: true });
        }
      }
    };
    const timer = window.setTimeout(() => {
      void runSearch();
    }, isSameTerm ? 0 : 180);
    return () => {
      window.clearTimeout(timer);
      controller.abort();
    };
  }, [hasLibrary, trimmed, isFilterMode, searchLimit, requestKey]);

  // Browse filter query (/api/v1/browse) for year, quality, genre, person.
  const browseKey = JSON.stringify([
    filters.kind ?? '',
    filters.libraryId ?? 0,
    filters.genre ?? '',
    filters.personId ?? 0,
    filters.year ?? 0,
    filters.minHeight ?? 0,
    filters.videoRange ?? '',
  ]);
  const browseQuery = useQuery(
    hasLibrary && isFilterMode ? ['search-browse', browseKey] : null,
    (signal) =>
      api.v1('browseCatalog', {
        query: {
          kind: filters.kind,
          library_id: filters.libraryId,
          genre: filters.genre,
          person_id: filters.personId,
          year: filters.year,
          min_height: filters.minHeight,
          video_range: filters.videoRange,
          offset: 0,
          limit: GENRE_PAGE_SIZE,
        },
        options: { signal },
      }),
    { staleTimeMs: 30_000, keepPreviousData: true },
  );

  const extraItems = extraBrowse.key === browseKey ? extraBrowse.items : [];
  const loadingMoreBrowse = extraBrowse.key === browseKey && extraBrowse.loading;
  const loadMoreBrowseError = extraBrowse.key === browseKey && extraBrowse.error;

  const browseFirstItems = browseQuery.data?.items ?? [];
  const browseSeenIds = new Set(browseFirstItems.map((item) => item.id));
  const browseItems = [
    ...browseFirstItems,
    ...extraItems.filter((item) => {
      if (browseSeenIds.has(item.id)) return false;
      browseSeenIds.add(item.id);
      return true;
    }),
  ];
  const browseTotal = browseQuery.data?.total ?? 0;
  const browseHasMore = Boolean(
    browseQuery.data &&
      !browseQuery.isPreviousData &&
      browseItems.length < browseTotal &&
      browseItems.length < GENRE_OFFSET_LIMIT,
  );

  async function handleLoadMoreBrowse() {
    if (loadingMoreBrowse || !browseHasMore) return;
    const nextOffset = browseItems.length;
    setExtraBrowse({ key: browseKey, items: extraItems, loading: true, error: false });
    try {
      const next = await api.v1('browseCatalog', {
        query: {
          kind: filters.kind,
          library_id: filters.libraryId,
          genre: filters.genre,
          person_id: filters.personId,
          year: filters.year,
          min_height: filters.minHeight,
          video_range: filters.videoRange,
          offset: nextOffset,
          limit: GENRE_PAGE_SIZE,
        },
      });
      setExtraBrowse((prev) => {
        if (prev.key !== browseKey) return prev;
        return {
          key: browseKey,
          items: [...prev.items, ...next.items],
          loading: false,
          error: false,
        };
      });
    } catch {
      setExtraBrowse((prev) =>
        prev.key === browseKey ? { ...prev, loading: false, error: true } : prev,
      );
    }
  }

  const currentSearch = result?.key === requestKey ? result : undefined;
  const hasExactItems = Boolean(currentSearch && 'items' in currentSearch);
  const hasExactError = Boolean(currentSearch && 'error' in currentSearch);
  const sameTermFallbackItems =
    !hasExactItems && lastKeywordItems && lastKeywordItems.term === trimmed
      ? lastKeywordItems.items
      : undefined;
  const previousTermFallbackItems =
    !hasExactItems && !hasExactError && lastKeywordItems && lastKeywordItems.term !== trimmed
      ? lastKeywordItems.items
      : undefined;
  const keywordItems = hasExactItems
    ? (currentSearch as { items: ItemSummary[] }).items
    : (sameTermFallbackItems ?? previousTermFallbackItems);
  const loadingMoreKeyword = Boolean(sameTermFallbackItems && !hasExactError);
  const loadMoreKeywordError = Boolean(sameTermFallbackItems && hasExactError);
  const keywordError = Boolean(hasExactError && !sameTermFallbackItems);
  const entitySuggestions = trimmed && !isFilterMode ? (suggestions?.entries ?? []) : [];

  const recentSuggestions = recent.filter((term) => term.toLowerCase() !== trimmed.toLowerCase());
  const validYearInput = parseBrowseYear(yearInput);

  const hasQualityFilter = Boolean(filters.minHeight || filters.videoRange);
  const filterContextParts = [
    filters.personName || (filters.personId ? '该演职员' : ''),
    filters.genre ? genreLabel(filters.genre) : '',
    filters.year ? `${filters.year} 年` : '',
    hasQualityFilter ? qualityLabel(filters.minHeight, filters.videoRange) : '',
    filters.kind === 'movie' ? '电影' : filters.kind === 'series' ? '剧集' : '',
  ].filter(Boolean);
  const filterContext = filterContextParts.join(' · ') || '符合条件';

  const countPrefix = filters.personName
    ? `${filters.personName}的作品 · `
    : filters.genre
      ? `${genreLabel(filters.genre)} · `
      : '';

  const yearLabel = filters.year ? `年份 · ${filters.year}` : '年份';
  const qualLabel = hasQualityFilter
    ? `画质 · ${qualityLabel(filters.minHeight, filters.videoRange)}`
    : '画质';

  function renderRecentSection(showClearButton: boolean) {
    if (recentSuggestions.length === 0) return null;
    return (
      <section className="catalog-recent-searches" aria-label="最近搜索">
        <div className="catalog-section-heading">
          <h2>最近搜索</h2>
          {showClearButton && (
            <button
              type="button"
              aria-label="清除最近搜索"
              onClick={() => {
                setRecent([]);
                saveRecentSearches(userId, []);
                inputRef.current?.focus();
              }}
            >
              清除
            </button>
          )}
        </div>
        <div className="catalog-search-chips" role="group" aria-label="最近搜索词">
          {recentSuggestions.map((term) => (
            <button key={term} type="button" onClick={() => chooseRecentTerm(term)}>
              <Icon name="search" size={14} />
              <span>{term}</span>
            </button>
          ))}
        </div>
      </section>
    );
  }

  return (
    <div className="page page--search catalog-handoff catalog-handoff--search">
      <div className="cat-bg cat-bg--ambient" aria-hidden="true" />

      <header className="catalog-handoff__search-header">
        <form
          className="catalog-search-box"
          role="search"
          onSubmit={(event) => {
            event.preventDefault();
            remember(trimmed);
          }}
        >
          <Icon name="search" size={22} />
          <input
            ref={inputRef}
            type="search"
            value={query}
            maxLength={SEARCH_INPUT_LIMIT}
            autoFocus
            placeholder="搜索片名、演员、导演、类型或年份"
            aria-label="搜索媒体库"
            onChange={(event) => updateKeyword(event.target.value)}
          />
          {query && (
            <button
              type="button"
              aria-label="清除搜索"
              onClick={() => {
                updateKeyword('');
                inputRef.current?.focus();
              }}
            >
              <Icon name="close" size={16} />
            </button>
          )}
        </form>

        {hasLibrary && (
          <div className="catalog-search-filters" ref={filterBarRef}>
            <div className="catalog-menu-anchor">
              <button
                type="button"
                ref={yearButtonRef}
                className={`catalog-tool${menu === 'year' ? ' is-open' : ''}${filters.year ? ' is-active' : ''}`}
                aria-expanded={menu === 'year'}
                aria-controls={menu === 'year' ? 'search-year-menu' : undefined}
                onClick={() => {
                  if (menu === 'year') {
                    setMenu(null);
                  } else {
                    setYearInput(filters.year?.toString() ?? '');
                    setMenu('year');
                  }
                }}
              >
                <span>{yearLabel}</span>
                <Icon name="chevronDown" size={14} />
              </button>
              {menu === 'year' && (
                <form
                  id="search-year-menu"
                  className="catalog-menu catalog-menu--year"
                  role="dialog"
                  aria-label="按上映年份筛选"
                  onSubmit={(event) => {
                    event.preventDefault();
                    if (validYearInput) {
                      applyFilters({ year: validYearInput });
                    }
                  }}
                >
                  <div className="catalog-menu-label">上映年份</div>
                  <input
                    type="text"
                    inputMode="numeric"
                    maxLength={4}
                    className="catalog-year-input"
                    placeholder="例如 2024"
                    aria-label="上映年份"
                    autoFocus
                    value={yearInput}
                    onChange={(event) =>
                      setYearInput(event.currentTarget.value.replace(/\D/g, '').slice(0, 4))
                    }
                  />
                  {trimmed && (
                    <p className="catalog-filter-note">
                      应用后将退出名称搜索，按年份和画质浏览影片。
                    </p>
                  )}
                  <div className="catalog-year-actions">
                    <button
                      type="button"
                      onClick={() => {
                        setYearInput('');
                        if (filters.year) {
                          applyFilters({ year: undefined });
                        } else {
                          setMenu(null);
                        }
                      }}
                    >
                      全部年份
                    </button>
                    <button type="submit" disabled={!validYearInput}>
                      应用
                    </button>
                  </div>
                </form>
              )}
            </div>

            <div className="catalog-menu-anchor">
              <button
                type="button"
                ref={qualityButtonRef}
                className={`catalog-tool${menu === 'quality' ? ' is-open' : ''}${hasQualityFilter ? ' is-active' : ''}`}
                aria-expanded={menu === 'quality'}
                aria-controls={menu === 'quality' ? 'search-quality-menu' : undefined}
                onClick={() => setMenu(menu === 'quality' ? null : 'quality')}
              >
                <span>{qualLabel}</span>
                <Icon name="chevronDown" size={14} />
              </button>
              {menu === 'quality' && (
                <div
                  id="search-quality-menu"
                  className="catalog-menu catalog-menu--filter"
                  role="dialog"
                  aria-label="按画质筛选"
                >
                  <div className="catalog-menu-label">画质</div>
                  <div className="catalog-resolution" role="group" aria-label="画质">
                    {QUALITY_OPTIONS.map((option) => {
                      const isActive =
                        filters.minHeight === option.height &&
                        filters.videoRange === option.videoRange;
                      return (
                        <button
                          key={option.key}
                          type="button"
                          className={isActive ? 'is-active' : undefined}
                          aria-pressed={isActive}
                          onClick={() => {
                            if (
                              option.height === undefined &&
                              option.videoRange === undefined &&
                              !isFilterMode
                            ) {
                              setMenu(null);
                              return;
                            }
                            applyFilters({
                              minHeight: option.height,
                              videoRange: option.videoRange,
                            });
                          }}
                        >
                          {option.label}
                        </button>
                      );
                    })}
                  </div>
                  {trimmed && (
                    <p className="catalog-filter-note">
                      应用后将退出名称搜索，按年份和画质浏览影片。
                    </p>
                  )}
                </div>
              )}
            </div>
          </div>
        )}
      </header>

      {!hasLibrary ? (
        <EmptyState variant="search" icon="search" title="片库还空着" />
      ) : !showResultsArea ? (
        <>
          {renderRecentSection(true)}
          <SearchGenreCards onChoose={(genre) => applyFilters({ genre }, { replace: true })} />
        </>
      ) : isFilterMode ? (
        <div className="catalog-results catalog-results--search">
          {browseQuery.error ? (
            <div className="catalog-error" role="alert">
              <p>加载影片失败，请重试。</p>
              <button type="button" onClick={() => void browseQuery.refetch()}>
                重新加载
              </button>
            </div>
          ) : browseQuery.isLoading || (browseQuery.isPreviousData && browseItems.length === 0) ? (
            <div className="catalog-skeleton-grid" aria-busy="true" aria-label="正在筛选影片">
              {Array.from({ length: 12 }, (_, index) => (
                <div className="catalog-skeleton" key={index}>
                  <div className="skeleton-art--poster" />
                  <span />
                  <span />
                </div>
              ))}
            </div>
          ) : browseItems.length > 0 ? (
            <>
              <div className="catalog-search-count" aria-live="polite">
                <span>
                  {countPrefix}
                  {browseTotal.toLocaleString('zh-CN')} 部影片
                </span>
                <button
                  type="button"
                  className="catalog-search-clear"
                  onClick={clearAllFilters}
                >
                  <span>清除筛选</span>
                  <Icon name="close" size={14} />
                </button>
              </div>
              <div className="media-grid catalog-handoff__posters">
                {browseItems.map((item) => (
                  <MediaCard
                    key={item.id}
                    item={item}
                    language="zh-CN"
                    surface="search"
                    onSelect={onOpenItem}
                    onQuickPlay={(entry) => onPlayItem(entry, false)}
                  />
                ))}
              </div>
              {loadMoreBrowseError && (
                <div className="catalog-error" role="alert">
                  <p>加载更多影片失败。</p>
                  <button type="button" onClick={() => void handleLoadMoreBrowse()}>
                    重新加载
                  </button>
                </div>
              )}
              {browseHasMore && !loadMoreBrowseError && (
                <div className="catalog-more">
                  <button
                    type="button"
                    disabled={loadingMoreBrowse}
                    onClick={() => void handleLoadMoreBrowse()}
                  >
                    {loadingMoreBrowse ? '正在加载…' : '加载更多'}
                  </button>
                  <span>
                    已显示 {browseItems.length.toLocaleString('zh-CN')} /{' '}
                    {browseTotal.toLocaleString('zh-CN')}
                  </span>
                </div>
              )}
            </>
          ) : (
            <EmptyState
              variant="search"
              icon="sliders"
              title={
                /^[A-Za-z0-9]/.test(filterContext)
                  ? `没有 ${filterContext} 的影片`
                  : `没有${filterContext}的影片`
              }
              actions={[
                {
                  label: '清除筛选',
                  variant: 'primary',
                  onClick: clearAllFilters,
                },
              ]}
            />
          )}
        </div>
      ) : (
        <div className="catalog-results catalog-results--search">
          {entitySuggestions.length > 0 && (
            <section className="catalog-people" aria-label="演职员和类型建议">
              {entitySuggestions.map(({ kind, name, person_id: personId }) => {
                const isPerson = kind === 'person';
                const displayName = isPerson ? name : genreLabel(name);
                const initialChar = Array.from(displayName)[0] ?? '?';
                return (
                  <button
                    type="button"
                    key={`${kind}:${personId ?? name}`}
                    onClick={() => {
                      remember(trimmed);
                      if (isPerson && personId) {
                        applyFilters({ personId, personName: name }, { replace: true });
                      } else {
                        applyFilters({ genre: name }, { replace: true });
                      }
                    }}
                  >
                    <span className="catalog-people__avatar" aria-hidden="true">
                      {isPerson ? initialChar : <Icon name="film" size={14} />}
                    </span>
                    <strong>{displayName}</strong>
                    <small>{isPerson ? '演职员' : '类型'}</small>
                  </button>
                );
              })}
            </section>
          )}

          {keywordError ? (
            <div className="catalog-error" role="alert">
              <p>搜索失败，请重试。</p>
              <button type="button" onClick={() => setRetryNonce((n) => n + 1)}>
                重新加载
              </button>
            </div>
          ) : !keywordItems ? (
            <div className="catalog-skeleton-grid" aria-busy="true" aria-label="正在搜索">
              {Array.from({ length: 12 }, (_, index) => (
                <div className="catalog-skeleton" key={index}>
                  <div className="skeleton-art--poster" />
                  <span />
                  <span />
                </div>
              ))}
            </div>
          ) : keywordItems.length > 0 ? (
            <>
              <div className="catalog-search-count" aria-live="polite">
                <span>{keywordItems.length.toLocaleString('zh-CN')} 部影片</span>
              </div>
              <div className="media-grid catalog-handoff__posters">
                {keywordItems.map((item) => (
                  <MediaCard
                    key={item.id}
                    item={item}
                    language="zh-CN"
                    surface="search"
                    onSelect={(entry) => {
                      remember(trimmed);
                      onOpenItem(entry);
                    }}
                    onQuickPlay={(entry) => {
                      remember(trimmed);
                      onPlayItem(entry, false);
                    }}
                  />
                ))}
              </div>
              {loadMoreKeywordError && (
                <div className="catalog-error" role="alert">
                  <p>加载更多影片失败。</p>
                  <button type="button" onClick={() => setRetryNonce((n) => n + 1)}>
                    重新加载
                  </button>
                </div>
              )}
              {(hasExactItems || Boolean(sameTermFallbackItems)) &&
                !loadMoreKeywordError &&
                (loadingMoreKeyword ||
                  (keywordItems.length >= searchLimit && searchLimit < SEARCH_MAX_LIMIT)) && (
                  <div className="catalog-more">
                    <button
                      type="button"
                      disabled={loadingMoreKeyword}
                      onClick={() =>
                        setSearchLimit((prev) => Math.min(SEARCH_MAX_LIMIT, prev + SEARCH_PAGE_STEP))
                      }
                    >
                      {loadingMoreKeyword ? '正在加载…' : '加载更多'}
                    </button>
                    <span>已显示 {keywordItems.length.toLocaleString('zh-CN')}</span>
                  </div>
                )}
            </>
          ) : (
            <>
              <EmptyState variant="search" icon="search" title={`没有找到“${trimmed}”`} />
              <div className="es-suggest">
                {renderRecentSection(false)}
                <SearchGenreCards
                  headingId="search-empty-genres-heading"
                  onChoose={(genre) => applyFilters({ genre }, { replace: true })}
                />
              </div>
            </>
          )}
        </div>
      )}
    </div>
  );
}
