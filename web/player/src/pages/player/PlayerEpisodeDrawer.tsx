import { memo, useEffect, useMemo, useRef, useState } from 'react';
import { useModalFocusTrap } from '@goby/shared/modalFocusTrap';
import { Icon } from '../../components/Icons';
import { api, type ItemSummary } from '../../lib/api.ts';
import { computeEpisodeProgressPct, groupEpisodesBySeason } from '../../lib/episodes.ts';
import { formatEpisodeCode } from '../../lib/format.ts';
import { shallowEqual, usePlayerSelector } from './playerContext.tsx';
import { blurOnPointerClick } from './types.ts';

export interface PlayerEpisodeDrawerProps {
  readonly open: boolean;
  readonly currentItemId: number;
  readonly onSelectEpisode: (episodeId: number) => void;
  readonly onClose: () => void;
}

function episodeDuration(durationMs: number) {
  return durationMs < 60_000
    ? `${Math.max(1, Math.round(durationMs / 1000))} 秒`
    : `${Math.round(durationMs / 60_000)} 分钟`;
}

function seasonLabel(season: number) {
  return season === 0 ? '特别篇' : `第 ${season} 季`;
}

function EpisodeArtwork({ episode }: { episode: ItemSummary }) {
  const [failed, setFailed] = useState<string[]>([]);
  const artwork = [episode.backdrop_url, episode.poster_url].find(
    (url) => url && !failed.includes(url),
  );
  return artwork ? (
    <img
      key={artwork}
      src={api.resolveMediaUrl(artwork)}
      alt=""
      decoding="async"
      loading="lazy"
      onError={() => setFailed((previous) => [...previous, artwork])}
    />
  ) : (
    <span className="player-episode-row__placeholder">
      <Icon name="series" size={27} />
    </span>
  );
}

export const PlayerEpisodeDrawer = memo(function PlayerEpisodeDrawer(props: PlayerEpisodeDrawerProps) {
  if (!props.open) return null;
  return <EpisodeRail {...props} />;
});

