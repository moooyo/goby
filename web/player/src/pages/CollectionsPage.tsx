import { useEffect, useState, type FormEvent } from 'react';
import { useQuery, useQueryCache } from '@goby/shared/queryCache';
import {
  api,
  type CollectionKind,
  type CollectionVisibility,
  type ItemSummary,
} from '../lib/api.ts';
import { formatDurationZh } from './detail/detailHelpers.ts';
import { Icon } from '../components/Icons';
import { chineseKindLabels } from '../components/MediaCard';
import '../styles/catalog-handoff.css';

interface CollectionsPageProps {
  collectionId?: number;
  currentUserId: number;
  isAdmin: boolean;
  onOpenCollection: (collectionId: number) => void;
  onBackToList: () => void;
  onOpenItem: (item: ItemSummary) => void;
  onPlayItem: (item: ItemSummary, restart?: boolean) => void;
  onNotify: (message: string) => void;
}

type KindFilter = 'all' | CollectionKind;

function formatCollectionKind(kind: CollectionKind): string {
  return kind === 'boxset' ? '合集' : '片单';
}

function formatVisibility(visibility: CollectionVisibility): string {
  switch (visibility) {
    case 'public':
      return '公开';
    case 'shared':
      return '共享';
    default:
      return '私有';
  }
}

