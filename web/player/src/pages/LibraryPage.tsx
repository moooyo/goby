import { useEffect, useRef, useState } from 'react';
import {
  api,
  type ItemKind,
  type ItemSummary,
  type LibraryView,
  type SortField,
} from '../lib/api.ts';
import {
  parseLibraryQuery,
  serializeLibraryQuery,
  type LibraryCodecFilter,
  type LibraryDecadeFilter,
  type LibraryResolutionFilter,
  type LibraryStatusFilter,
} from '../lib/routeQuery.ts';
import { MediaCard } from '../components/MediaCard';

const PAGE_SIZE = 48;
const TEXT_FILTER_DEBOUNCE_MS = 250;

function resolveDecadeRange(decade: LibraryDecadeFilter): { year_min?: number; year_max?: number } {
  switch (decade) {
    case '2020s':
      return { year_min: 2020, year_max: 2029 };
    case '2010s':
      return { year_min: 2010, year_max: 2019 };
    case '2000s':
      return { year_min: 2000, year_max: 2009 };
    case '1990s':
      return { year_min: 1990, year_max: 1999 };
    case 'classic':
      return { year_max: 1989 };
    default:
      return {};
  }
}

interface LibraryPageProps {
  libraryId: number;
  library?: LibraryView;
  routeQuery?: string;
  revision: number;
  onQueryChange?: (libraryId: number, query: string) => void;
  onOpenItem: (item: ItemSummary) => void;
  onPlayItem: (item: ItemSummary, restart?: boolean) => void;
}

