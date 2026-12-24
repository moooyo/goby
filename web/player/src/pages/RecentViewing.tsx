import { useId, useState } from 'react';
import { useQuery } from '@goby/shared/queryCache';
import { Icon } from '../components/Icons';
import { api, safeResolveMediaUrl, type ItemSummary, type RecentViewingItem } from '../lib/api.ts';
import { formatEpisodeCode, progressPercent } from '../lib/format.ts';
import './settings-recent-viewing.css';

export function RecentViewing({ userId, onOpenItem, onPlayItem }: {
  userId: number;
  onOpenItem: (item: ItemSummary, series?: ItemSummary) => void;
  onPlayItem: (item: ItemSummary) => void;
}) {
  const query = useQuery(['recent-viewing', userId], (signal) => api.v1('getRecentViewing', { options: { signal } }), { staleTimeMs: 0 });
  const titleId = useId();
  const items = query.data?.items?.slice(0, 6);
  if (!query.error && !query.isLoading && !items?.length) return null;

  return (
    <section className="settings-section settings-recent" aria-labelledby={titleId}>
      <h2 id={titleId}>最近观看</h2>
      {items?.length ? (
        <div className="settings-recent__grid">
          {items.map((entry) => (
            <RecentViewingCard
              key={entry.series?.id ?? entry.item.id}
              entry={entry}
              onOpenItem={onOpenItem}
              onPlayItem={onPlayItem}
            />
          ))}
        </div>
      ) : query.isLoading && (
        <div className="settings-recent__grid" aria-busy="true" aria-label="正在载入最近观看">
          {Array.from({ length: 6 }, (_, index) => (
            <div key={index} className="settings-recent__poster skeleton-block" />
          ))}
        </div>
      )}
      {query.error && (
        <div className="settings-recent__notice" role="status">
          <span>暂时无法载入最近观看。</span>
          <button
            type="button"
            className="settings-pill-btn"
            aria-label="重试最近观看"
            onClick={() => void query.refetch()}
          >
            重试
          </button>
        </div>
      )}
    </section>
  );
}

function RecentViewingCard({ entry: { item, series }, onOpenItem, onPlayItem }: {
  entry: RecentViewingItem;
  onOpenItem: (item: ItemSummary, series?: ItemSummary) => void;
  onPlayItem: (item: ItemSummary) => void;
}) {
  const [failedArtwork, setFailedArtwork] = useState<string[]>([]);
  const artwork = [series?.poster_url, item.poster_url, series?.backdrop_url, item.backdrop_url]
    .find((url) => url && !failedArtwork.includes(url));
  const artworkSrc = safeResolveMediaUrl(api, artwork);
  const title = series?.title ?? item.title;
  const episode = item.kind === 'episode' ? formatEpisodeCode(item.group_num, item.item_num) : '';
  const caption = series ? [episode, item.title].filter(Boolean).join(' · ') : episode;
  const progress = item.user_state.watched ? 0 : progressPercent(item);
  const playLabel = item.user_state.position_ms > 0 && !item.user_state.watched ? '继续播放' : '播放';
  const target = series ? `${series.title} ${episode || item.title}` : item.title;

  return (
    <article className="settings-recent__card">
      <button type="button" className="settings-recent__open" onClick={() => onOpenItem(item, series)}>
        <span className="settings-recent__poster">
          {artwork && artworkSrc ? (
            <img
              src={artworkSrc}
              alt=""
              decoding="async"
              loading="lazy"
              onError={() => setFailedArtwork((previous) => [...previous, artwork])}
            />
          ) : (
            <Icon name={item.kind === 'episode' ? 'series' : 'movie'} size={25} />
          )}
          {progress > 0 && (
            <span className="settings-recent__progress" aria-label={`已观看 ${Math.round(progress)}%`}>
              <i style={{ width: `${progress}%` }} />
            </span>
          )}
        </span>
        <strong>{title}</strong>
        {caption && <small>{caption}</small>}
      </button>
      <button
        type="button"
        className="settings-recent__play"
        aria-label={`${playLabel} ${target}`}
        title={playLabel}
        onClick={() => onPlayItem(item)}
      >
        <Icon name="play" size={14} />
      </button>
    </article>
  );
}
