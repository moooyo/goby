import { useEffect, useState } from 'react';
import { api, type ItemKind, type ItemSummary } from '../lib/api.ts';
import { MediaCard } from '../components/MediaCard';
import { Icon } from '../components/Icons';

interface SearchPageProps {
  onOpenItem: (item: ItemSummary) => void;
  onPlayItem: (item: ItemSummary, restart?: boolean) => void;
}

const KIND_CHIPS: Array<{ label: string; kind?: ItemKind }> = [
  { label: 'All' },
  { label: 'Movies', kind: 'movie' },
  { label: 'Series', kind: 'series' },
  { label: 'Episodes', kind: 'episode' },
];

export function SearchPage({ onOpenItem, onPlayItem }: SearchPageProps) {
  const [query, setQuery] = useState('');
  const [selectedKind, setSelectedKind] = useState<ItemKind | undefined>(undefined);
  const [results, setResults] = useState<ItemSummary[]>([]);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState('');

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
  }, [query, selectedKind]);

  return (
    <div className="page page--search">
      <header className="search-header">
        <div className="search-input-wrap">
          <Icon name="search" size={18} />
          <input
            type="search"
            value={query}
            onChange={(e) => setQuery(e.target.value)}
            placeholder="Search movies, series, episodes…"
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
        <p className="alert alert--error" role="alert">
          {error}
        </p>
      )}

      {!query.trim() ? (
        <section className="page-state">
          <p>Type a title to search your libraries.</p>
        </section>
      ) : loading ? (
        <section className="page-state">
          <div className="spinner" aria-label="Searching" />
          <p>Searching…</p>
        </section>
      ) : results.length === 0 ? (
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
