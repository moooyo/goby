import { useCallback, useEffect, useRef, useState } from 'react';
import type { FormEvent, KeyboardEvent } from 'react';
import { AdminApiError } from '../../api/adminClient';
import type { AdminClient, CatalogSearchItem, MetadataDocument } from '../../api/adminClient';
import {
  INSTANT_SEARCH_DEBOUNCE_MS,
  INSTANT_SEARCH_LIMIT,
  shouldAutoSearchCatalog,
  stepSearchSelectionIndex,
} from './metadataHelpers';

export interface MetadataLocatorPanelProps {
  client: AdminClient;
  itemIdInput: string;
  onItemIdInputChange: (next: string) => void;
  loadedDoc: MetadataDocument | null;
  loading: boolean;
  onLoadItemById: (itemId: number) => void;
  onError: (message: string | null, toast?: boolean) => void;
  onUnauthorized: () => void;
}

export function MetadataLocatorPanel({
  client,
  itemIdInput,
  onItemIdInputChange,
  loadedDoc,
  loading,
  onLoadItemById,
  onError,
  onUnauthorized,
}: MetadataLocatorPanelProps) {
  const [searchQuery, setSearchQuery] = useState('');
  const [searchResults, setSearchResults] = useState<CatalogSearchItem[]>([]);
  const [searching, setSearching] = useState(false);
  const [hasSearched, setHasSearched] = useState(false);
  const [activeIndex, setActiveIndex] = useState(-1);

  const searchSeqRef = useRef(0);
  const debounceTimerRef = useRef<number | null>(null);
  const resultButtonRefs = useRef<Array<HTMLButtonElement | null>>([]);

  const clearPendingDebounce = useCallback(() => {
    if (debounceTimerRef.current !== null) {
      window.clearTimeout(debounceTimerRef.current);
      debounceTimerRef.current = null;
    }
  }, []);

  const executeSearch = useCallback(
    async (trimmedQuery: string) => {
      const reqSeq = ++searchSeqRef.current;
      setSearching(true);
      onError(null);
      try {
        const res = await client.searchCatalog(trimmedQuery, { limit: INSTANT_SEARCH_LIMIT });
        if (reqSeq !== searchSeqRef.current) {
          return;
        }
        const items = res.items ?? [];
        setSearchResults(items);
        setHasSearched(true);
        setActiveIndex(-1);
      } catch (err: unknown) {
        if (reqSeq !== searchSeqRef.current) {
          return;
        }
        if (err instanceof AdminApiError && err.status === 401) {
          onUnauthorized();
          return;
        }
        const msg = err instanceof Error ? err.message : 'Failed to search catalog items.';
        onError(msg, true);
      } finally {
        if (reqSeq === searchSeqRef.current) {
          setSearching(false);
        }
      }
    },
    [client, onError, onUnauthorized],
  );

  // Instant debounced catalog search when typing >= 2 characters.
  useEffect(() => {
    clearPendingDebounce();
    const trimmed = searchQuery.trim();
    if (!trimmed) {
      searchSeqRef.current += 1;
      setSearchResults([]);
      setHasSearched(false);
      setSearching(false);
      setActiveIndex(-1);
      return;
    }
    if (!shouldAutoSearchCatalog(trimmed)) {
      return;
    }
    debounceTimerRef.current = window.setTimeout(() => {
      debounceTimerRef.current = null;
      void executeSearch(trimmed);
    }, INSTANT_SEARCH_DEBOUNCE_MS);
    return () => {
      clearPendingDebounce();
    };
  }, [searchQuery, clearPendingDebounce, executeSearch]);

  // Keep keyboard-highlighted search result visible inside the scrollable list.
  useEffect(() => {
    if (activeIndex < 0) {
      return;
    }
    const el = resultButtonRefs.current[activeIndex];
    el?.scrollIntoView?.({ block: 'nearest' });
  }, [activeIndex]);

  function handleSelectSearchItem(item: CatalogSearchItem) {
    clearPendingDebounce();
    onItemIdInputChange(String(item.id));
    onLoadItemById(item.id);
  }

  function handleSearchCatalog(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    clearPendingDebounce();
    const trimmed = searchQuery.trim();
    if (!trimmed) {
      searchSeqRef.current += 1;
      setSearchResults([]);
      setHasSearched(false);
      setActiveIndex(-1);
      return;
    }
    void executeSearch(trimmed);
  }

  function handleSearchKeyDown(event: KeyboardEvent<HTMLInputElement>) {
    if (event.key === 'ArrowDown' && searchResults.length > 0) {
      event.preventDefault();
      setActiveIndex((prev) => stepSearchSelectionIndex(prev, searchResults.length, 'next'));
      return;
    }
    if (event.key === 'ArrowUp' && searchResults.length > 0) {
      event.preventDefault();
      setActiveIndex((prev) => stepSearchSelectionIndex(prev, searchResults.length, 'prev'));
      return;
    }
    if (event.key === 'Enter' && activeIndex >= 0 && activeIndex < searchResults.length) {
      event.preventDefault();
      const chosen = searchResults[activeIndex];
      if (chosen) {
        handleSelectSearchItem(chosen);
      }
      return;
    }
    if (event.key === 'Escape' && activeIndex !== -1) {
      event.preventDefault();
      setActiveIndex(-1);
    }
  }

  function handleClearSearch() {
    clearPendingDebounce();
    searchSeqRef.current += 1;
    setSearchQuery('');
    setSearchResults([]);
    setHasSearched(false);
    setSearching(false);
    setActiveIndex(-1);
  }

  function handleLoadItem(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const id = Number.parseInt(itemIdInput.trim(), 10);
    if (!Number.isSafeInteger(id) || id <= 0) {
      onError('Enter a valid positive integer item ID.');
      return;
    }
    onLoadItemById(id);
  }

  const itemIdInputDiffers =
    loadedDoc !== null && itemIdInput.trim() !== String(loadedDoc.item_id);
  const activeOptionId =
    activeIndex >= 0 && searchResults[activeIndex]
      ? `meta-search-result-${searchResults[activeIndex].id}`
      : undefined;

  return (
    <div className="panel">
      <div className="panel-header">
        <div>
          <h2 className="panel-title">Locate Catalog Item</h2>
          <p className="panel-subtitle">
            Type 2+ characters for instant search via <code>GET /api/v1/search</code> (use{' '}
            <code>&uarr;</code>/<code>&darr;</code> + <code>Enter</code> to load), or load directly
            by numeric Catalog Item ID.
          </p>
        </div>
      </div>

      <form className="inline-form" onSubmit={handleSearchCatalog}>
        <div className="field field-grow">
          <label htmlFor="meta-search-query">Search Catalog Item</label>
          <input
            id="meta-search-query"
            type="text"
            placeholder="Search by movie, series, or episode title..."
            value={searchQuery}
            aria-activedescendant={activeOptionId}
            aria-autocomplete="list"
            onChange={(e) => setSearchQuery(e.target.value)}
            onKeyDown={handleSearchKeyDown}
          />
        </div>
        <button type="submit" className="btn btn-primary" disabled={searching || !searchQuery.trim()}>
          {searching ? 'Searching...' : 'Search'}
        </button>
        {(searchQuery || hasSearched) && (
          <button
            type="button"
            className="btn btn-ghost"
            onClick={handleClearSearch}
          >
            Clear
          </button>
        )}
      </form>

      {hasSearched && (
        searchResults.length === 0 ? (
          <div className="muted-mono">No catalog items matched &ldquo;{searchQuery.trim()}&rdquo;.</div>
        ) : (
          <div className="search-results-list" role="list" aria-label="Catalog search results">
            {searchResults.map((item, idx) => {
              const isHighlighted = idx === activeIndex;
              const isLoaded = loadedDoc?.item_id === item.id;
              return (
                <button
                  key={item.id}
                  id={`meta-search-result-${item.id}`}
                  ref={(el) => {
                    resultButtonRefs.current[idx] = el;
                  }}
                  type="button"
                  className={`search-result-item${isHighlighted || isLoaded ? ' is-selected' : ''}`}
                  aria-current={isHighlighted ? 'true' : undefined}
                  onMouseEnter={() => setActiveIndex(idx)}
                  onClick={() => handleSelectSearchItem(item)}
                >
                  <span className="search-result-title">{item.title}</span>
                  <span className="search-result-meta">
                    <span className="badge badge-acc">{item.kind}</span>
                    {item.release_year ? <span className="muted-mono">{item.release_year}</span> : null}
                    <span className="muted-mono">#{item.id}</span>
                  </span>
                </button>
              );
            })}
          </div>
        )
      )}

      <form className="inline-form" onSubmit={handleLoadItem}>
        <div className="field">
          <label htmlFor="meta-item-id">Catalog Item ID</label>
          <input
            id="meta-item-id"
            type="number"
            min={1}
            step={1}
            placeholder="Enter item ID"
            value={itemIdInput}
            onChange={(e) => onItemIdInputChange(e.target.value)}
            required
          />
        </div>
        <button
          type="submit"
          className="btn btn-primary"
          disabled={loading || !itemIdInput.trim()}
        >
          {loading ? 'Loading...' : 'Load Metadata'}
        </button>
        {loadedDoc && (
          <span className="muted-mono">
            Loaded item #{loadedDoc.item_id} · schema {loadedDoc.metadata.format || 'goby.meta.v1'} v{loadedDoc.metadata.version || 1}
          </span>
        )}
      </form>

      {itemIdInputDiffers && loadedDoc && (
        <div className="alert alert-warn" role="status">
          Catalog Item ID input (<code>{itemIdInput.trim() || 'blank'}</code>) differs from
          currently loaded item <code>#{loadedDoc.item_id}</code>. Click{' '}
          <strong>Load Metadata</strong> to switch items; all edits below still target loaded
          item <code>#{loadedDoc.item_id}</code>.
        </div>
      )}
    </div>
  );
}
