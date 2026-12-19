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
  return kind === 'boxset' ? '合集' : '播放列表';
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

  useEffect(() => {
    if (!showCreateForm) return;
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === 'Escape') {
        e.stopPropagation();
        setShowCreateForm(false);
      }
    };
    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  }, [showCreateForm]);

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
      onNotify(`已创建${formatCollectionKind(created.kind)}「${created.title}」。`);
      onOpenCollection(created.id);
    } catch (err) {
      onNotify(err instanceof Error ? err.message : '无法创建列表。');
    } finally {
      setBusy(false);
    }
  }

  async function handleMoveEntry(index: number, delta: -1 | 1) {
    if (!detail || !detailKey || busy) return;
    const target = index + delta;
    if (target < 0 || target >= detail.entries.length) return;
    const orderedIds = detail.entries.map((e) => e.item_id);
    const [moved] = orderedIds.splice(index, 1);
    orderedIds.splice(target, 0, moved);
    setBusy(true);
    try {
      const updated = await api.reorderCollectionItems(detail.id, orderedIds);
      queryCache.setQueryData(detailKey, updated);
      onNotify('已更新作品顺序。');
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
      onNotify('已从列表移除。');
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
      onNotify(`已删除「${detail.title}」。`);
      onBackToList();
    } catch (err) {
      onNotify(err instanceof Error ? err.message : '无法删除列表。');
    } finally {
      setBusy(false);
    }
  }

  // --- Detail View (#/collections/:id) ---
  if (collectionId) {
    if (loading && !detail) {
      return (
        <div className="page page--collections catalog-handoff catalog-handoff--collections" aria-busy="true" aria-label="正在加载列表">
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
            {error || '未找到此列表。'}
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
              <span>全部列表</span>
            </button>
          </div>
        </section>
      );
    }

    const canManage = isAdmin || detail.owner_user_id === currentUserId;
    const canEdit = detail.can_edit ?? canManage;

    return (
      <div className="page page--collections catalog-handoff catalog-handoff--collections">
        <div className="detail-nav">
          <button type="button" className="btn btn--ghost" onClick={onBackToList}>
            <Icon name="back" size={16} />
            <span>合集与播放列表</span>
          </button>
        </div>

        <header className="collection-header catalog-handoff__heading">
          <div className="collection-header__copy">
            <div className="detail-kicker">
              <span>{formatCollectionKind(detail.kind)}</span>
              <span>{formatVisibility(detail.visibility)}</span>
              <span>
                {detail.item_count} 项作品
              </span>
            </div>
            <h1>{detail.title}</h1>
            {detail.overview && <p className="detail-overview">{detail.overview}</p>}
          </div>

          <div className="collection-header__actions">
            {(detail.items?.length ?? 0) > 0 && (
              <button
                type="button"
                className="btn btn--primary"
                onClick={() => onPlayItem(detail.items[0], false)}
              >
                <Icon name="play" size={16} />
                <span>播放首项</span>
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
                <span>删除</span>
              </button>
            )}
          </div>
        </header>

        {(detail.entries?.length ?? 0) === 0 ? (
          <section className="es es-catalog" role="status">
            <span className="es-icon"><Icon name="collections" size={30} /></span>
            <h2>{formatCollectionKind(detail.kind)}里还没有作品</h2>
          </section>
        ) : (
          <div className="collection-entry-list">
            {(detail.entries ?? []).map((entry, idx) => {
              const item = entry.item;
              const isPlayable =
                item &&
                (item.kind === 'movie' ||
                  item.kind === 'episode' ||
                  item.kind === 'track' ||
                  item.kind === 'other');
              const artwork = item?.poster_url || item?.backdrop_url;
              const thumbnail = artwork ? <img src={api.resolveMediaUrl(artwork)} alt="" loading="lazy" decoding="async" />
                : <span aria-hidden="true">{(item?.title ?? '#').slice(0, 2).toUpperCase()}</span>;
              return (
                <div key={`${entry.item_id}-${entry.position}`} className="collection-entry-row">
                  <span className="collection-entry-row__pos">#{idx + 1}</span>

                  {isPlayable && item ? (
                    <button
                      type="button"
                      className="collection-entry-row__thumb"
                      aria-label={`播放 ${item.title}`}
                      onClick={() => onPlayItem(item, false)}
                    >
                      {thumbnail}
                      <span className="catalog-handoff__entry-play"><Icon name="play" size={14} /></span>
                    </button>
                  ) : <div className="collection-entry-row__thumb">{thumbnail}</div>}

                  <button
                    type="button"
                    className="episode-row__main"
                    disabled={!item}
                    onClick={() => item && onOpenItem(item)}
                  >
                    <span className="episode-row__top">
                      <strong>{item ? item.title : `作品 #${entry.item_id}`}</strong>
                    </span>
                    <span className="episode-row__bottom">
                      {item && <span>{chineseKindLabels[item.kind]}</span>}
                      {item?.release_year ? <span>{item.release_year}</span> : null}
                      {item?.duration_ms ? <span>{formatDurationZh(item.duration_ms)}</span> : null}
                    </span>
                  </button>

                  {canEdit && (
                    <div className="collection-entry-row__controls">
                      <button
                        type="button"
                        className="btn btn--ghost btn--icon"
                        aria-label="上移"
                        title="上移"
                        disabled={busy || idx === 0}
                        onClick={() => handleMoveEntry(idx, -1)}
                      >
                        <Icon name="arrowUp" size={15} />
                      </button>
                      <button
                        type="button"
                        className="btn btn--ghost btn--icon"
                        aria-label="下移"
                        title="下移"
                        disabled={busy || idx === detail.entries.length - 1}
                        onClick={() => handleMoveEntry(idx, 1)}
                      >
                        <Icon name="arrowDown" size={15} />
                      </button>
                      <button
                        type="button"
                        className="btn btn--ghost btn--icon"
                        aria-label="从列表移除"
                        title="从列表移除"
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
    <div className="page page--collections catalog-handoff catalog-handoff--collections">
      <header className="catalog-handoff__heading">
        <div>
          <h1>合集与播放列表</h1>
        </div>
        <button
          type="button"
          className="btn btn--primary"
          onClick={() => setShowCreateForm((v) => !v)}
        >
          <Icon name={showCreateForm ? 'close' : 'plus'} size={16} />
          <span>{showCreateForm ? '取消' : '新建列表'}</span>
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
                <option value="playlist">播放列表</option>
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
              placeholder="为列表写一段简介"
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

      <div className="catalog-handoff__segments" role="group" aria-label="列表类型">
        {(['all', 'playlist', 'boxset'] as KindFilter[]).map((tab) => (
          <button
            key={tab}
            type="button"
            aria-pressed={kindFilter === tab}
            onClick={() => setKindFilter(tab)}
          >
            {tab === 'all' ? '全部' : tab === 'playlist' ? '播放列表' : '合集'}
          </button>
        ))}
      </div>

      {loading && collections.length === 0 ? (
        <div className="collections-grid" aria-busy="true" aria-label="正在加载合集与播放列表">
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
          <span className="es-icon"><Icon name="collections" size={30} /></span>
          <h2>{kindFilter === 'all' ? '还没有合集或播放列表' : `还没有${formatCollectionKind(kindFilter)}`}</h2>
          {!showCreateForm && (
            <div className="es-actions">
              <button type="button" className="es-primary" onClick={() => setShowCreateForm(true)}>
                新建列表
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
                    <span>
                      {col.item_count} 项作品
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