function EpisodeRail({
  currentItemId,
  onSelectEpisode,
  onClose,
}: Omit<PlayerEpisodeDrawerProps, 'open'>) {
  const { episodes, currentSeasonNum, paused } = usePlayerSelector(
    (s) => ({
      episodes: s.seriesEpisodes,
      currentSeasonNum: s.item?.group_num,
      paused: s.paused,
    }),
    shallowEqual,
  );
  const seasons = useMemo(
    () => groupEpisodesBySeason(episodes).filter((s) => s.episodes.length > 0),
    [episodes],
  );
  const initialSeason =
    seasons.find((s) => s.episodes.some(({ id }) => id === currentItemId))?.seasonNumber ??
    currentSeasonNum;
  const [selectedSeason, setSelectedSeason] = useState(initialSeason);
  const activeGroup =
    seasons.find(({ seasonNumber }) => seasonNumber === selectedSeason) ?? seasons[0];
  const [edges, setEdges] = useState({ previous: false, next: false });
  const drawer = useRef<HTMLElement>(null);
  const rail = useRef<HTMLDivElement>(null);
  const activeRow = useRef<HTMLButtonElement>(null);

  useModalFocusTrap({ active: Boolean(activeGroup), containerRef: drawer, initialFocusRef: activeRow });

  useEffect(() => {
    const row = activeRow.current;
    if (row && typeof row.scrollIntoView === 'function') {
      row.scrollIntoView({ inline: 'center', block: 'nearest', behavior: 'instant' });
    }
  }, [activeGroup?.seasonNumber, currentItemId]);

  useEffect(() => {
    const node = rail.current;
    if (!node) return;
    const updateEdges = () => {
      const previous = node.scrollLeft > 2;
      const next = node.scrollLeft + node.clientWidth < node.scrollWidth - 2;
      setEdges((current) =>
        current.previous === previous && current.next === next ? current : { previous, next },
      );
    };
    updateEdges();
    const observer = new ResizeObserver(updateEdges);
    observer.observe(node);
    node.addEventListener('scroll', updateEdges, { passive: true });
    return () => {
      observer.disconnect();
      node.removeEventListener('scroll', updateEdges);
    };
  }, [activeGroup?.seasonNumber, activeGroup?.episodes.length]);

  if (!activeGroup) return null;

  function move(direction: -1 | 1) {
    const node = rail.current;
    if (!node || (direction < 0 ? !edges.previous : !edges.next)) return;
    const reduceMotion = window.matchMedia('(prefers-reduced-motion: reduce)').matches;
    node.scrollBy({
      left: direction * node.clientWidth * 0.8,
      behavior: reduceMotion ? 'instant' : 'smooth',
    });
  }

  return (
    <div
      className="player-drawer-backdrop"
      role="presentation"
      onClick={(event) => {
        event.stopPropagation();
        onClose();
      }}
      onPointerDown={(event) => event.stopPropagation()}
    >
      <aside
        ref={drawer}
        className="player-episode-drawer"
        role="dialog"
        aria-modal="true"
        aria-label="选集"
        data-testid="player-episode-drawer"
        onClick={(event) => event.stopPropagation()}
        onPointerDown={(event) => event.stopPropagation()}
      >
        <div className="player-episode-drawer__header">
          <div className="player-episode-drawer__heading-group">
            <h2>选集</h2>
            {seasons.length > 1 && (
              <div className="player-episode-drawer__seasons" role="group" aria-label="选择季度">
                {seasons.map((season, index) => (
                  <button
                    key={season.seasonNumber}
                    type="button"
                    className={`player-season-pill ${
                      season.seasonNumber === activeGroup.seasonNumber ? 'is-active' : ''
                    }`}
                    aria-pressed={season.seasonNumber === activeGroup.seasonNumber}
                    onClick={() => setSelectedSeason(season.seasonNumber)}
                    onKeyDown={(event) => {
                      if (event.key !== 'ArrowRight' && event.key !== 'ArrowLeft') return;
                      event.preventDefault();
                      const direction = event.key === 'ArrowRight' ? 1 : -1;
                      const next = (index + direction + seasons.length) % seasons.length;
                      setSelectedSeason(seasons[next]!.seasonNumber);
                      event.currentTarget.parentElement?.querySelectorAll('button')[next]?.focus();
                    }}
                  >
                    {seasonLabel(season.seasonNumber)}
                  </button>
                ))}
              </div>
            )}
            <span className="player-episode-drawer__count">{activeGroup.episodes.length} 集</span>
          </div>
          <button
            type="button"
            className="player-episode-drawer__close"
            aria-label="关闭选集（Esc）"
            title="关闭选集（E / Esc）"
            onClick={(event) => {
              blurOnPointerClick(event);
              onClose();
            }}
          >
            <Icon name="close" size={16} />
          </button>
        </div>

        <div className="player-episode-drawer__strip player-episodes-strip">
          <div
            key={activeGroup.seasonNumber}
            ref={rail}
            className="player-episode-drawer__list"
            role="group"
            aria-label={`${seasonLabel(activeGroup.seasonNumber)}剧集`}
          >
            {activeGroup.episodes.map((episode, index) => {
              const isCurrent = episode.id === currentItemId;
              const code = formatEpisodeCode(episode.group_num, episode.item_num);
              const progress = computeEpisodeProgressPct(episode);
              const status = isCurrent
                ? paused
                  ? '当前剧集'
                  : '正在播放'
                : episode.user_state.watched
                  ? '已看完'
                  : '';
              const number = String(episode.item_num ?? index + 1).padStart(2, '0');
              return (
                <button
                  key={episode.id}
                  ref={isCurrent ? activeRow : undefined}
                  type="button"
                  className="player-episode-row"
                  aria-label={[code, episode.title, status].filter(Boolean).join(' · ')}
                  aria-current={isCurrent ? 'true' : undefined}
                  onKeyDown={(event) => {
                    if (event.key !== 'ArrowLeft' && event.key !== 'ArrowRight') return;
                    event.preventDefault();
                    const sibling =
                      event.key === 'ArrowLeft'
                        ? event.currentTarget.previousElementSibling
                        : event.currentTarget.nextElementSibling;
                    if (sibling instanceof HTMLButtonElement) sibling.focus();
                  }}
                  onClick={(event) => {
                    blurOnPointerClick(event);
                    if (isCurrent) onClose();
                    else onSelectEpisode(episode.id);
                  }}
                >
                  <span className="player-episode-row__art">
                    <EpisodeArtwork episode={episode} />
                    <span className="player-episode-row__number" aria-hidden="true">
                      {number}
                    </span>
                    {isCurrent ? (
                      <span className="player-episode-row__now">
                        <Icon name="audio" size={13} />
                        {status}
                      </span>
                    ) : (
                      episode.user_state.watched && (
                        <span className="player-episode-row__watched" aria-hidden="true">
                          <Icon name="check" size={14} />
                        </span>
                      )
                    )}
                    {progress > 0 && !episode.user_state.watched && (
                      <span
                        className="player-episode-row__progress"
                        style={{ width: `${progress}%` }}
                      />
                    )}
                  </span>
                  <span className="player-episode-row__meta">
                    <strong className="player-episode-row__title">{episode.title}</strong>
                    {!!episode.duration_ms && <span>{episodeDuration(episode.duration_ms)}</span>}
                  </span>
                </button>
              );
            })}
          </div>
          {edges.previous && (
            <button
              type="button"
              className="player-episode-drawer__arrow is-previous"
              aria-label="向前浏览剧集"
              onClick={() => move(-1)}
            >
              <Icon name="back" size={20} />
            </button>
          )}
          {edges.next && (
            <button
              type="button"
              className="player-episode-drawer__arrow is-next"
              aria-label="向后浏览剧集"
              onClick={() => move(1)}
            >
              <Icon name="chevronRight" size={20} />
            </button>
          )}
        </div>
      </aside>
    </div>
  );
}
