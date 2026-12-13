import { useEffect, useState } from 'react';
import { api, type HomeResponse, type ItemSummary, type LibraryView } from '../lib/api.ts';
import { MediaCard } from '../components/MediaCard';
import { Icon } from '../components/Icons';

interface HomePageProps {
  revision: number;
  onViewsLoaded: (views: LibraryView[]) => void;
  onOpenLibrary: (library: LibraryView) => void;
  onOpenItem: (item: ItemSummary) => void;
  onPlayItem: (item: ItemSummary, restart?: boolean) => void;
}

export function HomePage({
  revision,
  onViewsLoaded,
  onOpenLibrary,
  onOpenItem,
  onPlayItem,
}: HomePageProps) {
  const [data, setData] = useState<HomeResponse | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');
  const [retryNonce, setRetryNonce] = useState(0);

  useEffect(() => {
    const controller = new AbortController();
    setLoading(true);
    setError('');
    api
      .getHome(20, controller.signal)
      .then((res) => {
        setData(res);
        onViewsLoaded(res.views ?? []);
      })
      .catch((err) => {
        if (!controller.signal.aborted) {
          setError(err instanceof Error ? err.message : 'Failed to load home feed.');
        }
      })
      .finally(() => {
        if (!controller.signal.aborted) {
          setLoading(false);
        }
      });
    return () => controller.abort();
  }, [revision, retryNonce, onViewsLoaded]);

  if (loading && !data) {
    return (
      <div className="page page--home" aria-busy="true" aria-label="Loading home feed">
        <section className="shelf">
          <div className="shelf__header">
            <span className="skeleton-block skeleton-heading" />
          </div>
          <div className="library-tiles">
            {Array.from({ length: 4 }, (_, i) => (
              <div key={i} className="skeleton-block skeleton-tile" />
            ))}
          </div>
        </section>

        <section className="shelf">
          <div className="shelf__header">
            <span className="skeleton-block skeleton-heading" />
          </div>
          <div className="card-row card-row--landscape">
            {Array.from({ length: 4 }, (_, i) => (
              <div key={i} className="media-card media-card--landscape">
                <div className="skeleton-block skeleton-art--landscape" />
                <div className="skeleton-block skeleton-line" />
                <div className="skeleton-block skeleton-line skeleton-line--short" />
              </div>
            ))}
          </div>
        </section>

        <section className="shelf">
          <div className="shelf__header">
            <span className="skeleton-block skeleton-heading" />
          </div>
          <div className="media-grid">
            {Array.from({ length: 12 }, (_, i) => (
              <div key={i} className="media-card">
                <div className="skeleton-block skeleton-art--poster" />
                <div className="skeleton-block skeleton-line" />
                <div className="skeleton-block skeleton-line skeleton-line--short" />
              </div>
            ))}
          </div>
        </section>
      </div>
    );
  }

  if (error && !data) {
    return (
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
    );
  }

  const views = data?.views ?? [];
  const resume = data?.resume ?? [];
  const nextUp = data?.next_up ?? [];
  const latest = data?.latest ?? [];
  const hasAnything = views.length > 0 || resume.length > 0 || nextUp.length > 0 || latest.length > 0;

  return (
    <div className="page page--home">
      {views.length > 0 && (
        <section className="shelf">
          <div className="shelf__header">
            <h2>Libraries</h2>
          </div>
          <div className="library-tiles">
            {views.map((view) => (
              <button
                key={view.id}
                type="button"
                className="library-tile"
                onClick={() => onOpenLibrary(view)}
              >
                <span className="library-tile__icon">
                  <Icon name="library" size={20} />
                </span>
                <span className="library-tile__copy">
                  <strong>{view.name}</strong>
                  <small>
                    {view.item_count} {view.item_count === 1 ? 'item' : 'items'}
                  </small>
                </span>
                <Icon name="chevronRight" size={16} />
              </button>
            ))}
          </div>
        </section>
      )}

      {resume.length > 0 && (
        <section className="shelf">
          <div className="shelf__header">
            <h2>Continue Watching</h2>
          </div>
          <div className="card-row card-row--landscape">
            {resume.map((item) => (
              <MediaCard
                key={item.id}
                item={item}
                variant="landscape"
                showResumeMeta
                onSelect={onOpenItem}
                onQuickPlay={(entry) => onPlayItem(entry, false)}
              />
            ))}
          </div>
        </section>
      )}

      {nextUp.length > 0 && (
        <section className="shelf">
          <div className="shelf__header">
            <h2>Next Up</h2>
          </div>
          <div className="card-row card-row--landscape">
            {nextUp.map((item) => (
              <MediaCard
                key={item.id}
                item={item}
                variant="landscape"
                onSelect={onOpenItem}
                onQuickPlay={(entry) => onPlayItem(entry, false)}
              />
            ))}
          </div>
        </section>
      )}

      {latest.length > 0 && (
        <section className="shelf">
          <div className="shelf__header">
            <h2>Recently Added</h2>
          </div>
          <div className="media-grid">
            {latest.map((item) => (
              <MediaCard
                key={item.id}
                item={item}
                variant="poster"
                onSelect={onOpenItem}
                onQuickPlay={(entry) => onPlayItem(entry, false)}
              />
            ))}
          </div>
        </section>
      )}

      {!hasAnything && (
        <section className="page-state">
          <p>No libraries or media items are available yet.</p>
        </section>
      )}
    </div>
  );
}
