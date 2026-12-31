import { useEffect, useRef, useState } from 'react';
import { useQuery, useQueryCache } from '@goby/shared/queryCache';
import { CollectionCreateForm } from '../components/CollectionCreateForm';
import { EmptyState } from '../components/EmptyState';
import { Icon } from '../components/Icons';
import { MediaCard } from '../components/MediaCard';
import { PosterPreviewProvider } from '../components/PosterPreview';
import { api, safeResolveMediaUrl, type CollectionDetail, type ItemSummary } from '../lib/api.ts';
import {
  extractCollectionCoverPosters,
  formatCollectionKind,
  formatCollectionVisibility,
  getCollectionCoverClass,
  runWithConcurrency,
} from '../lib/collections.ts';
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

  const [showCreateForm, setShowCreateForm] = useState(false);

  const kindKey = kind ?? 'all';
  const query = useQuery(
    ['library', 'favorites', kindKey],
    (signal) =>
      api.v1('browseCatalog', {
        query: { favorite: true, kind, offset: 0, limit: GENRE_PAGE_SIZE },
        options: { signal },
      }),
    { staleTimeMs: 0, keepPreviousData: true },
  );

  const collectionsQuery = useQuery(
    ['collections', 'list', 'all'] as const,
    (signal) => api.listCollections({ limit: 100 }, signal),
    { staleTimeMs: 30_000 },
  );

  const collections = collectionsQuery.data?.collections ?? [];
  const collectionsCount = collectionsQuery.data ? collections.length : undefined;

  // Lazily hydrate up to 4 poster URLs per multi-item collection via QueryCache (max 4 concurrent).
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

    // Synchronously seed from QueryCache so returning to this tab doesn't re-flash.
    const cachedBatch: Record<number, string[]> = {};
    for (const col of targets) {
      const cached = queryCache.getQueryData<CollectionDetail>(['collections', 'detail', col.id]);
      if (cached) {
        const urls = extractCollectionCoverPosters(cached);
        if (urls.length > 0) cachedBatch[col.id] = urls;
      }
    }
    if (Object.keys(cachedBatch).length > 0) {
      setCollectionCovers((prev) => ({ ...prev, ...cachedBatch }));
    }

    const fetchedBatch: Record<number, string[]> = {};
    void runWithConcurrency(targets, 4, controller.signal, async (col, sig) => {
      try {
        const detail = await queryCache.fetch(
          ['collections', 'detail', col.id] as const,
          (fetchSignal) => api.getCollection(col.id, fetchSignal),
          { staleTimeMs: 30_000 },
        );
        if (sig.aborted) return;
        const urls = extractCollectionCoverPosters(detail);
        if (urls.length > 0) fetchedBatch[col.id] = urls;
      } catch {
        // Ignore individual cover fetch failures; single poster_url fallback stays visible.
      }
    }).then(() => {
      if (!controller.signal.aborted && Object.keys(fetchedBatch).length > 0) {
        setCollectionCovers((prev) => ({ ...prev, ...fetchedBatch }));
      }
    });

    return () => controller.abort();
  }, [isLists, multiItemIdsKey, queryCache]);

  const data = query.data;
  const isStaleFavoritesData = query.isPreviousData;
  const settledRouteQueryRef = useRef(routeQuery ?? '');
  if (!isStaleFavoritesData) {
    settledRouteQueryRef.current = routeQuery ?? '';
  }
  const movieCount = data?.kind_counts
    ? data.kind_counts.movie
    : !isStaleFavoritesData && kind === 'movie'
      ? data?.total
      : undefined;
  const seriesCount = data?.kind_counts
    ? data.kind_counts.series
    : !isStaleFavoritesData && kind === 'series'
      ? data?.total
      : undefined;
  const allCount = data?.kind_counts
    ? data.kind_counts.movie + data.kind_counts.series
    : !isStaleFavoritesData && !kind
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
  const hasMore = Boolean(
    data && !isStaleFavoritesData && items.length < total && items.length < GENRE_OFFSET_LIMIT,
  );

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
            <CollectionCreateForm
              onCancel={() => setShowCreateForm(false)}
              onNotify={onNotify}
              onCreated={(created) => {
                setShowCreateForm(false);
                onOpenCollection?.(created.id);
              }}
            />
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
                const fallbackPoster = safeResolveMediaUrl(api, col.poster_url) ?? '';
                const posters =
                  collectionCovers[col.id] && collectionCovers[col.id]!.length > 0
                    ? collectionCovers[col.id]!
                    : fallbackPoster
                      ? [fallbackPoster]
                      : [];
                const coverClass = getCollectionCoverClass(posters.length);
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
                      {formatCollectionKind(col.kind)} · {formatCollectionVisibility(col.visibility)}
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
      ) : query.isLoading || (isStaleFavoritesData && items.length === 0) ? (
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
          <PosterPreviewProvider key={settledRouteQueryRef.current}>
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
