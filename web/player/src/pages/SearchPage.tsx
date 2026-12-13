import { useEffect, useState } from 'react';
import { api, type ItemKind, type ItemSummary } from '../lib/api.ts';
import { parseSearchQuery, serializeSearchQuery } from '../lib/routeQuery.ts';
import { MediaCard } from '../components/MediaCard';
import { Icon } from '../components/Icons';

interface SearchPageProps {
  routeQuery?: string;
  onQueryChange?: (query: string) => void;
  onOpenItem: (item: ItemSummary) => void;
  onPlayItem: (item: ItemSummary, restart?: boolean) => void;
}

const KIND_CHIPS: Array<{ label: string; kind?: ItemKind }> = [
  { label: 'All' },
  { label: 'Movies', kind: 'movie' },
  { label: 'Series', kind: 'series' },
  { label: 'Episodes', kind: 'episode' },
  { label: 'Albums', kind: 'album' },
  { label: 'Tracks', kind: 'track' },
];

export function SearchPage({
  routeQuery,
  onQueryChange,
  onOpenItem,
  onPlayItem,
}: SearchPageProps) {
  const initial = parseSearchQuery(routeQuery);
  const [query, setQuery] = useState(initial.q);
  const [selectedKind, setSelectedKind] = useState<ItemKind | undefined>(initial.kind);
  const [results, setResults] = useState<ItemSummary[]>([]);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState('');
  const [retryNonce, setRetryNonce] = useState(0);

  // Sync state when navigating via Back/Forward between different search hash queries.
  useEffect(() => {
    const parsed = parseSearchQuery(routeQuery);
    setQuery(parsed.q);
    setSelectedKind(parsed.kind);
  }, [routeQuery]);

  // Persist search query and kind filter in URL hash query params.
  useEffect(() => {
    onQueryChange?.(serializeSearchQuery({ q: query, kind: selectedKind }));
  }, [query, selectedKind, onQueryChange]);

  useEffect(() => {
    const trimmed = query.trim();
    if (!trimmed) {
      setResults([]);
      setLoading(false);
      setError('');
      return;
    }

    const controller = new AbortController();
    const timer = setTimeout(() => {
      setLoading(true);
      setError('');
      api
        .search(
          trimmed,
          {
            kinds: selectedKind ? [selectedKind] : undefined,
            limit: 40,
          },
          controller.signal,
        )
        .then((res) => setResults(res.items ?? []))
        .catch((err) => {
          if (!controller.signal.aborted) {
            setError(err instanceof Error ? err.message : 'Search failed.');
          }
        })
        .finally(() => {
          if (!controller.signal.aborted) {
            setLoading(false);
          }
        });
    }, 180);

    return () => {
      clearTimeout(timer);
      controller.abort();
    };
  }, [query, selectedKind, retryNonce]);

  return (
    <div className="page page--search">
      <header className="search-header">
        <div className="search-input-wrap">
          <Icon name="search" size={18} />
          <input
            type="search"
            value={query}
            onChange={(e) => setQuery(e.target.value)}
            placeholder="Search movies, series, episodes, music…"
            aria-label="Search catalog"
            autoFocus
          />
        </div>

        <div className="chip-row">
          {KIND_CHIPS.map((chip) => (
            <button
              key={chip.label}
              type="button"
              className={`chip chip--button ${selectedKind === chip.kind ? 'is-active' : ''}`}
              onClick={() => setSelectedKind(chip.kind)}
            >
              {chip.label}
            </button>
          ))}
        </div>
      </header>

      {error && (
        <div className="inline-error-bar">
          <p className="alert alert--error" role="alert">
            {error}
          </p>
          <button
            type="button"
            className="btn btn--primary"
            onClick={() => setRetryNonce((n) => n + 1)}
          >
            Retry
          </button>
        </div>
      )}

      {!query.trim() ? (
        <section className="page-state">
          <p>Type a title to search your libraries.</p>
        </section>
      ) : loading ? (
        <div className="media-grid" aria-busy="true" aria-label="Searching">
          {Array.from({ length: 12 }, (_, i) => (
            <div key={i} className="media-card">
              <div className="skeleton-block skeleton-art--poster" />
              <div className="skeleton-block skeleton-line" />
              <div className="skeleton-block skeleton-line skeleton-line--short" />
            </div>
          ))}
        </div>
      ) : error && results.length === 0 ? null : results.length === 0 ? (
        <section className="page-state">
          <p>No results found for “{query.trim()}”.</p>
        </section>
      ) : (
        <div className="media-grid">
          {results.map((item) => (
            <MediaCard
              key={item.id}
              item={item}
              variant="poster"
              onSelect={onOpenItem}
              onQuickPlay={(entry) => onPlayItem(entry, false)}
            />
          ))}
        </div>
      )}
    </div>
  );
}
