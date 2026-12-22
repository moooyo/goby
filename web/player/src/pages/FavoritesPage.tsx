import { useEffect, useState, type FormEvent } from 'react';
import { useQuery, useQueryCache } from '@goby/shared/queryCache';
import { EmptyState } from '../components/EmptyState';
import { Icon } from '../components/Icons';
import { MediaCard } from '../components/MediaCard';
import { PosterPreviewProvider } from '../components/PosterPreview';
import {
  api,
  type CollectionKind,
  type CollectionVisibility,
  type ItemSummary,
} from '../lib/api.ts';
import {
  GENRE_OFFSET_LIMIT,
  GENRE_PAGE_SIZE,
  parseVideoBrowseQuery,
  serializeVideoBrowseQuery,
  type VideoBrowseKind,
} from '../lib/routeQuery.ts';
import '../styles/catalog-handoff.css';
import './favorites-handoff.css';

const categories: readonly { kind: VideoBrowseKind | undefined; label: string }[] = [
  { kind: undefined, label: '全部' },
  { kind: 'movie', label: '电影' },
  { kind: 'series', label: '剧集' },
];

function isListsSegment(routeQuery?: string): boolean {
  if (!routeQuery) return false;
  const raw = routeQuery.startsWith('?') ? routeQuery.slice(1) : routeQuery;
  return new URLSearchParams(raw).get('tab') === 'lists';
}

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

interface FavoritesPageProps {
  routeQuery?: string;
  onNavigateQuery: (query: string) => void;
  onOpenCollection?: (collectionId: number) => void;
  onOpenItem: (item: ItemSummary) => void;
  onPlayItem: (item: ItemSummary) => void;
  onNotify?: (message: string) => void;
}

