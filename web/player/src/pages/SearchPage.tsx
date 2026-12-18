import { useEffect, useRef, useState } from 'react';
import { api, type CatalogSuggestion, type ItemKind, type ItemSummary } from '../lib/api.ts';
import { parseBrowseYear, parseGenreQuery, parseSearchQuery, parseVideoBrowseQuery, serializeGenreQuery, serializeSearchQuery, serializeVideoBrowseQuery } from '../lib/routeQuery.ts';
import { SearchGenreCards, SearchGenreResults } from './SearchGenres';
import { SearchVideoBrowse, VideoBrowseFilters } from './SearchVideoBrowse';
import { loadRecentSearches, rememberSearch, saveRecentSearches, SEARCH_INPUT_LIMIT, suggestSearchTitles } from '../lib/searchSuggestions.ts';
import { MediaCard } from '../components/MediaCard';
import { PosterPreviewProvider } from '../components/PosterPreview';
import { Icon } from '../components/Icons';
import '../styles/catalog-handoff.css';

interface SearchPageProps {
  userId: number;
  suggestedTitles: readonly string[];
  routeQuery?: string;
  onQueryChange?: (query: string) => void;
  onNavigateQuery: (query: string) => void;
  onOpenItem: (item: ItemSummary) => void;
  onPlayItem: (item: ItemSummary, restart?: boolean) => void;
}

const SEARCH_LIMIT = 40;
const KIND_CHIPS: Array<{ label: string; kind?: ItemKind }> = [
  { label: '全部' },
  { label: '电影', kind: 'movie' },
  { label: '剧集', kind: 'series' },
  { label: '单集', kind: 'episode' },
  { label: '专辑', kind: 'album' },
  { label: '曲目', kind: 'track' },
];

type SearchResult = { key: string; items: ItemSummary[] } | { key: string; error: true };

export function SearchPage(props: SearchPageProps) {
  const videoBrowse = parseVideoBrowseQuery(props.routeQuery);
  const genreView = parseGenreQuery(props.routeQuery);
  return (
    <PosterPreviewProvider key={props.routeQuery ?? ''}>
      {videoBrowse ? (
        <div className="page page--search catalog-handoff catalog-handoff--search">
          <SearchVideoBrowse state={videoBrowse} onChange={(state) => props.onNavigateQuery(serializeVideoBrowseQuery(state))}
            onClear={() => props.onNavigateQuery('')}
            onOpenItem={props.onOpenItem} onPlayItem={props.onPlayItem} />
        </div>
      ) : genreView ? (
        <div className="page page--search catalog-handoff catalog-handoff--search">
          <SearchGenreResults {...genreView}
            onPageChange={(page) => props.onNavigateQuery(serializeGenreQuery(genreView.genre, page))}
            onClear={() => props.onNavigateQuery('')}
            onOpenItem={props.onOpenItem} onPlayItem={props.onPlayItem} />
        </div>
      ) : <CatalogSearch {...props} />}
    </PosterPreviewProvider>
  );
}

