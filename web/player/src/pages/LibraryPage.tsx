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
const TEXT_FILTER_DEBOUNCE_MS = 250;

type StatusFilter = '' | 'unwatched' | 'watched';
type ResolutionFilter = '' | '2160' | '1080' | '720';
type CodecFilter = '' | 'hevc' | 'h264' | 'av1';
type DecadeFilter = '' | '2020s' | '2010s' | '2000s' | '1990s' | 'classic';

function resolveDecadeRange(decade: DecadeFilter): { year_min?: number; year_max?: number } {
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
  const [statusFilter, setStatusFilter] = useState<StatusFilter>('');
  const [favoriteOnly, setFavoriteOnly] = useState(false);
  const [minHeightFilter, setMinHeightFilter] = useState<ResolutionFilter>('');
  const [codecFilter, setCodecFilter] = useState<CodecFilter>('');
  const [decadeFilter, setDecadeFilter] = useState<DecadeFilter>('');
  const [genreInput, setGenreInput] = useState('');
  const [genreFilter, setGenreFilter] = useState('');
  const [tagInput, setTagInput] = useState('');
  const [tagFilter, setTagFilter] = useState('');
  const [offset, setOffset] = useState(0);
  const [items, setItems] = useState<ItemSummary[]>([]);
  const [total, setTotal] = useState(0);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');

  useEffect(() => {
    setOffset(0);
    setKindFilter('');
    setStatusFilter('');
    setFavoriteOnly(false);
    setMinHeightFilter('');
    setCodecFilter('');
    setDecadeFilter('');
    setGenreInput('');
    setGenreFilter('');
    setTagInput('');
    setTagFilter('');
  }, [libraryId]);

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
              setStatusFilter(e.target.value as StatusFilter);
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
              setMinHeightFilter(e.target.value as ResolutionFilter);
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
              setCodecFilter(e.target.value as CodecFilter);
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
              setDecadeFilter(e.target.value as DecadeFilter);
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
