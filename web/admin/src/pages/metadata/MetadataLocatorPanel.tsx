import { useState } from 'react';
import type { FormEvent } from 'react';
import { AdminApiError } from '../../api/adminClient';
import type { AdminClient, CatalogSearchItem, MetadataDocument } from '../../api/adminClient';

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

  async function handleSearchCatalog(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const trimmed = searchQuery.trim();
    if (!trimmed) {
      setSearchResults([]);
      setHasSearched(false);
      return;
    }
    setSearching(true);
    onError(null);
    try {
      const res = await client.searchCatalog(trimmed, { limit: 20 });
      setSearchResults(res.items ?? []);
      setHasSearched(true);
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg = err instanceof Error ? err.message : 'Failed to search catalog items.';
      onError(msg, true);
    } finally {
      setSearching(false);
    }
  }

  function handleSelectSearchItem(item: CatalogSearchItem) {
    onItemIdInputChange(String(item.id));
    onLoadItemById(item.id);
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

  return (
    <div className="panel">
      <div className="panel-header">
        <div>
          <h2 className="panel-title">Locate Catalog Item</h2>
          <p className="panel-subtitle">
            Search by title via <code>GET /api/v1/search</code> or load directly by numeric Catalog Item ID (supports deep-link <code>#/metadata/&lt;id&gt;</code>).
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
            onChange={(e) => setSearchQuery(e.target.value)}
          />
        </div>
        <button type="submit" className="btn btn-primary" disabled={searching || !searchQuery.trim()}>
          {searching ? 'Searching...' : 'Search'}
        </button>
        {(searchQuery || hasSearched) && (
          <button
            type="button"
            className="btn btn-ghost"
            onClick={() => {
              setSearchQuery('');
              setSearchResults([]);
              setHasSearched(false);
            }}
          >
            Clear
          </button>
        )}
      </form>

      {hasSearched && (
        searchResults.length === 0 ? (
          <div className="muted-mono">No catalog items matched &ldquo;{searchQuery.trim()}&rdquo;.</div>
        ) : (
          <div className="search-results-list" role="list">
            {searchResults.map((item) => (
              <button
                key={item.id}
                type="button"
                className={`search-result-item${loadedDoc?.item_id === item.id ? ' is-selected' : ''}`}
                onClick={() => handleSelectSearchItem(item)}
              >
                <span className="search-result-title">{item.title}</span>
                <span className="search-result-meta">
                  <span className="badge badge-acc">{item.kind}</span>
                  {item.release_year ? <span className="muted-mono">{item.release_year}</span> : null}
                  <span className="muted-mono">#{item.id}</span>
                </span>
              </button>
            ))}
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
