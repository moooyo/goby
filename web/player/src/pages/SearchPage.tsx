import { useEffect, useRef, useState } from 'react';
import { api, type ItemKind, type ItemSummary } from '../lib/api.ts';
import { parseSearchQuery, serializeSearchQuery } from '../lib/routeQuery.ts';
import { MediaCard } from '../components/MediaCard';
import { PosterPreviewProvider } from '../components/PosterPreview';
import { Icon } from '../components/Icons';
import '../styles/catalog-handoff.css';

interface SearchPageProps {
  routeQuery?: string;
  onQueryChange?: (query: string) => void;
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
  return (
    <PosterPreviewProvider key={props.routeQuery ?? ''}>
      <CatalogSearch {...props} />
    </PosterPreviewProvider>
  );
}

function CatalogSearch({ routeQuery, onQueryChange, onOpenItem, onPlayItem }: SearchPageProps) {
  const initial = parseSearchQuery(routeQuery);
  const [query, setQuery] = useState(initial.q);
  const [selectedKind, setSelectedKind] = useState(initial.kind);
  const [result, setResult] = useState<SearchResult>();
  const [retryNonce, setRetryNonce] = useState(0);
  const inputRef = useRef<HTMLInputElement>(null);
  const trimmed = query.trim();
  const requestKey = JSON.stringify([trimmed, selectedKind, retryNonce]);
  const current = result?.key === requestKey ? result : undefined;
  const results = current && 'items' in current ? current.items : undefined;
  const error = current && 'error' in current;

  function updateSearch(q: string, kind: ItemKind | undefined) {
    setQuery(q);
    setSelectedKind(kind);
    onQueryChange?.(serializeSearchQuery({ q, kind }));
  }

  useEffect(() => {
    if (!trimmed) return;
    const controller = new AbortController();
    const timer = window.setTimeout(async () => {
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
        <form className="catalog-handoff__search-box" role="search" onSubmit={(event) => event.preventDefault()}>
          <Icon name="search" size={22} />
          <input ref={inputRef} type="search" value={query} autoFocus
            placeholder="搜索电影、剧集、单集或音乐"
            aria-label="搜索媒体库" onChange={(event) => updateSearch(event.target.value, selectedKind)} />
          {query && (
            <button type="button" aria-label="清除搜索" onClick={() => {
              updateSearch('', selectedKind);
              inputRef.current?.focus();
            }}><Icon name="close" size={16} /></button>
          )}
        </form>
        <div className="catalog-handoff__segments" role="group" aria-label="搜索结果类型">
          {KIND_CHIPS.map((chip) => (
            <button key={chip.label} type="button" aria-pressed={selectedKind === chip.kind}
              onClick={() => updateSearch(query, chip.kind)}>{chip.label}</button>
          ))}
        </div>
      </header>

      <div className="catalog-handoff__results">
        {!trimmed ? (
          <section className="catalog-handoff__empty">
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
                <MediaCard key={item.id} item={item} language="zh-CN" onSelect={onOpenItem}
                  onQuickPlay={(entry) => onPlayItem(entry, false)} />
              ))}
            </div>
          </>
        )}
      </div>
    </div>
  );
}
