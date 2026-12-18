import { useQuery } from '@goby/shared/queryCache';
import { Icon } from '../components/Icons';
import { MediaCard } from '../components/MediaCard';
import { PosterPreviewProvider } from '../components/PosterPreview';
import { api, type ItemSummary, type LibraryView } from '../lib/api.ts';
import './favorites-handoff.css';

const PREVIEW_SIZE = 24;

interface FavoritesPageProps {
  libraries: readonly LibraryView[];
  librariesLoading: boolean;
  librariesError?: string;
  onRetryLibraries: () => void;
  onOpenLibrary: (library: LibraryView) => void;
  onOpenItem: (item: ItemSummary) => void;
  onPlayItem: (item: ItemSummary) => void;
}

export function FavoritesPage({ libraries, librariesLoading, librariesError, onRetryLibraries, onOpenLibrary, onOpenItem, onPlayItem }: FavoritesPageProps) {
  const query = useQuery(
    libraries.length ? (['library', 'favorites', ...libraries.map(({ id }) => id)] as const) : null,
    (signal) => Promise.all(libraries.map(async (library) => ({
      library,
      result: await api.browseLibrary(library.id, {
        favorite: true, limit: PREVIEW_SIZE, sort_by: 'sort_title', skip_total: true,
      }, signal),
    }))),
    { staleTimeMs: 0 },
  );
  const sections = query.data?.filter(({ result }) => result.items.length) ?? [];
  const error = librariesError || query.error?.message;
  const loading = librariesLoading || query.isLoading;

  return (
    <section className="favorite-catalog">
      <header className="catalog-favorites-heading"><h1>收藏</h1></header>
      {error ? (
        <section className="page-state" role="alert">
          <p>暂时无法加载收藏。</p>
          <button type="button" className="btn btn--ghost" onClick={librariesError ? onRetryLibraries : () => void query.refetch()}>重试</button>
        </section>
      ) : loading ? (
        <div className="page-state" aria-busy="true" aria-label="正在加载收藏"><span className="spinner" /></div>
      ) : sections.length === 0 ? (
        <div className="favorite-empty es">
          <span aria-hidden="true"><Icon name="heart" size={26} /></span>
          <h2>还没有收藏</h2>
          <p>喜欢的影片，可以留在这里。</p>
        </div>
      ) : (
        <PosterPreviewProvider>
          {sections.map(({ library, result }) => (
            <section key={library.id} className="favorite-shelf">
              <header>
                <h2>{library.name}</h2>
                {result.next_cursor && <button type="button" className="btn btn--ghost" onClick={() => onOpenLibrary(library)}>查看全部收藏</button>}
              </header>
              <div className="media-grid">
                {result.items.map((item) => <MediaCard key={item.id} item={item} language="zh-CN" onSelect={onOpenItem} onQuickPlay={onPlayItem} />)}
              </div>
            </section>
          ))}
        </PosterPreviewProvider>
      )}
    </section>
  );
}