export function LibraryPage({
  libraryId,
  library,
  routeQuery,
  revision,
  onQueryChange,
  onOpenItem,
  onPlayItem,
}: LibraryPageProps) {
  const initial = parseLibraryQuery(routeQuery);
  const [sortBy, setSortBy] = useState<SortField>(initial.sortBy);
  const [desc, setDesc] = useState(initial.desc);
  const [kindFilter, setKindFilter] = useState<ItemKind | ''>(initial.kind);
  const [statusFilter, setStatusFilter] = useState<LibraryStatusFilter>(initial.status);
  const [favoriteOnly, setFavoriteOnly] = useState(initial.favoriteOnly);
  const [minHeightFilter, setMinHeightFilter] = useState<LibraryResolutionFilter>(initial.minHeight);
  const [codecFilter, setCodecFilter] = useState<LibraryCodecFilter>(initial.codec);
  const [decadeFilter, setDecadeFilter] = useState<LibraryDecadeFilter>(initial.decade);
  const [genreInput, setGenreInput] = useState(initial.genre);
  const [genreFilter, setGenreFilter] = useState(initial.genre);
  const [tagInput, setTagInput] = useState(initial.tag);
  const [tagFilter, setTagFilter] = useState(initial.tag);
  const [offset, setOffset] = useState((initial.page - 1) * PAGE_SIZE);
  const [items, setItems] = useState<ItemSummary[]>([]);
  const [total, setTotal] = useState(0);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');
  const [retryNonce, setRetryNonce] = useState(0);

  const hydratedKeyRef = useRef<string>(`${libraryId}?${routeQuery ?? ''}`);

  // Re-hydrate filter/sort/page state when switching libraries or navigating via Back/Forward.
  useEffect(() => {
    const nextKey = `${libraryId}?${routeQuery ?? ''}`;
    if (hydratedKeyRef.current === nextKey) return;
    hydratedKeyRef.current = nextKey;
    const parsed = parseLibraryQuery(routeQuery);
    setSortBy(parsed.sortBy);
    setDesc(parsed.desc);
    setKindFilter(parsed.kind);
    setStatusFilter(parsed.status);
    setFavoriteOnly(parsed.favoriteOnly);
    setMinHeightFilter(parsed.minHeight);
    setCodecFilter(parsed.codec);
    setDecadeFilter(parsed.decade);
    setGenreInput(parsed.genre);
    setGenreFilter(parsed.genre);
    setTagInput(parsed.tag);
    setTagFilter(parsed.tag);
    setOffset((parsed.page - 1) * PAGE_SIZE);
  }, [libraryId, routeQuery]);

  // Persist active library filters/sort/page to URL hash query params.
  useEffect(() => {
    const nextQuery = serializeLibraryQuery({
      kind: kindFilter,
      sortBy,
      desc,
      status: statusFilter,
      favoriteOnly,
      minHeight: minHeightFilter,
      codec: codecFilter,
      decade: decadeFilter,
      genre: genreFilter,
      tag: tagFilter,
      page: Math.floor(offset / PAGE_SIZE) + 1,
    });
    hydratedKeyRef.current = `${libraryId}?${nextQuery}`;
    onQueryChange?.(libraryId, nextQuery);
  }, [
    libraryId,
    kindFilter,
    sortBy,
    desc,
    statusFilter,
    favoriteOnly,
    minHeightFilter,
    codecFilter,
    decadeFilter,
    genreFilter,
    tagFilter,
    offset,
    onQueryChange,
  ]);

  useEffect(() => {
    const trimmed = genreInput.trim();
    if (trimmed === genreFilter) return;
    const timer = window.setTimeout(() => {
      setGenreFilter(trimmed);
      setOffset(0);
    }, TEXT_FILTER_DEBOUNCE_MS);
    return () => window.clearTimeout(timer);
  }, [genreInput, genreFilter]);

  useEffect(() => {
    const trimmed = tagInput.trim();
    if (trimmed === tagFilter) return;
    const timer = window.setTimeout(() => {
      setTagFilter(trimmed);
      setOffset(0);
    }, TEXT_FILTER_DEBOUNCE_MS);
    return () => window.clearTimeout(timer);
  }, [tagInput, tagFilter]);

  useEffect(() => {
    const controller = new AbortController();
    setLoading(true);
    setError('');
    const { year_min, year_max } = resolveDecadeRange(decadeFilter);
    const watched =
      statusFilter === 'watched' ? true : statusFilter === 'unwatched' ? false : undefined;
    api
      .browseLibrary(
        libraryId,
        {
          kind: kindFilter || undefined,
          sort_by: sortBy,
          desc,
          offset,
          limit: PAGE_SIZE,
          watched,
          favorite: favoriteOnly ? true : undefined,
          min_height: minHeightFilter ? Number(minHeightFilter) : undefined,
          codec: codecFilter || undefined,
          year_min,
          year_max,
          genre: genreFilter || undefined,
          tag: tagFilter || undefined,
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
  }, [
    libraryId,
    kindFilter,
    sortBy,
    desc,
    statusFilter,
    favoriteOnly,
    minHeightFilter,
    codecFilter,
    decadeFilter,
    genreFilter,
    tagFilter,
    offset,
    revision,
    retryNonce,
  ]);

  const commitGenre = () => {
    const trimmed = genreInput.trim();
    if (trimmed !== genreFilter) {
      setGenreFilter(trimmed);
      setOffset(0);
    }
  };

  const commitTag = () => {
    const trimmed = tagInput.trim();
    if (trimmed !== tagFilter) {
      setTagFilter(trimmed);
      setOffset(0);
    }
  };

  const activeFacetCount =
    (statusFilter ? 1 : 0) +
    (favoriteOnly ? 1 : 0) +
    (minHeightFilter ? 1 : 0) +
    (codecFilter ? 1 : 0) +
    (decadeFilter ? 1 : 0) +
    (genreFilter ? 1 : 0) +
    (tagFilter ? 1 : 0);

  const clearFilters = () => {
    setStatusFilter('');
    setFavoriteOnly(false);
    setMinHeightFilter('');
    setCodecFilter('');
    setDecadeFilter('');
    setGenreInput('');
    setGenreFilter('');
    setTagInput('');
    setTagFilter('');
    setOffset(0);
  };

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

      <section className="facet-bar" aria-label="Library filters">
        <label className="facet-bar__field">
          <span>Status</span>
          <select
            aria-label="Status filter"
            value={statusFilter}
            onChange={(e) => {
              setStatusFilter(e.target.value as LibraryStatusFilter);
              setOffset(0);
            }}
          >
            <option value="">All</option>
            <option value="unwatched">Unwatched</option>
            <option value="watched">Watched</option>
          </select>
        </label>

        <button
          type="button"
          className={`btn btn--ghost facet-bar__toggle${favoriteOnly ? ' is-active' : ''}`}
          aria-pressed={favoriteOnly}
          onClick={() => {
            setFavoriteOnly((prev) => !prev);
            setOffset(0);
          }}
        >
          Favorites
        </button>

        <label className="facet-bar__field">
          <span>Resolution</span>
          <select
            aria-label="Resolution filter"
            value={minHeightFilter}
            onChange={(e) => {
              setMinHeightFilter(e.target.value as LibraryResolutionFilter);
              setOffset(0);
            }}
          >
            <option value="">Any</option>
            <option value="2160">4K (2160p+)</option>
            <option value="1080">1080p+</option>
            <option value="720">720p+</option>
          </select>
        </label>

        <label className="facet-bar__field">
          <span>Codec</span>
          <select
            aria-label="Video codec filter"
            value={codecFilter}
            onChange={(e) => {
              setCodecFilter(e.target.value as LibraryCodecFilter);
              setOffset(0);
            }}
          >
            <option value="">Any</option>
            <option value="hevc">HEVC</option>
            <option value="h264">H.264</option>
            <option value="av1">AV1</option>
          </select>
        </label>

        <label className="facet-bar__field">
          <span>Decade</span>
          <select
            aria-label="Year range filter"
            value={decadeFilter}
            onChange={(e) => {
              setDecadeFilter(e.target.value as LibraryDecadeFilter);
              setOffset(0);
            }}
          >
            <option value="">Any</option>
            <option value="2020s">2020s</option>
            <option value="2010s">2010s</option>
            <option value="2000s">2000s</option>
            <option value="1990s">1990s</option>
            <option value="classic">Classic (&lt;1990)</option>
          </select>
        </label>

        <label className="facet-bar__field">
          <span>Genre</span>
          <input
            type="text"
            className="facet-bar__input"
            aria-label="Genre filter"
            placeholder="e.g. Sci-Fi"
            value={genreInput}
            onChange={(e) => setGenreInput(e.target.value)}
            onBlur={commitGenre}
            onKeyDown={(e) => {
              if (e.key === 'Enter') {
                e.preventDefault();
                commitGenre();
              }
            }}
          />
        </label>

        <label className="facet-bar__field">
          <span>Tag</span>
          <input
            type="text"
            className="facet-bar__input"
            aria-label="Tag filter"
            placeholder="e.g. hdr"
            value={tagInput}
            onChange={(e) => setTagInput(e.target.value)}
            onBlur={commitTag}
            onKeyDown={(e) => {
              if (e.key === 'Enter') {
                e.preventDefault();
                commitTag();
              }
            }}
          />
        </label>

        {activeFacetCount > 0 && (
          <div className="facet-bar__actions">
            <span className="facet-bar__badge" aria-live="polite">
              {activeFacetCount} {activeFacetCount === 1 ? 'filter' : 'filters'}
            </span>
            <button
              type="button"
              className="btn btn--ghost facet-bar__clear"
              onClick={clearFilters}
            >
              Clear Filters
            </button>
          </div>
        )}
      </section>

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

      {loading && items.length === 0 ? (
        <div className="media-grid" aria-busy="true" aria-label="Loading library">
          {Array.from({ length: 18 }, (_, i) => (
            <div key={i} className="media-card">
              <div className="skeleton-block skeleton-art--poster" />
              <div className="skeleton-block skeleton-line" />
              <div className="skeleton-block skeleton-line skeleton-line--short" />
            </div>
          ))}
        </div>
      ) : error && items.length === 0 ? null : items.length === 0 ? (
        <section className="page-state">
          <p>No items match the current filter.</p>
        </section>
      ) : (
        <>
          <div className={`media-grid ${loading ? 'media-grid--loading' : ''}`} aria-busy={loading}>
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
                onClick={() => {
                  setOffset((v) => Math.max(0, v - PAGE_SIZE));
                  window.scrollTo({ top: 0, behavior: 'smooth' });
                }}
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
                onClick={() => {
                  setOffset((v) => v + PAGE_SIZE);
                  window.scrollTo({ top: 0, behavior: 'smooth' });
                }}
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
