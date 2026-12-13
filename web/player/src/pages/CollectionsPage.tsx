import { useEffect, useState, type FormEvent } from 'react';
import {
  api,
  type CollectionDetail,
  type CollectionKind,
  type CollectionSummary,
  type CollectionVisibility,
  type ItemSummary,
} from '../lib/api.ts';
import { formatDurationMs, formatKindLabel } from '../lib/format.ts';
import { Icon } from '../components/Icons';

interface CollectionsPageProps {
  collectionId?: number;
  currentUserId: number;
  isAdmin: boolean;
  revision: number;
  onOpenCollection: (collectionId: number) => void;
  onBackToList: () => void;
  onOpenItem: (item: ItemSummary) => void;
  onPlayItem: (item: ItemSummary, restart?: boolean) => void;
  onNotify: (message: string) => void;
}

type KindFilter = 'all' | CollectionKind;

function formatCollectionKind(kind: CollectionKind): string {
  return kind === 'boxset' ? 'Collection' : 'Playlist';
}

function formatVisibility(visibility: CollectionVisibility): string {
  switch (visibility) {
    case 'public':
      return 'Public';
    case 'shared':
      return 'Shared';
    default:
      return 'Private';
  }
}

export function CollectionsPage({
  collectionId,
  currentUserId,
  isAdmin,
  revision,
  onOpenCollection,
  onBackToList,
  onOpenItem,
  onPlayItem,
  onNotify,
}: CollectionsPageProps) {
  const [kindFilter, setKindFilter] = useState<KindFilter>('all');
  const [collections, setCollections] = useState<CollectionSummary[]>([]);
  const [detail, setDetail] = useState<CollectionDetail | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');
  const [busy, setBusy] = useState(false);
  const [retryNonce, setRetryNonce] = useState(0);

  // Create form state.
  const [showCreateForm, setShowCreateForm] = useState(false);
  const [newTitle, setNewTitle] = useState('');
  const [newKind, setNewKind] = useState<CollectionKind>('playlist');
  const [newVisibility, setNewVisibility] = useState<CollectionVisibility>('private');
  const [newOverview, setNewOverview] = useState('');

  // Load list view when collectionId is unset.
  useEffect(() => {
    if (collectionId) return;
    const controller = new AbortController();
    setLoading(true);
    setError('');
    setDetail(null);

    api
      .listCollections(
        {
          kind: kindFilter === 'all' ? undefined : kindFilter,
          limit: 100,
        },
        controller.signal,
      )
      .then((res) => {
        setCollections(res.collections ?? []);
      })
      .catch((err) => {
        if (!controller.signal.aborted) {
          setError(err instanceof Error ? err.message : 'Failed to load collections.');
        }
      })
      .finally(() => {
        if (!controller.signal.aborted) {
          setLoading(false);
        }
      });

    return () => controller.abort();
  }, [collectionId, kindFilter, revision, retryNonce]);

  // Load detail view when collectionId is present.
  useEffect(() => {
    if (!collectionId) return;
    const controller = new AbortController();
    setLoading(true);
    setError('');

    api
      .getCollection(collectionId, controller.signal)
      .then((res) => {
        setDetail(res);
      })
      .catch((err) => {
        if (!controller.signal.aborted) {
          setError(err instanceof Error ? err.message : 'Failed to load collection.');
        }
      })
      .finally(() => {
        if (!controller.signal.aborted) {
          setLoading(false);
        }
      });

    return () => controller.abort();
  }, [collectionId, revision, retryNonce]);

  async function handleCreateSubmit(event: FormEvent) {
    event.preventDefault();
    const title = newTitle.trim();
    if (!title || busy) return;
    setBusy(true);
    try {
      const created = await api.createCollection({
        kind: newKind,
        title,
        visibility: newVisibility,
        overview: newOverview.trim() || undefined,
      });
      setNewTitle('');
      setNewOverview('');
      setShowCreateForm(false);
      onNotify(`${formatCollectionKind(created.kind)} "${created.title}" created.`);
      onOpenCollection(created.id);
    } catch (err) {
      onNotify(err instanceof Error ? err.message : 'Unable to create collection.');
    } finally {
      setBusy(false);
    }
  }

  async function handleMoveEntry(index: number, delta: -1 | 1) {
    if (!detail || busy) return;
    const target = index + delta;
    if (target < 0 || target >= detail.entries.length) return;
    const orderedIds = detail.entries.map((e) => e.item_id);
    const [moved] = orderedIds.splice(index, 1);
    orderedIds.splice(target, 0, moved);
    setBusy(true);
    try {
      const updated = await api.reorderCollectionItems(detail.id, orderedIds);
      setDetail(updated);
      onNotify('Updated item order.');
    } catch (err) {
      onNotify(err instanceof Error ? err.message : 'Unable to reorder items.');
    } finally {
      setBusy(false);
    }
  }

  async function handleRemoveEntry(itemId: number) {
    if (!detail || busy) return;
    setBusy(true);
    try {
      const updated = await api.removeCollectionItem(detail.id, itemId);
      setDetail(updated);
      onNotify('Removed item from list.');
    } catch (err) {
      onNotify(err instanceof Error ? err.message : 'Unable to remove item.');
    } finally {
      setBusy(false);
    }
  }

  async function handleDeleteCollection() {
    if (!detail || busy) return;
    setBusy(true);
    try {
      await api.deleteCollection(detail.id);
      onNotify(`Deleted "${detail.title}".`);
      onBackToList();
    } catch (err) {
      onNotify(err instanceof Error ? err.message : 'Unable to delete collection.');
    } finally {
      setBusy(false);
    }
  }

  // --- Detail View (#/collections/:id) ---
  if (collectionId) {
    if (loading && !detail) {
      return (
        <div className="page page--collections" aria-busy="true" aria-label="Loading collection">
          <div className="skeleton-block skeleton-heading" style={{ marginBottom: 18 }} />
          <div className="collection-entry-list">
            {Array.from({ length: 6 }, (_, i) => (
              <div key={i} className="skeleton-block skeleton-row" />
            ))}
          </div>
        </div>
      );
    }

    if (error || !detail) {
      return (
        <section className="page-state">
          <p className="alert alert--error" role="alert">
            {error || 'Collection not found.'}
          </p>
          <div className="page-state__actions">
            <button
              type="button"
              className="btn btn--primary"
              onClick={() => setRetryNonce((n) => n + 1)}
            >
              Retry
            </button>
            <button type="button" className="btn btn--ghost" onClick={onBackToList}>
              <Icon name="back" size={16} />
              <span>All Collections</span>
            </button>
          </div>
        </section>
      );
    }

    const canManage = isAdmin || detail.owner_user_id === currentUserId;

    return (
      <div className="page page--collections">
        <div className="detail-nav">
          <button type="button" className="btn btn--ghost" onClick={onBackToList}>
            <Icon name="back" size={16} />
            <span>Collections &amp; Playlists</span>
          </button>
        </div>

        <header className="collection-header">
          <div className="collection-header__copy">
            <div className="detail-kicker">
              <span>{formatCollectionKind(detail.kind)}</span>
              <span>{formatVisibility(detail.visibility)}</span>
              <span>
                {detail.item_count} {detail.item_count === 1 ? 'item' : 'items'}
              </span>
            </div>
            <h1>{detail.title}</h1>
            {detail.overview && <p className="detail-overview">{detail.overview}</p>}
          </div>

          <div className="collection-header__actions">
            {detail.items.length > 0 && (
              <button
                type="button"
                className="btn btn--primary"
                onClick={() => onPlayItem(detail.items[0], false)}
              >
                <Icon name="play" size={16} />
                <span>Play First</span>
              </button>
            )}
            {canManage && (
              <button
                type="button"
                className="btn btn--ghost"
                disabled={busy}
                onClick={handleDeleteCollection}
              >
                <Icon name="trash" size={16} />
                <span>Delete</span>
              </button>
            )}
          </div>
        </header>

        {detail.entries.length === 0 ? (
          <section className="page-state">
            <p className="muted">
              No items in this {formatCollectionKind(detail.kind).toLowerCase()} yet. Open any
              movie or episode and use &ldquo;Add to List&rdquo;.
            </p>
          </section>
        ) : (
          <div className="collection-entry-list">
            {detail.entries.map((entry, idx) => {
              const item = entry.item;
              const isPlayable =
                item &&
                (item.kind === 'movie' ||
                  item.kind === 'episode' ||
                  item.kind === 'track' ||
                  item.kind === 'other');
              const posterSrc = item?.poster_url ? api.resolveMediaUrl(item.poster_url) : '';
              return (
                <div key={`${entry.item_id}-${entry.position}`} className="collection-entry-row">
                  <span className="collection-entry-row__pos">#{idx + 1}</span>

                  {isPlayable && item ? (
                    <button
                      type="button"
                      className="episode-row__play"
                      aria-label={`Play ${item.title}`}
                      onClick={() => onPlayItem(item, false)}
                    >
                      <Icon name="play" size={15} />
                    </button>
                  ) : (
                    <div className="collection-entry-row__thumb">
                      {posterSrc ? (
                        <img src={posterSrc} alt={item?.title ?? ''} />
                      ) : (
                        <span>{(item?.title ?? '#').slice(0, 2).toUpperCase()}</span>
                      )}
                    </div>
                  )}

                  <button
                    type="button"
                    className="episode-row__main"
                    disabled={!item}
                    onClick={() => item && onOpenItem(item)}
                  >
                    <span className="episode-row__top">
                      <strong>{item ? item.title : `Item #${entry.item_id}`}</strong>
                    </span>
                    <span className="episode-row__bottom">
                      {item && <span>{formatKindLabel(item.kind)}</span>}
                      {item?.release_year ? <span>{item.release_year}</span> : null}
                      {item?.duration_ms ? <span>{formatDurationMs(item.duration_ms)}</span> : null}
                    </span>
                  </button>

                  {detail.can_edit && (
                    <div className="collection-entry-row__controls">
                      <button
                        type="button"
                        className="btn btn--ghost btn--icon"
                        aria-label="Move up"
                        title="Move up"
                        disabled={busy || idx === 0}
                        onClick={() => handleMoveEntry(idx, -1)}
                      >
                        <Icon name="arrowUp" size={15} />
                      </button>
                      <button
                        type="button"
                        className="btn btn--ghost btn--icon"
                        aria-label="Move down"
                        title="Move down"
                        disabled={busy || idx === detail.entries.length - 1}
                        onClick={() => handleMoveEntry(idx, 1)}
                      >
                        <Icon name="arrowDown" size={15} />
                      </button>
                      <button
                        type="button"
                        className="btn btn--ghost btn--icon"
                        aria-label="Remove from list"
                        title="Remove from list"
                        disabled={busy}
                        onClick={() => handleRemoveEntry(entry.item_id)}
                      >
                        <Icon name="trash" size={15} />
                      </button>
                    </div>
                  )}
                </div>
              );
            })}
          </div>
        )}
      </div>
    );
  }

  // --- List View (#/collections) ---
  return (
    <div className="page page--collections">
      <header className="collections-toolbar">
        <div>
          <h1>Collections &amp; Playlists</h1>
          <p className="muted">Browse curated boxsets and ordered playlists.</p>
        </div>
        <button
          type="button"
          className="btn btn--primary"
          onClick={() => setShowCreateForm((v) => !v)}
        >
          <Icon name="plus" size={16} />
          <span>{showCreateForm ? 'Cancel' : 'New List'}</span>
        </button>
      </header>

      {showCreateForm && (
        <form className="collection-create-form" onSubmit={handleCreateSubmit}>
          <div className="collection-create-form__row">
            <label className="collection-field">
              <span>Title</span>
              <input
                type="text"
                required
                placeholder="e.g. Sci-Fi Marathon"
                value={newTitle}
                onChange={(e) => setNewTitle(e.target.value)}
              />
            </label>

            <label className="collection-field">
              <span>Type</span>
              <select
                value={newKind}
                onChange={(e) => setNewKind(e.target.value as CollectionKind)}
              >
                <option value="playlist">Playlist</option>
                <option value="boxset">Collection (BoxSet)</option>
              </select>
            </label>

            <label className="collection-field">
              <span>Visibility</span>
              <select
                value={newVisibility}
                onChange={(e) => setNewVisibility(e.target.value as CollectionVisibility)}
              >
                <option value="private">Private</option>
                <option value="shared">Shared</option>
                <option value="public">Public</option>
              </select>
            </label>
          </div>

          <label className="collection-field">
            <span>Overview (optional)</span>
            <input
              type="text"
              placeholder="Short description"
              value={newOverview}
              onChange={(e) => setNewOverview(e.target.value)}
            />
          </label>

          <div className="collection-create-form__actions">
            <button type="submit" className="btn btn--primary" disabled={busy || !newTitle.trim()}>
              Create
            </button>
          </div>
        </form>
      )}

      <div className="season-tabs" role="tablist" aria-label="Collection type filter">
        {(['all', 'playlist', 'boxset'] as KindFilter[]).map((tab) => (
          <button
            key={tab}
            type="button"
            role="tab"
            aria-selected={kindFilter === tab}
            className={`season-tab ${kindFilter === tab ? 'is-active' : ''}`}
            onClick={() => setKindFilter(tab)}
          >
            {tab === 'all' ? 'All' : tab === 'playlist' ? 'Playlists' : 'Collections'}
          </button>
        ))}
      </div>

      {loading && collections.length === 0 ? (
        <div className="collections-grid" aria-busy="true" aria-label="Loading collections">
          {Array.from({ length: 6 }, (_, i) => (
            <div key={i} className="collection-card">
              <div className="skeleton-block skeleton-art--landscape" />
              <div className="collection-card__meta">
                <div className="skeleton-block skeleton-line" />
                <div className="skeleton-block skeleton-line skeleton-line--short" />
              </div>
            </div>
          ))}
        </div>
      ) : error ? (
        <section className="page-state">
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
        </section>
      ) : collections.length === 0 ? (
        <section className="page-state">
          <p className="muted">No collections or playlists yet. Click &ldquo;New List&rdquo; to create one.</p>
        </section>
      ) : (
        <div className="collections-grid">
          {collections.map((col) => {
            const posterSrc = col.poster_url ? api.resolveMediaUrl(col.poster_url) : '';
            return (
              <button
                key={col.id}
                type="button"
                className="collection-card"
                onClick={() => onOpenCollection(col.id)}
              >
                <div className="collection-card__cover">
                  {posterSrc ? (
                    <img src={posterSrc} alt={col.title} />
                  ) : (
                    <div className="media-card__placeholder" aria-hidden="true">
                      <span className="media-card__kind-tag">{formatCollectionKind(col.kind)}</span>
                      <span className="media-card__monogram">
                        {col.title.slice(0, 2).toUpperCase()}
                      </span>
                    </div>
                  )}
                </div>
                <div className="collection-card__meta">
                  <strong>{col.title}</strong>
                  <div className="collection-card__sub">
                    <span>{formatCollectionKind(col.kind)}</span>
                    <span>{formatVisibility(col.visibility)}</span>
                    <span>
                      {col.item_count} {col.item_count === 1 ? 'item' : 'items'}
                    </span>
                  </div>
                  {col.overview && <p className="collection-card__overview">{col.overview}</p>}
                </div>
              </button>
            );
          })}
        </div>
      )}
    </div>
  );
}
