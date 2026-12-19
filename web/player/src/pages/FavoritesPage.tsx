import { useEffect, useState } from 'react';
import { useQuery } from '@goby/shared/queryCache';
import { EmptyState } from '../components/EmptyState';
import { MediaCard } from '../components/MediaCard';
import { PosterPreviewProvider } from '../components/PosterPreview';
import { api, type ItemSummary } from '../lib/api.ts';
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

interface FavoritesPageProps {
  routeQuery?: string;
  onNavigateQuery: (query: string) => void;
  onOpenItem: (item: ItemSummary) => void;
  onPlayItem: (item: ItemSummary) => void;
}

export function FavoritesPage({
  routeQuery,
  onNavigateQuery,
  onOpenItem,
  onPlayItem,
}: FavoritesPageProps) {
  const { kind } = parseVideoBrowseQuery(routeQuery, false)!;
  const [extraState, setExtraState] = useState<{
    kindKey: string;
    items: ItemSummary[];
    loading: boolean;
    error: boolean;
  }>({ kindKey: kind ?? 'all', items: [], loading: false, error: false });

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

  // Fall back to "全部" if the route selects a zero-count segment while favorites exist.
  useEffect(() => {
    if (!kind || allCount === undefined || allCount === 0) return;
    const selectedCount = kind === 'movie' ? movieCount : seriesCount;
    if (selectedCount === 0) {
      onNavigateQuery(serializeVideoBrowseQuery({ kind: undefined, page: 1 }, false));
    }
  }, [kind, allCount, movieCount, seriesCount, onNavigateQuery]);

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

  const goTo = (category: VideoBrowseKind | undefined) => {
    setExtraState({ kindKey: category ?? 'all', items: [], loading: false, error: false });
    onNavigateQuery(serializeVideoBrowseQuery({ kind: category, page: 1 }, false));
  };

  const countFor = (categoryKind: VideoBrowseKind | undefined): number | undefined => {
    if (categoryKind === 'movie') return movieCount;
    if (categoryKind === 'series') return seriesCount;
    return allCount;
  };

  return (
    <section className="page page--favorites catalog-handoff favorite-catalog">
      <div className="cat-bg cat-bg--ambient" aria-hidden="true" />
      <header className="catalog-favorites-heading">
        <h1>收藏</h1>
        {data && allCount !== undefined && allCount > 0 && (
          <div className="favorite-segments" role="group" aria-label="收藏类型">
            {categories.map((category) => {
              const count = countFor(category.kind);
              const isZero = count === 0;
              return (
                <button
                  key={category.label}
                  type="button"
                  disabled={isZero}
                  aria-pressed={kind === category.kind}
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
          </div>
        )}
      </header>

      {query.error ? (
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
