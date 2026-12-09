import { useEffect, useState } from 'react';
import {
  api,
  type ItemKind,
  type ItemSummary,
  type LibraryView,
  type SortField,
} from '../lib/api.ts';
import { MediaCard } from '../components/MediaCard';

const PAGE_SIZE = 48;

interface LibraryPageProps {
  libraryId: number;
  library?: LibraryView;
  revision: number;
  onOpenItem: (item: ItemSummary) => void;
  onPlayItem: (item: ItemSummary, restart?: boolean) => void;
}

export function LibraryPage({
  libraryId,
  library,
  revision,
  onOpenItem,
  onPlayItem,
}: LibraryPageProps) {
  const [sortBy, setSortBy] = useState<SortField>('sort_title');
  const [desc, setDesc] = useState(false);
  const [kindFilter, setKindFilter] = useState<ItemKind | ''>('');
  const [offset, setOffset] = useState(0);
  const [items, setItems] = useState<ItemSummary[]>([]);
  const [total, setTotal] = useState(0);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');

  useEffect(() => {
    setOffset(0);
    setKindFilter('');
  }, [libraryId]);

  useEffect(() => {
    const controller = new AbortController();
    setLoading(true);
    setError('');
    api
      .browseLibrary(
        libraryId,
        {
          kind: kindFilter || undefined,
          sort_by: sortBy,
          desc,
          offset,
          limit: PAGE_SIZE,
        },
        controller.signal,
      )
      .then((page) => {
        setItems(page.items ?? []);
        setTotal(page.total ?? 0);
      })
      .catch((err) => {
        if (!controller.signal.aborted) {
          setError(err instanceof Error ? err.message : 'Failed to load library.');
        }
      })
      .finally(() => {
        if (!controller.signal.aborted) {
          setLoading(false);
        }
      });
    return () => controller.abort();
  }, [libraryId, kindFilter, sortBy, desc, offset, revision]);

  const currentPage = Math.floor(offset / PAGE_SIZE) + 1;
  const totalPages = Math.max(1, Math.ceil(total / PAGE_SIZE));

  return (
    <div className="page page--library">
      <header className="page-header">
        <div>
          <h1>{library?.name ?? `Library #${libraryId}`}</h1>
          <p className="page-header__meta">
            {total} {total === 1 ? 'item' : 'items'}
          </p>
        </div>

        <div className="toolbar">
          <label className="toolbar__select">
            <span>Kind</span>
            <select
              value={kindFilter}
              onChange={(e) => {
                setKindFilter(e.target.value as ItemKind | '');
                setOffset(0);
              }}
            >
              <option value="">All</option>
              <option value="movie">Movies</option>
              <option value="series">Series</option>
              <option value="episode">Episodes</option>
              <option value="album">Albums</option>
            </select>
          </label>

          <label className="toolbar__select">
            <span>Sort</span>
            <select
              value={sortBy}
              onChange={(e) => {
                setSortBy(e.target.value as SortField);
                setOffset(0);
              }}
            >
              <option value="sort_title">Title</option>
              <option value="added_at">Date Added</option>
              <option value="premiere_date">Release Date</option>
              <option value="community_rating">Rating</option>
            </select>
          </label>

          <button
            type="button"
            className="btn btn--ghost"
            onClick={() => {
              setDesc((prev) => !prev);
              setOffset(0);
            }}
          >
            {desc ? 'Descending' : 'Ascending'}
          </button>
        </div>
      </header>

      {error && (
        <p className="alert alert--error" role="alert">
          {error}
        </p>
      )}

      {loading && items.length === 0 ? (
        <section className="page-state">
          <div className="spinner" aria-label="Loading" />
          <p>Loading library…</p>
        </section>
      ) : items.length === 0 ? (
        <section className="page-state">
          <p>No items match the current filter.</p>
        </section>
      ) : (
        <>
          <div className="media-grid">
            {items.map((item) => (
              <MediaCard
                key={item.id}
                item={item}
                variant="poster"
                onSelect={onOpenItem}
                onQuickPlay={(entry) => onPlayItem(entry, false)}
              />
            ))}
          </div>

          {totalPages > 1 && (
            <nav className="pagination" aria-label="Library pagination">
              <button
                type="button"
                className="btn btn--ghost"
                disabled={offset === 0 || loading}
                onClick={() => setOffset((v) => Math.max(0, v - PAGE_SIZE))}
              >
                Previous
              </button>
              <span className="pagination__status">
                Page {currentPage} of {totalPages}
              </span>
              <button
                type="button"
                className="btn btn--ghost"
                disabled={offset + PAGE_SIZE >= total || loading}
                onClick={() => setOffset((v) => v + PAGE_SIZE)}
              >
                Next
              </button>
            </nav>
          )}
        </>
      )}
    </div>
  );
}