function CatalogSearch({ userId, suggestedTitles, routeQuery, onQueryChange, onNavigateQuery, onOpenItem, onPlayItem }: SearchPageProps) {
  const initial = parseSearchQuery(routeQuery);
  const [query, setQuery] = useState(initial.q);
  const [selectedKind, setSelectedKind] = useState(initial.kind);
  const [filtersExpanded, setFiltersExpanded] = useState(false);
  const [result, setResult] = useState<SearchResult>();
  const [suggestions, setSuggestions] = useState<{ key: string; entries: CatalogSuggestion[] }>();
  const [retryNonce, setRetryNonce] = useState(0);
  const [recent, setRecent] = useState(() => loadRecentSearches(userId));
  const inputRef = useRef<HTMLInputElement>(null);
  const trimmed = query.trim();
  const requestKey = JSON.stringify([trimmed, selectedKind, retryNonce]);
  const current = result?.key === requestKey ? result : undefined;
  const results = current && 'items' in current ? current.items : undefined;
  const error = current && 'error' in current;
  const recentSuggestions = recent.filter((term) => term.toLowerCase() !== trimmed.toLowerCase());
  const titleSuggestions = suggestSearchTitles(suggestedTitles, trimmed, recent);
  const showSuggestions = (!trimmed || results?.length === 0) && (recent.length > 0 || titleSuggestions.length > 0);
  const entitySuggestions = suggestions?.key === requestKey ? suggestions.entries : [];

  function remember(term: string) {
    if (!term.trim() || term.trim().length > SEARCH_INPUT_LIMIT) return;
    const next = rememberSearch(recent, term);
    setRecent(next);
    saveRecentSearches(userId, next);
  }

  function chooseSuggestion(term: string) {
    updateSearch(term, undefined);
    remember(term);
    inputRef.current?.focus();
  }

  function updateSearch(q: string, kind: ItemKind | undefined) {
    setQuery(q);
    setSelectedKind(kind);
    onQueryChange?.(serializeSearchQuery({ q, kind }));
  }

  useEffect(() => {
    if (!trimmed) return;
    const controller = new AbortController();
    const timer = window.setTimeout(async () => {
      if (trimmed.length >= 2 && trimmed.length <= 80) {
        void api.v1('searchCatalogSuggestions', { query: { q: trimmed }, options: { signal: controller.signal } }).then(({ suggestions: entries }) => {
          if (!controller.signal.aborted) setSuggestions({ key: requestKey, entries });
        }).catch(() => {
          // Metadata suggestions are optional and must not hide normal search results.
        });
      }
      try {
        const response = await api.search(trimmed, {
          kinds: selectedKind ? [selectedKind] : undefined,
          limit: SEARCH_LIMIT,
        }, controller.signal);
        if (!controller.signal.aborted) setResult({ key: requestKey, items: response.items ?? [] });
      } catch {
        if (!controller.signal.aborted) setResult({ key: requestKey, error: true });
      }
    }, 180);
    return () => {
      window.clearTimeout(timer);
      controller.abort();
    };
  }, [trimmed, selectedKind, requestKey]);

  return (
    <div className="page page--search catalog-handoff catalog-handoff--search">
      <header className="catalog-handoff__search-header">
        <form className="catalog-handoff__search-box" role="search" onSubmit={(event) => {
          event.preventDefault();
          remember(trimmed);
        }}>
          <Icon name="search" size={22} />
          <input ref={inputRef} type="search" value={query} maxLength={SEARCH_INPUT_LIMIT} autoFocus
            placeholder="搜索电影、剧集、单集或音乐"
            aria-label="搜索媒体库" onChange={(event) => updateSearch(event.target.value, selectedKind)} />
          {query && (
            <button type="button" aria-label="清除搜索" onClick={() => {
              updateSearch('', selectedKind);
              inputRef.current?.focus();
            }}><Icon name="close" size={16} /></button>
          )}
        </form>
        <div className="catalog-search-controls">
          <div className="catalog-handoff__segments" role="group" aria-label="搜索结果类型">
            {KIND_CHIPS.map((chip) => (
              <button key={chip.label} type="button" aria-pressed={selectedKind === chip.kind}
                onClick={() => updateSearch(query, chip.kind)}>{chip.label}</button>
            ))}
          </div>
          <button type="button" className="catalog-handoff__tool catalog-search-controls__toggle"
            aria-controls="catalog-search-filters" aria-expanded={filtersExpanded} onClick={() => setFiltersExpanded(!filtersExpanded)}>年份与画质</button>
        </div>
        <div id="catalog-search-filters" className="catalog-search-filters" data-expanded={filtersExpanded}>
          <VideoBrowseFilters state={{ page: 1, kind: selectedKind === 'movie' || selectedKind === 'series' ? selectedKind : undefined }}
            onChange={(patch) => onNavigateQuery(serializeVideoBrowseQuery({
              page: 1, kind: selectedKind === 'movie' || selectedKind === 'series' ? selectedKind : undefined, ...patch,
            }))} />
        </div>
        {parseBrowseYear(trimmed) && <button type="button" className="catalog-handoff__text-button video-browse-year-hint"
          onClick={() => onNavigateQuery(serializeVideoBrowseQuery({ year: Number(trimmed), page: 1 }))}>浏览 {trimmed} 年作品</button>}
      </header>

      <div className={`catalog-handoff__results${showSuggestions ? ' has-search-suggestions' : ''}`}>
        {entitySuggestions.length > 0 && <section className="video-browse-suggestions" aria-label="演职员和类型建议">
          <div className="search-suggestions__chips">{entitySuggestions.map(({ kind, name, person_id: personId }) => (
            <button type="button" key={`${kind}:${personId ?? name}`} onClick={() => {
              remember(trimmed);
              onNavigateQuery(serializeVideoBrowseQuery(kind === 'person' && personId
                ? { personId, personName: name, page: 1 } : { genre: name, page: 1 }));
            }}><Icon name={kind === 'person' ? 'info' : 'movie'} size={15} /><span>{name}<small>{kind === 'person' ? '演职员' : '类型'}</small></span></button>
          ))}</div>
        </section>}
        {!trimmed ? (
          <section className="catalog-handoff__empty search-idle">
            <span className="catalog-handoff__empty-icon"><Icon name="search" size={26} /></span>
            <h1>搜索媒体库</h1>
            <p>输入名称，查找电影、剧集、单集或音乐。</p>
          </section>
        ) : error ? (
          <div className="catalog-handoff__error" role="alert">
            <span>搜索失败，请重试。</span>
            <button type="button" className="catalog-handoff__text-button" onClick={() => setRetryNonce((n) => n + 1)}>重新搜索</button>
          </div>
        ) : !results ? (
          <div className="media-grid catalog-handoff__posters" aria-busy="true" aria-label="正在搜索">
            {Array.from({ length: 12 }, (_, i) => <div key={i}><div className="skeleton-block skeleton-art--poster" /><div className="skeleton-block skeleton-line" /></div>)}
          </div>
        ) : results.length === 0 ? (
          <section className="catalog-handoff__empty">
            <span className="catalog-handoff__empty-icon"><Icon name="search" size={26} /></span>
            <h1>没有找到「{trimmed}」</h1>
            {selectedKind ? (
              <button type="button" className="catalog-handoff__tool" onClick={() => updateSearch(query, undefined)}>查看全部类型</button>
            ) : <p>试试其他关键词。</p>}
          </section>
        ) : (
          <>
            <div className="catalog-handoff__results-bar" aria-live="polite">
              {results.length === SEARCH_LIMIT ? `显示前 ${SEARCH_LIMIT} 条结果` : `显示 ${results.length} 条结果`}
            </div>
            <div className="media-grid catalog-handoff__posters">
              {results.map((item) => (
                <MediaCard key={item.id} item={item} language="zh-CN" surface="search" onSelect={(entry) => {
                  remember(trimmed);
                  onOpenItem(entry);
                }} onQuickPlay={(entry) => {
                  remember(trimmed);
                  onPlayItem(entry, false);
                }} />
              ))}
            </div>
          </>
        )}
        {showSuggestions && (
          <div className="search-suggestions">
            {recent.length > 0 && (
              <section aria-label="最近搜索">
                <div className="search-suggestions__header">
                  <h2>最近搜索</h2>
                  <button type="button" className="catalog-handoff__text-button" aria-label="清除最近搜索" onClick={() => {
                    setRecent([]);
                    saveRecentSearches(userId, []);
                    inputRef.current?.focus();
                  }}>清除</button>
                </div>
                <div className="search-suggestions__chips" role="group" aria-label="最近搜索词">
                  {recentSuggestions.map((term) => (
                    <button key={term} type="button" onClick={() => chooseSuggestion(term)}>
                      <Icon name="search" size={14} /><span>{term}</span>
                    </button>
                  ))}
                </div>
              </section>
            )}
            {titleSuggestions.length > 0 && (
              <section aria-label="来自最近入库的搜索建议">
                <div className="search-suggestions__header"><h2>试试搜这些</h2><span>来自最近入库</span></div>
                <div className="search-suggestions__chips">
                  {titleSuggestions.map((term) => (
                    <button key={term} type="button" onClick={() => chooseSuggestion(term)}>
                      <Icon name="search" size={14} /><span>{term}</span>
                    </button>
                  ))}
                </div>
              </section>
            )}
          </div>
        )}
        {(!trimmed || results?.length === 0) && (
          <SearchGenreCards onChoose={(genre) => onNavigateQuery(serializeGenreQuery(genre))} />
        )}
      </div>
    </div>
  );
}