export function CollectionsPage({
  collectionId,
  currentUserId,
  isAdmin,
  onOpenCollection,
  onBackToList,
  onOpenItem,
  onPlayItem,
  onNotify,
}: CollectionsPageProps) {
  const queryCache = useQueryCache();
  const [kindFilter, setKindFilter] = useState<KindFilter>('all');
  const [busy, setBusy] = useState(false);

  // Create form state.
  const [showCreateForm, setShowCreateForm] = useState(false);
  const [newTitle, setNewTitle] = useState('');
  const [newKind, setNewKind] = useState<CollectionKind>('playlist');
  const [newVisibility, setNewVisibility] = useState<CollectionVisibility>('private');
  const [newOverview, setNewOverview] = useState('');

  // Edit form state (collection detail).
  const [showEditForm, setShowEditForm] = useState(false);
  const [editTitle, setEditTitle] = useState('');
  const [editOverview, setEditOverview] = useState('');
  const [editVisibility, setEditVisibility] = useState<CollectionVisibility>('private');

  // Drag-and-drop reorder state.
  const [dragIndex, setDragIndex] = useState<number | null>(null);
  const [dropIndex, setDropIndex] = useState<number | null>(null);

  useEffect(() => {
    if (!showCreateForm && !showEditForm) return;
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === 'Escape') {
        e.stopPropagation();
        setShowCreateForm(false);
        setShowEditForm(false);
      }
    };
    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  }, [showCreateForm, showEditForm]);

  const listQuery = useQuery(
    collectionId ? null : (['collections', 'list', kindFilter] as const),
    (signal) =>
      api.listCollections(
        { kind: kindFilter === 'all' ? undefined : kindFilter, limit: 100 },
        signal,
      ),
    { staleTimeMs: 30_000 },
  );

  const detailKey = collectionId ? (['collections', 'detail', collectionId] as const) : null;
  const detailQuery = useQuery(
    detailKey,
    (signal) => api.getCollection(collectionId!, signal),
    { staleTimeMs: 30_000 },
  );

  const collections = listQuery.data?.collections ?? [];
  const detail = detailQuery.data ?? null;
  const loading = collectionId ? detailQuery.isLoading : listQuery.isLoading;
  const error = (collectionId ? detailQuery.error : listQuery.error)?.message ?? '';

  function openEditForm() {
    if (!detail) return;
    setEditTitle(detail.title);
    setEditOverview(detail.overview ?? '');
    setEditVisibility(detail.visibility);
    setShowEditForm(true);
  }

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
      queryCache.invalidate('collections');
      onNotify(`已创建${formatCollectionKind(created.kind)}「${created.title}」`);
      onOpenCollection(created.id);
    } catch (err) {
      onNotify(err instanceof Error ? err.message : '无法创建片单。');
    } finally {
      setBusy(false);
    }
  }

  async function handleEditSubmit(event: FormEvent) {
    event.preventDefault();
    if (!detail || !detailKey || busy) return;
    const title = editTitle.trim();
    if (!title) return;
    const canManage = isAdmin || detail.owner_user_id === currentUserId;
    setBusy(true);
    try {
      const updated = await api.updateCollection(detail.id, {
        title,
        overview: editOverview.trim(),
        ...(canManage ? { visibility: editVisibility } : {}),
      });
      queryCache.setQueryData(detailKey, {
        ...detail,
        ...updated,
      });
      queryCache.invalidate(['collections', 'list']);
      setShowEditForm(false);
      onNotify(`已更新「${updated.title}」`);
    } catch (err) {
      onNotify(err instanceof Error ? err.message : '无法更新片单信息。');
    } finally {
      setBusy(false);
    }
  }

  async function reorderEntries(fromIndex: number, toIndex: number) {
    if (!detail || !detailKey || busy) return;
    if (
      fromIndex < 0 ||
      toIndex < 0 ||
      fromIndex >= detail.entries.length ||
      toIndex >= detail.entries.length ||
      fromIndex === toIndex
    ) {
      return;
    }
    const orderedIds = detail.entries.map((e) => e.item_id);
    const [moved] = orderedIds.splice(fromIndex, 1);
    orderedIds.splice(toIndex, 0, moved);
    setBusy(true);
    try {
      const updated = await api.reorderCollectionItems(detail.id, orderedIds);
      queryCache.setQueryData(detailKey, updated);
      onNotify('已更新作品顺序');
    } catch (err) {
      onNotify(err instanceof Error ? err.message : '无法调整作品顺序。');
    } finally {
      setBusy(false);
    }
  }

  async function handleRemoveEntry(itemId: number) {
    if (!detail || !detailKey || busy) return;
    setBusy(true);
    try {
      const updated = await api.removeCollectionItem(detail.id, itemId);
      queryCache.setQueryData(detailKey, updated);
      queryCache.invalidate(['collections', 'list']);
      onNotify('已从片单移除');
    } catch (err) {
      onNotify(err instanceof Error ? err.message : '无法移除作品。');
    } finally {
      setBusy(false);
    }
  }

  async function handleDeleteCollection() {
    if (!detail || busy) return;
    setBusy(true);
    try {
      await api.deleteCollection(detail.id);
      queryCache.invalidate('collections');
      onNotify(`已删除「${detail.title}」`);
      onBackToList();
    } catch (err) {
      onNotify(err instanceof Error ? err.message : '无法删除片单。');
    } finally {
      setBusy(false);
    }
  }

  // --- Detail View (#/collections/:id) ---
  if (collectionId) {
    if (loading && !detail) {
      return (
        <div
          className="page page--collections catalog-handoff catalog-handoff--collections"
          aria-busy="true"
          aria-label="正在加载片单"
        >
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
            {error || '未找到此片单。'}
          </p>
          <div className="page-state__actions">
            <button
              type="button"
              className="btn btn--primary"
              onClick={() => void detailQuery.refetch()}
            >
              重试
            </button>
            <button type="button" className="btn btn--ghost" onClick={onBackToList}>
              <Icon name="back" size={16} />
              <span>收藏 · 片单</span>
            </button>
          </div>
        </section>
      );
    }

    const canManage = isAdmin || detail.owner_user_id === currentUserId;
    const canEdit = Boolean(detail.can_edit ?? canManage);
    const entries = detail.entries ?? [];
    const coverPosters = entries
      .map((entry) => entry.item?.poster_url || entry.item?.backdrop_url || '')
      .filter(Boolean)
      .slice(0, 4)
      .map((raw) => api.resolveMediaUrl(raw));
    const backdropSrc =
      coverPosters[0] || (detail.poster_url ? api.resolveMediaUrl(detail.poster_url) : '');

    return (
      <div className="page page--collections catalog-handoff catalog-handoff--collections collection-detail">
        {backdropSrc && (
          <div className="collection-detail__backdrop" aria-hidden="true">
            <div
              className="collection-detail__backdrop-img"
              style={{ backgroundImage: `url(${backdropSrc})` }}
            />
            <div className="collection-detail__backdrop-veil" />
          </div>
        )}

        <div className="collection-detail__inner">
          <div className="detail-nav">
            <button type="button" className="collection-back-pill" onClick={onBackToList}>
              <Icon name="back" size={16} />
              <span>收藏 · 片单</span>
            </button>
          </div>

          <header className="collection-hero">
            <div
              className={`collection-hero__cover ${coverPosters.length === 1 ? 'is-single' : ''} ${coverPosters.length === 2 ? 'is-two' : ''} ${coverPosters.length === 3 ? 'is-three' : ''} ${coverPosters.length === 0 ? 'is-empty' : ''}`}
              aria-hidden="true"
            >
              {coverPosters.length > 0 ? (
                coverPosters.map((src, i) => (
                  <img key={i} src={src} alt="" loading="lazy" decoding="async" />
                ))
              ) : (
                <span className="collection-hero__cover-fallback">
                  <Icon name="collections" size={34} strokeWidth={1.6} />
                </span>
              )}
            </div>

            <div className="collection-hero__copy">
              <div className="collection-hero__kicker">
                <span>{formatCollectionKind(detail.kind)}</span>
                <span>{formatVisibility(detail.visibility)}</span>
                <span>{detail.item_count} 项作品</span>
              </div>
              <h1>{detail.title}</h1>
              {detail.overview && <p className="collection-hero__overview">{detail.overview}</p>}

              <div className="collection-hero__actions">
                {(detail.items?.length ?? 0) > 0 && (
                  <button
                    type="button"
                    className="collection-action-btn is-primary"
                    onClick={() => onPlayItem(detail.items[0], false)}
                  >
                    <Icon name="play" size={17} />
                    <span>播放首项</span>
                  </button>
                )}
                {canEdit && (
                  <button
                    type="button"
                    className="collection-action-btn is-ghost"
                    disabled={busy}
                    onClick={() => (showEditForm ? setShowEditForm(false) : openEditForm())}
                  >
                    <Icon name={showEditForm ? 'close' : 'edit'} size={16} />
                    <span>{showEditForm ? '取消编辑' : '编辑'}</span>
                  </button>
                )}
                {canEdit && canManage && (
                  <button
                    type="button"
                    className="collection-action-btn is-ghost is-danger"
                    disabled={busy}
                    onClick={handleDeleteCollection}
                  >
                    <Icon name="trash" size={16} />
                    <span>删除</span>
                  </button>
                )}
              </div>
            </div>
          </header>

          {showEditForm && canEdit && (
            <form
              className="collection-create-form collection-edit-form"
              onSubmit={handleEditSubmit}
              onKeyDown={(e) => {
                if (e.key === 'Escape') {
                  e.stopPropagation();
                  setShowEditForm(false);
                }
              }}
            >
              <div
                className={`collection-create-form__row ${canManage ? 'collection-edit-form__row--2' : 'collection-edit-form__row--1'}`}
              >
                <label className="collection-field">
                  <span>名称</span>
                  <input
                    type="text"
                    required
                    autoFocus
                    value={editTitle}
                    onChange={(e) => setEditTitle(e.target.value)}
                  />
                </label>

                {canManage && (
                  <label className="collection-field">
                    <span>可见范围</span>
                    <select
                      value={editVisibility}
                      onChange={(e) => setEditVisibility(e.target.value as CollectionVisibility)}
                    >
                      <option value="private">私有</option>
                      <option value="shared">共享</option>
                      <option value="public">公开</option>
                    </select>
                  </label>
                )}
              </div>

              <label className="collection-field">
                <span>简介（选填）</span>
                <input
                  type="text"
                  placeholder="为片单写一段简介"
                  value={editOverview}
                  onChange={(e) => setEditOverview(e.target.value)}
                />
              </label>

              <div className="collection-create-form__actions">
                <button
                  type="button"
                  className="btn btn--ghost"
                  onClick={() => setShowEditForm(false)}
                >
                  取消
                </button>
                <button type="submit" className="btn btn--primary" disabled={busy || !editTitle.trim()}>
                  {busy ? '保存中…' : '保存更改'}
                </button>
              </div>
            </form>
          )}

          {entries.length === 0 ? (
            <section className="es es-catalog" role="status">
              <span className="es-icon">
                <Icon name="collections" size={30} />
              </span>
              <h2>{formatCollectionKind(detail.kind)}里还没有作品</h2>
            </section>
          ) : (
            <div className="collection-entry-list">
              {entries.map((entry, idx) => {
                const item = entry.item;
                const isPlayable =
                  item &&
                  (item.kind === 'movie' ||
                    item.kind === 'episode' ||
                    item.kind === 'track' ||
                    item.kind === 'other');
                const artwork = item?.poster_url || item?.backdrop_url;
                const thumbnail = artwork ? (
                  <img src={api.resolveMediaUrl(artwork)} alt="" loading="lazy" decoding="async" />
                ) : (
                  <span aria-hidden="true">{(item?.title ?? '#').slice(0, 2).toUpperCase()}</span>
                );
                const metaParts = [
                  item ? chineseKindLabels[item.kind] : '',
                  item?.release_year ? String(item.release_year) : '',
                  item?.duration_ms ? formatDurationZh(item.duration_ms) : '',
                ].filter(Boolean);

                return (
                  <div
                    key={`${entry.item_id}-${entry.position}`}
                    className={`collection-entry-row ${canEdit ? 'is-editable' : ''} ${dragIndex === idx ? 'is-dragging' : ''} ${dropIndex === idx && dragIndex !== null && dragIndex !== idx ? 'is-drop-target' : ''}`}
                    draggable={canEdit && !busy}
                    onDragStart={(e) => {
                      if (!canEdit) return;
                      setDragIndex(idx);
                      e.dataTransfer.effectAllowed = 'move';
                      e.dataTransfer.setData('text/plain', String(idx));
                    }}
                    onDragOver={(e) => {
                      if (!canEdit || dragIndex === null) return;
                      e.preventDefault();
                      e.dataTransfer.dropEffect = 'move';
                      if (dropIndex !== idx) setDropIndex(idx);
                    }}
                    onDragLeave={() => {
                      if (dropIndex === idx) setDropIndex(null);
                    }}
                    onDrop={(e) => {
                      if (!canEdit || dragIndex === null) return;
                      e.preventDefault();
                      const from = dragIndex;
                      setDragIndex(null);
                      setDropIndex(null);
                      void reorderEntries(from, idx);
                    }}
                    onDragEnd={() => {
                      setDragIndex(null);
                      setDropIndex(null);
                    }}
                  >
                    {canEdit && (
                      <span className="collection-entry-row__grip" aria-hidden="true" title="拖动排序">
                        <Icon name="grip" size={16} />
                      </span>
                    )}

                    <span className="collection-entry-row__pos">
                      {String(idx + 1).padStart(2, '0')}
                    </span>

                    <button
                      type="button"
                      className="collection-entry-row__thumb"
                      disabled={!item}
                      aria-label={item ? `查看 ${item.title} 详情` : undefined}
                      onClick={() => item && onOpenItem(item)}
                    >
                      {thumbnail}
                    </button>

                    <button
                      type="button"
                      className="collection-entry-row__main"
                      disabled={!item}
                      onClick={() => item && onOpenItem(item)}
                    >
                      <strong>{item ? item.title : `作品 #${entry.item_id}`}</strong>
                      {metaParts.length > 0 && <small>{metaParts.join(' · ')}</small>}
                    </button>

                    <div className="collection-entry-row__controls">
                      {isPlayable && item && (
                        <button
                          type="button"
                          className="collection-row-tool is-play"
                          aria-label={`播放 ${item.title}`}
                          title="播放"
                          onClick={() => onPlayItem(item, false)}
                        >
                          <Icon name="play" size={14} />
                        </button>
                      )}
                      {canEdit && (
                        <>
                          <button
                            type="button"
                            className="collection-row-tool"
                            aria-label="上移"
                            title="上移"
                            disabled={busy || idx === 0}
                            onClick={() => void reorderEntries(idx, idx - 1)}
                          >
                            <Icon name="chevronUp" size={16} />
                          </button>
                          <button
                            type="button"
                            className="collection-row-tool"
                            aria-label="下移"
                            title="下移"
                            disabled={busy || idx === entries.length - 1}
                            onClick={() => void reorderEntries(idx, idx + 1)}
                          >
                            <Icon name="chevronDown" size={16} />
                          </button>
                          <button
                            type="button"
                            className="collection-row-tool"
                            aria-label="从片单移除"
                            title="从片单移除"
                            disabled={busy}
                            onClick={() => void handleRemoveEntry(entry.item_id)}
                          >
                            <Icon name="close" size={15} />
                          </button>
                        </>
                      )}
                    </div>
                  </div>
                );
              })}
            </div>
          )}
        </div>
      </div>
    );
  }

  // --- List View (#/collections) ---
  return (
    <div className="page page--collections catalog-handoff catalog-handoff--collections">
      <header className="catalog-handoff__heading">
        <div>
          <h1>片单与合集</h1>
        </div>
        <button
          type="button"
          className="btn btn--primary"
          onClick={() => setShowCreateForm((v) => !v)}
        >
          <Icon name={showCreateForm ? 'close' : 'plus'} size={16} />
          <span>{showCreateForm ? '取消' : '新建片单'}</span>
        </button>
      </header>

      {showCreateForm && (
        <form
          className="collection-create-form"
          onSubmit={handleCreateSubmit}
          onKeyDown={(e) => {
            if (e.key === 'Escape') {
              e.stopPropagation();
              setShowCreateForm(false);
            }
          }}
        >
          <div className="collection-create-form__row">
            <label className="collection-field">
              <span>名称</span>
              <input
                type="text"
                required
                autoFocus
                placeholder="例如：周末科幻片单"
                value={newTitle}
                onChange={(e) => setNewTitle(e.target.value)}
              />
            </label>

            <label className="collection-field">
              <span>类型</span>
              <select
                value={newKind}
                onChange={(e) => setNewKind(e.target.value as CollectionKind)}
              >
                <option value="playlist">片单</option>
                <option value="boxset">合集</option>
              </select>
            </label>

            <label className="collection-field">
              <span>可见范围</span>
              <select
                value={newVisibility}
                onChange={(e) => setNewVisibility(e.target.value as CollectionVisibility)}
              >
                <option value="private">私有</option>
                <option value="shared">共享</option>
                <option value="public">公开</option>
              </select>
            </label>
          </div>

          <label className="collection-field">
            <span>简介（选填）</span>
            <input
              type="text"
              placeholder="为片单写一段简介"
              value={newOverview}
              onChange={(e) => setNewOverview(e.target.value)}
            />
          </label>

          <div className="collection-create-form__actions">
            <button type="submit" className="btn btn--primary" disabled={busy || !newTitle.trim()}>
              创建
            </button>
          </div>
        </form>
      )}

      <div className="catalog-handoff__segments" role="group" aria-label="片单类型">
        {(['all', 'playlist', 'boxset'] as KindFilter[]).map((tab) => (
          <button
            key={tab}
            type="button"
            aria-pressed={kindFilter === tab}
            onClick={() => setKindFilter(tab)}
          >
            {tab === 'all' ? '全部' : tab === 'playlist' ? '片单' : '合集'}
          </button>
        ))}
      </div>

      {loading && collections.length === 0 ? (
        <div className="collections-grid" aria-busy="true" aria-label="正在加载片单与合集">
          {Array.from({ length: 6 }, (_, i) => (
            <div key={i} className="collection-card">
              <div className="skeleton-block skeleton-art--poster" />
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
            onClick={() => void listQuery.refetch()}
          >
            重试
          </button>
        </section>
      ) : collections.length === 0 ? (
        <section className="es es-catalog" role="status">
          <span className="es-icon">
            <Icon name="collections" size={30} />
          </span>
          <h2>
            {kindFilter === 'all' ? '还没有片单或合集' : `还没有${formatCollectionKind(kindFilter)}`}
          </h2>
          {!showCreateForm && (
            <div className="es-actions">
              <button type="button" className="es-primary" onClick={() => setShowCreateForm(true)}>
                新建片单
              </button>
            </div>
          )}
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
                    <img src={posterSrc} alt="" loading="lazy" decoding="async" />
                  ) : (
                    <div className="media-card__placeholder" aria-hidden="true">
                      <span className="media-card__fallback-title">{col.title}</span>
                    </div>
                  )}
                </div>
                <div className="collection-card__meta">
                  <strong>{col.title}</strong>
                  <div className="collection-card__sub">
                    <span>{formatCollectionKind(col.kind)}</span>
                    <span>{formatVisibility(col.visibility)}</span>
                    <span>{col.item_count} 项作品</span>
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