export function FavoritesPage({
  routeQuery,
  onNavigateQuery,
  onOpenCollection,
  onOpenItem,
  onPlayItem,
  onNotify,
}: FavoritesPageProps) {
  const queryCache = useQueryCache();
  const isLists = isListsSegment(routeQuery);
  const { kind } = isLists ? { kind: undefined } : parseVideoBrowseQuery(routeQuery, false)!;
  const [extraState, setExtraState] = useState<{
    kindKey: string;
    items: ItemSummary[];
    loading: boolean;
    error: boolean;
  }>({ kindKey: kind ?? 'all', items: [], loading: false, error: false });

  // Create collection form state (reuses CollectionsPage creation flow).
  const [showCreateForm, setShowCreateForm] = useState(false);
  const [newTitle, setNewTitle] = useState('');
  const [newKind, setNewKind] = useState<CollectionKind>('playlist');
  const [newVisibility, setNewVisibility] = useState<CollectionVisibility>('private');
  const [newOverview, setNewOverview] = useState('');
  const [creating, setCreating] = useState(false);

  const kindKey = kind ?? 'all';
  const query = useQuery(
    ['library', 'favorites', kindKey],
    (signal) =>
      api.v1('browseCatalog', {
        query: { favorite: true, kind, offset: 0, limit: GENRE_PAGE_SIZE },
        options: { signal },
      }),
    { staleTimeMs: 0 },
  );

  const collectionsQuery = useQuery(
    ['collections', 'list', 'all'] as const,
    (signal) => api.listCollections({ limit: 100 }, signal),
    { staleTimeMs: 30_000 },
  );

  const collections = collectionsQuery.data?.collections ?? [];
  const collectionsCount = collectionsQuery.data ? collections.length : undefined;

  // Lazily hydrate up to 4 poster URLs per multi-item collection (capped at 4 concurrent requests).
  const [collectionCovers, setCollectionCovers] = useState<Record<number, string[]>>({});
  const multiItemIdsKey = isLists
    ? collections
        .filter((col) => col.item_count >= 2)
        .map((col) => `${col.id}:${col.item_count}`)
        .join(',')
    : '';

  useEffect(() => {
    if (!isLists || !multiItemIdsKey) return;
    const targets = collections.filter((col) => col.item_count >= 2);
    if (!targets.length) return;
    const controller = new AbortController();
    let cursor = 0;

    async function worker() {
      while (!controller.signal.aborted) {
        const idx = cursor++;
        if (idx >= targets.length) break;
        const col = targets[idx]!;
        try {
          const detail = await api.getCollection(col.id, controller.signal);
          if (controller.signal.aborted) return;
          const urls = (detail.entries ?? [])
            .map((entry) => entry.item?.poster_url || entry.item?.backdrop_url || '')
            .filter(Boolean)
            .slice(0, 4)
            .map((raw) => api.resolveMediaUrl(raw));
          if (urls.length > 0) {
            setCollectionCovers((prev) => ({ ...prev, [col.id]: urls }));
          }
        } catch {
          // Ignore individual cover fetch failures; single poster_url fallback stays visible.
        }
      }
    }

    const concurrency = Math.min(4, targets.length);
    void Promise.all(Array.from({ length: concurrency }, () => worker()));
    return () => controller.abort();
  }, [isLists, multiItemIdsKey]);

  const data = query.data;
  const movieCount = data?.kind_counts
    ? data.kind_counts.movie
    : kind === 'movie'
      ? data?.total
      : undefined;
  const seriesCount = data?.kind_counts
    ? data.kind_counts.series
    : kind === 'series'
      ? data?.total
      : undefined;
  const allCount = data?.kind_counts
    ? data.kind_counts.movie + data.kind_counts.series
    : !kind
      ? data?.total
      : undefined;

  // Fall back to "全部" if the route selects a zero-count video segment while favorites exist.
  useEffect(() => {
    if (isLists || !kind || allCount === undefined || allCount === 0) return;
    const selectedCount = kind === 'movie' ? movieCount : seriesCount;
    if (selectedCount === 0) {
      onNavigateQuery(serializeVideoBrowseQuery({ kind: undefined, page: 1 }, false));
    }
  }, [isLists, kind, allCount, movieCount, seriesCount, onNavigateQuery]);

  useEffect(() => {
    if (!showCreateForm) return;
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key === 'Escape') {
        event.stopPropagation();
        setShowCreateForm(false);
      }
    };
    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  }, [showCreateForm]);

  const extraItems = extraState.kindKey === kindKey ? extraState.items : [];
  const loadingMore = extraState.kindKey === kindKey && extraState.loading;
  const loadMoreError = extraState.kindKey === kindKey && extraState.error;

  const firstItems = data?.items ?? [];
  const seenIds = new Set(firstItems.map((item) => item.id));
  const items = [
    ...firstItems,
    ...extraItems.filter((item) => {
      if (seenIds.has(item.id)) return false;
      seenIds.add(item.id);
      return true;
    }),
  ];

  const total = data?.total ?? 0;
  const hasMore = Boolean(data && items.length < total && items.length < GENRE_OFFSET_LIMIT);

  async function handleLoadMore() {
    if (loadingMore || !hasMore) return;
    const nextOffset = items.length;
    setExtraState({ kindKey, items: extraItems, loading: true, error: false });
    try {
      const next = await api.v1('browseCatalog', {
        query: { favorite: true, kind, offset: nextOffset, limit: GENRE_PAGE_SIZE },
      });
      setExtraState((prev) => {
        if (prev.kindKey !== kindKey) return prev;
        return {
          kindKey,
          items: [...prev.items, ...next.items],
          loading: false,
          error: false,
        };
      });
    } catch {
      setExtraState((prev) =>
        prev.kindKey === kindKey ? { ...prev, loading: false, error: true } : prev,
      );
    }
  }

  async function handleCreateList(event: FormEvent) {
    event.preventDefault();
    const title = newTitle.trim();
    if (!title || creating) return;
    setCreating(true);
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
      onNotify?.(`已创建${formatCollectionKind(created.kind)}「${created.title}」`);
      onOpenCollection?.(created.id);
    } catch (err) {
      onNotify?.(err instanceof Error ? err.message : '无法创建片单。');
    } finally {
      setCreating(false);
    }
  }

  const goTo = (category: VideoBrowseKind | undefined) => {
    setShowCreateForm(false);
    setExtraState({ kindKey: category ?? 'all', items: [], loading: false, error: false });
    onNavigateQuery(serializeVideoBrowseQuery({ kind: category, page: 1 }, false));
  };

  const goToLists = () => {
    setShowCreateForm(false);
    onNavigateQuery('tab=lists');
  };

  const countFor = (categoryKind: VideoBrowseKind | undefined): number | undefined => {
    if (categoryKind === 'movie') return movieCount;
    if (categoryKind === 'series') return seriesCount;
    return allCount;
  };

  const showSegments =
    isLists ||
    (allCount !== undefined && allCount > 0) ||
    (collectionsCount !== undefined && collectionsCount > 0);

  return (
    <section className="page page--favorites catalog-handoff favorite-catalog">
      <div className="cat-bg cat-bg--ambient" aria-hidden="true" />
      <header className="catalog-favorites-heading">
        <h1>收藏</h1>
        {showSegments && (
          <div className="favorite-segments" role="group" aria-label="收藏类型">
            {categories.map((category) => {
              const count = countFor(category.kind);
              const isZero = count === 0;
              return (
                <button
                  key={category.label}
                  type="button"
                  disabled={isZero}
                  aria-pressed={!isLists && kind === category.kind}
                  onClick={() => goTo(category.kind)}
                >
                  {category.label}
                  {count !== undefined && (
                    <>
                      {' '}
                      <span>{count.toLocaleString('zh-CN')}</span>
                    </>
                  )}
                </button>
              );
            })}
            <button
              type="button"
              aria-pressed={isLists}
              onClick={goToLists}
            >
              片单
              {collectionsCount !== undefined && (
                <>
                  {' '}
                  <span>{collectionsCount.toLocaleString('zh-CN')}</span>
                </>
              )}
            </button>
          </div>
        )}
      </header>

      {isLists ? (
        <>
          {showCreateForm && (
            <form
              className="collection-create-form"
              onSubmit={handleCreateList}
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
                <button
                  type="button"
                  className="btn btn--ghost"
                  onClick={() => setShowCreateForm(false)}
                >
                  取消
                </button>
                <button type="submit" className="btn btn--primary" disabled={creating || !newTitle.trim()}>
                  {creating ? '创建中…' : '创建'}
                </button>
              </div>
            </form>
          )}

          {collectionsQuery.error ? (
            <div className="catalog-error" role="alert">
              <p>暂时无法加载片单。</p>
              <button type="button" onClick={() => void collectionsQuery.refetch()}>
                重新加载
              </button>
            </div>
          ) : collectionsQuery.isLoading ? (
            <div className="catalog-skeleton-grid favorite-grid" aria-busy="true" aria-label="正在加载片单">
              {Array.from({ length: 6 }, (_, index) => (
                <div className="catalog-skeleton" key={index}>
                  <div className="skeleton-art--poster" />
                  <span />
                  <span />
                </div>
              ))}
            </div>
          ) : (
            <div className="favorite-list-grid" aria-label="片单">
              {collections.map((col) => {
                const fallbackPoster = col.poster_url ? api.resolveMediaUrl(col.poster_url) : '';
                const posters =
                  collectionCovers[col.id] && collectionCovers[col.id]!.length > 0
                    ? collectionCovers[col.id]!
                    : fallbackPoster
                      ? [fallbackPoster]
                      : [];
                const coverClass =
                  posters.length === 0
                    ? 'is-empty'
                    : posters.length === 1
                      ? 'is-single'
                      : posters.length === 2
                        ? 'is-collage is-two'
                        : posters.length === 3
                          ? 'is-collage is-three'
                          : 'is-collage';
                return (
                  <button
                    key={col.id}
                    type="button"
                    className="favorite-list-card"
                    onClick={() => onOpenCollection?.(col.id)}
                  >
                    <span className={`favorite-list-art ${coverClass}`}>
                      {posters.length > 0 ? (
                        posters.map((src, i) => (
                          <img key={i} src={src} alt="" loading="lazy" decoding="async" />
                        ))
                      ) : (
                        <span className="favorite-list-fallback" aria-hidden="true">
                          <Icon name="collections" size={28} strokeWidth={1.6} />
                        </span>
                      )}
                      <b>{col.item_count} 部</b>
                    </span>
                    <strong>{col.title}</strong>
                    <small>
                      {formatCollectionKind(col.kind)} · {formatVisibility(col.visibility)}
                    </small>
                  </button>
                );
              })}
              <button
                type="button"
                className="favorite-list-card favorite-list-new"
                onClick={() => setShowCreateForm((v) => !v)}
              >
                <span className="favorite-list-art">
                  <span className="favorite-list-new__plus" aria-hidden="true">
                    <Icon name={showCreateForm ? 'close' : 'plus'} size={20} />
                  </span>
                  <span>{showCreateForm ? '收起表单' : '新建片单'}</span>
                </span>
              </button>
            </div>
          )}
        </>
      ) : query.error ? (
        <div className="catalog-error" role="alert">
          <p>暂时无法加载收藏。</p>
          <button type="button" onClick={() => void query.refetch()}>
            重新加载
          </button>
        </div>
      ) : query.isLoading ? (
        <div className="catalog-skeleton-grid favorite-grid" aria-busy="true" aria-label="正在加载收藏">
          {Array.from({ length: 12 }, (_, index) => (
            <div className="catalog-skeleton" key={index}>
              <div className="skeleton-art--poster" />
              <span />
              <span />
            </div>
          ))}
        </div>
      ) : items.length > 0 ? (
        <>
          <PosterPreviewProvider key={routeQuery ?? ''}>
            <div className="media-grid catalog-handoff__posters favorite-grid">
              {items.map((item) => (
                <MediaCard
                  key={item.id}
                  item={item}
                  language="zh-CN"
                  surface="favorites"
                  onSelect={onOpenItem}
                  onQuickPlay={onPlayItem}
                />
              ))}
            </div>
          </PosterPreviewProvider>
          {loadMoreError && (
            <div className="catalog-error" role="alert">
              <p>加载更多收藏失败。</p>
              <button type="button" onClick={() => void handleLoadMore()}>
                重新加载
              </button>
            </div>
          )}
          {hasMore && !loadMoreError && (
            <div className="catalog-more">
              <button type="button" disabled={loadingMore} onClick={() => void handleLoadMore()}>
                {loadingMore ? '正在加载…' : '加载更多'}
              </button>
              <span>
                已显示 {items.length.toLocaleString('zh-CN')} / {total.toLocaleString('zh-CN')}
              </span>
            </div>
          )}
        </>
      ) : (
        <EmptyState variant="catalog" icon="heart" title="还没有收藏" />
      )}
    </section>
  );
}
