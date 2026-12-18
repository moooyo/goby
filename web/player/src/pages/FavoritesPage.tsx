import { useQuery } from '@goby/shared/queryCache';
import { Icon } from '../components/Icons';
import { MediaCard } from '../components/MediaCard';
import { PosterPreviewProvider } from '../components/PosterPreview';
import { api, type ItemSummary } from '../lib/api.ts';
import { GENRE_OFFSET_LIMIT, GENRE_PAGE_SIZE, parseVideoBrowseQuery, serializeVideoBrowseQuery, type VideoBrowseKind } from '../lib/routeQuery.ts';
import './favorites-handoff.css';

const categories = [
  { kind: undefined, label: '全部' }, { kind: 'movie', label: '电影' }, { kind: 'series', label: '剧集' },
] as const;

interface FavoritesPageProps {
  routeQuery?: string;
  onNavigateQuery: (query: string) => void;
  onOpenItem: (item: ItemSummary) => void;
  onPlayItem: (item: ItemSummary) => void;
}

export function FavoritesPage({ routeQuery, onNavigateQuery, onOpenItem, onPlayItem }: FavoritesPageProps) {
  const { kind, page } = parseVideoBrowseQuery(routeQuery, false)!;
  const offset = (page - 1) * GENRE_PAGE_SIZE;
  const query = useQuery(['library', 'favorites', kind, page], (signal) => api.v1('browseCatalog', {
    query: { favorite: true, kind, offset, limit: GENRE_PAGE_SIZE }, options: { signal },
  }), { staleTimeMs: 0 });
  const data = query.data;
  const allCount = data?.kind_counts ? data.kind_counts.movie + data.kind_counts.series : !kind ? data?.total : undefined;
  const hasNext = Boolean(data && offset + data.items.length < data.total && offset + GENRE_PAGE_SIZE <= GENRE_OFFSET_LIMIT);
  const goTo = (category: VideoBrowseKind | undefined, targetPage: number) => onNavigateQuery(serializeVideoBrowseQuery({ kind: category, page: targetPage }, false));

  return (
    <section className="favorite-catalog">
      <header className="catalog-favorites-heading">
        <h1>收藏</h1>
        {data && allCount !== 0 && (
          <div className="favorite-segments" role="group" aria-label="收藏类型">
            {categories.map((category) => {
              const count = (category.kind ? data.kind_counts?.[category.kind] : allCount)?.toLocaleString('zh-CN');
              return <button key={category.label} type="button" aria-pressed={kind === category.kind}
                onClick={() => goTo(category.kind, 1)}>{category.label}{count !== undefined && <> <span>{count}</span></>}</button>;
            })}
          </div>
        )}
      </header>
      {query.error ? (
        <section className="page-state" role="alert">
          <p>暂时无法加载收藏。</p>
          <button type="button" className="btn btn--ghost" onClick={() => void query.refetch()}>重试</button>
        </section>
      ) : query.isLoading ? (
        <div className="page-state" aria-busy="true" aria-label="正在加载收藏"><span className="spinner" /></div>
      ) : data?.items.length ? (
        <PosterPreviewProvider key={routeQuery ?? ''}>
          <div className="media-grid favorite-grid">
            {data.items.map((item) => <MediaCard key={item.id} item={item} language="zh-CN" surface="favorites" onSelect={onOpenItem} onQuickPlay={onPlayItem} />)}
          </div>
        </PosterPreviewProvider>
      ) : (
        <div className="favorite-empty es">
          <span aria-hidden="true"><Icon name="heart" size={26} /></span>
          <h2>{data?.total ? '这一页没有作品' : allCount === 0 || !kind ? '还没有收藏' : kind === 'movie' ? '还没有收藏的电影' : '还没有收藏的剧集'}</h2>
          {allCount === 0 && <p>喜欢的影片，可以留在这里。</p>}
        </div>
      )}
      {data && (page > 1 || hasNext) && (
        <nav className="favorite-pages" aria-label="收藏分页">
          <button type="button" className="btn btn--ghost" disabled={page === 1} onClick={() => goTo(kind, page - 1)}>上一页</button>
          <span>第 {page} 页</span>
          <button type="button" className="btn btn--ghost" disabled={!hasNext} onClick={() => goTo(kind, page + 1)}>下一页</button>
        </nav>
      )}
    </section>
  );
}
