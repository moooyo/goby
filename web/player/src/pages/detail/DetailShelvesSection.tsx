import { useEffect, useId, useRef, useState, type KeyboardEvent } from 'react';
import { DetailRailControls, useDetailRail } from './DetailRailControls.tsx';
import { Icon } from '../../components/Icons';
import { api, safeResolveMediaUrl, type EntityCredit, type ItemSummary, type MediaVersion } from '../../lib/api.ts';
import { DetailMediaTimeline } from './DetailMediaTimeline.tsx';
import { timelineSources } from './mediaTimelineData.ts';
import { progressPercent } from '../../lib/format.ts';
import {
  formatCharacterRole,
  formatChineseEpisodeSuffix,
  formatChineseMediaSubtitle,
  formatDurationZh,
} from './detailHelpers.ts';
import { DetailPlayDisc } from './DetailHeroSection.tsx';

const EPISODE_HOVER_DELAY_MS = 160;

interface DetailEpisodesSectionProps {
  title: string;
  seasons: ItemSummary[];
  selectedSeasonId: number | null;
  onSelectSeason: (seasonId: number) => void;
  episodes: ItemSummary[];
  focusedEpisode: ItemSummary | undefined;
  episodeOverview?: string;
  episodeDurationMs?: number;
  onFocusEpisode: (episodeId: number) => void;
  onResetEpisode: () => void;
  onOpenItem: (item: ItemSummary) => void;
  onPlayItem: (itemId: number, restart?: boolean) => void;
  onToggleEpisodeWatched: (episode: ItemSummary) => Promise<void> | void;
  onStripExpandChange?: (expanded: boolean) => void;
}

export function DetailEpisodesSection({
  title, seasons, selectedSeasonId, onSelectSeason, episodes, focusedEpisode, episodeOverview, episodeDurationMs,
  onFocusEpisode, onResetEpisode, onOpenItem, onPlayItem, onToggleEpisodeWatched, onStripExpandChange,
}: DetailEpisodesSectionProps) {
  const railId = useId();
  const hoverTimer = useRef<number | undefined>(undefined);
  const [stripExpanded, setStripExpanded] = useState(false);
  const [togglingId, setTogglingId] = useState<number | null>(null);
  const { rail, edges, move, updateEdges } = useDetailRail(episodes.length);

  function setExpanded(next: boolean) {
    setStripExpanded(next);
    onStripExpandChange?.(next);
  }

  useEffect(() => () => onStripExpandChange?.(false), [onStripExpandChange]);

  function cancelHover() {
    window.clearTimeout(hoverTimer.current);
    hoverTimer.current = undefined;
  }

  useEffect(() => () => window.clearTimeout(hoverTimer.current), [selectedSeasonId]);

  useEffect(() => {
    const frame = window.requestAnimationFrame(() => {
      const node = rail.current;
      if (!node) return;
      const currentCard = node.querySelector<HTMLElement>('.detail-episode-card.is-focused');
      if (currentCard) {
        node.scrollLeft = Math.max(0, currentCard.offsetLeft + currentCard.offsetWidth / 2 - node.clientWidth / 2);
      }
      updateEdges();
    });
    return () => window.cancelAnimationFrame(frame);
  }, [selectedSeasonId, episodes.length, rail, updateEdges]);

  function focusEpisode(episodeId: number) {
    cancelHover();
    onFocusEpisode(episodeId);
  }

  async function handleToggleWatched(episode: ItemSummary) {
    if (togglingId !== null) return;
    setTogglingId(episode.id);
    try {
      await onToggleEpisodeWatched(episode);
    } finally {
      setTogglingId(null);
    }
  }

  function handleRailKey(event: KeyboardEvent<HTMLDivElement>) {
    if (event.key === 'Escape') {
      cancelHover();
      onResetEpisode();
      return;
    }
    if (event.key !== 'ArrowLeft' && event.key !== 'ArrowRight') return;
    const buttons = Array.from(event.currentTarget.querySelectorAll<HTMLButtonElement>('.detail-episode-open'));
    const card = (event.target as HTMLElement).closest('.detail-episode-card');
    if (!card) return;
    const index = buttons.findIndex((button) => card.contains(button));
    if (index < 0) return;
    event.preventDefault();
    buttons[index + (event.key === 'ArrowRight' ? 1 : -1)]?.focus();
  }

  const focusedResumeMs = focusedEpisode && !focusedEpisode.user_state.watched ? focusedEpisode.user_state.position_ms : 0;
  const focusedProgress = focusedEpisode && focusedResumeMs > 0 ? progressPercent(focusedEpisode) : 0;
  const focusedTotalMs = episodeDurationMs || focusedEpisode?.duration_ms || 0;
  const focusedRemainingMs = focusedResumeMs > 0 && focusedTotalMs > focusedResumeMs ? focusedTotalMs - focusedResumeMs : 0;
  const focusedPlayLabel = focusedEpisode
    ? `${focusedResumeMs > 0 ? '继续播放' : '播放'}${formatChineseEpisodeSuffix(focusedEpisode)}`
    : '';
  const focusedPlaySublabel = focusedResumeMs > 0
    ? (focusedRemainingMs > 0
      ? `剩余 ${formatDurationZh(focusedRemainingMs)}`
      : focusedProgress > 0 ? `已看 ${Math.round(focusedProgress)}%` : undefined)
    : undefined;
  const selectedSeason = seasons.find((season) => season.id === selectedSeasonId);
  const seasonNum = focusedEpisode?.group_num ?? selectedSeason?.group_num;

  return (
    <section className="detail-episodes-page" aria-label="剧集">
      {focusedEpisode && (
        <DetailPlayDisc
          label={focusedPlayLabel}
          sublabel={focusedPlaySublabel}
          progress={focusedProgress}
          onPlay={() => onPlayItem(focusedEpisode.id, false)}
          onRestart={focusedResumeMs > 0 ? () => onPlayItem(focusedEpisode.id, true) : undefined}
        />
      )}
      <div className="detail-episodes-bottom">
        {focusedEpisode && (
          <EpisodeInformation
            title={title}
            seasonNum={seasonNum}
            episode={focusedEpisode}
            durationMs={focusedTotalMs}
            overview={episodeOverview}
          />
        )}
        <div
          className={`detail-episode-strip${stripExpanded ? ' is-expanded' : ''}`}
          onMouseEnter={() => setExpanded(true)}
          onMouseLeave={() => setExpanded(false)}
          onFocus={() => setExpanded(true)}
          onBlur={(event) => {
            if (!event.currentTarget.contains(event.relatedTarget)) setExpanded(false);
          }}
        >
          <div className="detail-season-heading">
            <div className="detail-season-rail-wrap">
              <div className="detail-seasons" role="tablist" aria-label="选择季">
                {seasons.map((season) => {
                  const isSelected = selectedSeasonId === season.id;
                  return (
                    <button
                      key={season.id}
                      type="button"
                      role="tab"
                      aria-selected={isSelected}
                      className={isSelected ? 'is-selected' : undefined}
                      onClick={() => { cancelHover(); onSelectSeason(season.id); }}
                    >
                      {season.title || `第 ${season.group_num ?? ''} 季`}
                    </button>
                  );
                })}
                <span className="detail-episode-count">{episodes.length} 集</span>
              </div>
            </div>
          </div>
          <div
            id={railId}
            key={selectedSeasonId ?? 'all'}
            ref={rail}
            className="detail-episode-rail"
            role="group"
            aria-label="剧集列表"
            onScroll={updateEdges}
            onKeyDown={handleRailKey}
          >
            {episodes.map((episode, index) => {
              const watched = episode.user_state.watched;
              const progress = !watched && episode.user_state.position_ms > 0 ? progressPercent(episode) : 0;
              const selected = episode.id === focusedEpisode?.id;
              const numberText = String(episode.item_num ?? index + 1).padStart(2, '0');
              return (
                <article
                  key={episode.id}
                  className={`detail-episode-card${selected ? ' is-focused' : ''}`}
                  onPointerMove={(event) => {
                    if (selected || event.pointerType === 'touch' || hoverTimer.current !== undefined) return;
                    hoverTimer.current = window.setTimeout(() => focusEpisode(episode.id), EPISODE_HOVER_DELAY_MS);
                  }}
                  onPointerLeave={cancelHover}
                  onFocus={(event) => { if (event.target.matches(':focus-visible')) focusEpisode(episode.id); }}
                >
                  <div className="detail-episode-picture">
                    <button
                      type="button"
                      className="detail-episode-open"
                      aria-label={`播放第 ${episode.item_num ?? index + 1} 集 ${episode.title}`}
                      aria-current={selected ? 'true' : undefined}
                      onClick={() => onPlayItem(episode.id, false)}
                    >
                      <EpisodeArtwork episode={episode} />
                      <span className="detail-episode-shade" aria-hidden="true" />
                      <span className="detail-episode-number" aria-hidden="true">{numberText}</span>
                      {progress > 0 && progress < 100 && (
                        <span className="detail-card-progress" aria-hidden="true">
                          <i style={{ width: `${progress}%` }} />
                        </span>
                      )}
                    </button>
                    <button
                      type="button"
                      className={`detail-episode-watched${watched ? ' is-watched' : ''}`}
                      aria-label={watched ? '标记为未看' : '标记为已看'}
                      aria-pressed={watched}
                      disabled={togglingId === episode.id}
                      onClick={(event) => {
                        event.stopPropagation();
                        void handleToggleWatched(episode);
                      }}
                    >
                      <Icon name="check" size={15} />
                    </button>
                  </div>
                  <button
                    type="button"
                    className="detail-episode-title"
                    aria-label={`查看 ${episode.title}`}
                    onClick={() => onOpenItem(episode)}
                  >
                    {episode.title}
                  </button>
                  <div className="detail-episode-status">
                    {!!episode.duration_ms && <span>{formatDurationZh(episode.duration_ms)}</span>}
                    {watched ? <span>已看</span> : progress > 0 ? <span className="detail-accent">看到 {Math.round(progress)}%</span> : null}
                  </div>
                </article>
              );
            })}
          </div>
          <div className="detail-strip-fade" aria-hidden="true" />
          <DetailRailControls
            id={railId}
            previousLabel="上一组剧集"
            nextLabel="下一组剧集"
            edges={edges}
            move={move}
            arrowClassName="detail-rail-arrow"
          />
        </div>
      </div>
    </section>
  );
}

function EpisodeInformation({ title, seasonNum, episode, durationMs, overview }: {
  title: string;
  seasonNum?: number;
  episode: ItemSummary;
  durationMs: number;
  overview?: string;
}) {
  const watched = episode.user_state.watched;
  const pct = !watched && episode.user_state.position_ms > 0 ? Math.round(progressPercent(episode)) : 0;
  const metadata = [
    durationMs ? formatDurationZh(durationMs) : '',
    watched ? '已看' : pct > 0 ? `看到 ${pct}%` : '',
  ].filter(Boolean).join(' · ');
  const kicker = seasonNum != null && seasonNum > 0 ? `${title} · 第 ${seasonNum} 季` : title;

  return (
    <div className="detail-episode-info">
      <div className="detail-episode-heading">
        {episode.item_num !== undefined && (
          <div className="detail-focus-number" aria-hidden="true">{String(episode.item_num).padStart(2, '0')}</div>
        )}
        <div>
          <div className="detail-episode-kicker">{kicker}</div>
          <h3>{episode.title}</h3>
          {metadata && <div className="detail-focus-meta">{metadata}</div>}
        </div>
      </div>
      {overview && <p className="detail-episode-overview">{overview}</p>}
    </div>
  );
}

function EpisodeArtwork({ episode }: { episode: ItemSummary }) {
  const [failedSrc, setFailedSrc] = useState('');
  const src = safeResolveMediaUrl(api, episode.backdrop_url || episode.poster_url) ?? '';
  return src && src !== failedSrc ? (
    <img className="detail-episode-art" src={src} alt="" loading="lazy" onError={() => setFailedSrc(src)} />
  ) : null;
}

export function DetailTracksShelf({
  tracks, onOpenItem, onPlayItem, onPlayTracks, onEnqueueTrack,
}: {
  tracks: ItemSummary[];
  onOpenItem: (item: ItemSummary) => void;
  onPlayItem: (itemId: number, restart?: boolean) => void;
  onPlayTracks?: (tracks: readonly ItemSummary[], startIndex?: number) => void;
  onEnqueueTrack?: (track: ItemSummary) => void;
}) {
  if (tracks.length === 0) return null;
  return (
    <section className="detail-secondary-content detail-track-shelf" aria-label="曲目">
      <div className="detail-media-heading">
        <h2>曲目</h2>
        <div className="detail-media-heading-meta"><span>{tracks.length} 首</span></div>
      </div>
      <div className="episode-list">
        {tracks.map((track, idx) => (
          <div key={track.id} className="episode-row">
            <button type="button" className="episode-row__play" aria-label={`播放 ${track.title}`}
              onClick={() => onPlayTracks ? onPlayTracks(tracks, idx) : onPlayItem(track.id, false)}>
              <Icon name="play" size={16} />
            </button>
            <button type="button" className="episode-row__main" onClick={() => onOpenItem(track)}>
              <span className="episode-row__top">
                <span className="episode-row__code">{String(track.item_num ?? idx + 1).padStart(2, '0')}</span>
                <strong>{track.title}</strong>
              </span>
              {!!track.duration_ms && <span className="episode-row__bottom">{formatDurationZh(track.duration_ms)}</span>}
            </button>
            {onEnqueueTrack && <button type="button" className="btn btn--ghost" onClick={() => onEnqueueTrack(track)}>加入队列</button>}
          </div>
        ))}
      </div>
    </section>
  );
}

export function DetailCreditsShelf({ people }: { people: EntityCredit[] }) {
  const railId = useId();
  const { rail, edges, move, updateEdges } = useDetailRail(people.length);
  return (
    <section className="detail-people-section" aria-label="演职员">
      <h2>演职员</h2>
      <div className="detail-cast-rail-wrap">
        <div id={railId} ref={rail} className="detail-cast-rail" onScroll={updateEdges}>
          {people.map((person) => {
            const roleText = formatCharacterRole(person.character_name, person.role);
            const personImgSrc = safeResolveMediaUrl(api, person.image_url);
            return (
              <article key={`${person.entity_id}-${person.sort_order}`} className="detail-person">
                <div className="detail-person-avatar" aria-hidden="true">
                  <span>{Array.from(person.name)[0]}</span>
                  {personImgSrc && (
                    <img
                      src={personImgSrc}
                      alt=""
                      loading="lazy"
                      onError={(event) => { event.currentTarget.hidden = true; }}
                    />
                  )}
                </div>
                <strong className="detail-person-name">{person.name}</strong>
                {roleText && <span className="detail-person-role">{roleText}</span>}
              </article>
            );
          })}
        </div>
        <DetailRailControls
          id={railId}
          previousLabel="上一组演职员"
          nextLabel="下一组演职员"
          edges={edges}
          move={move}
          arrowClassName="detail-cast-arrow"
        />
      </div>
    </section>
  );
}

export function DetailMediaSection({ itemId, title, version, episode, artworkUrl, loading, error, onRetry }: {
  itemId: number;
  title?: string;
  version: MediaVersion | undefined;
  episode?: ItemSummary;
  artworkUrl?: string;
  loading?: boolean;
  error?: boolean;
  onRetry: () => void;
}) {
  const [part, setPart] = useState(0);
  const sources = timelineSources(version);
  const source = sources[part] ?? sources[0];
  const asset = source?.asset;
  const headingSubtitle = formatChineseMediaSubtitle(episode, title);

  return (
    <section className="detail-secondary-content detail-media-content" aria-label="媒体信息">
      <div className="detail-media-heading">
        <h2>媒体信息</h2>
        {(headingSubtitle || sources.length > 1) && (
          <div className="detail-media-heading-meta">
            {headingSubtitle && <span>{headingSubtitle}</span>}
            {sources.length > 1 && (
              <label className="detail-media-parts">
                <span>片段</span>
                <select value={sources[part] ? part : 0} onChange={(event) => setPart(Number(event.currentTarget.value))}>
                  {sources.map((entry, index) => (
                    <option value={index} key={`${entry.asset.id}:${entry.partIndex ?? index}`}>第 {index + 1} 段</option>
                  ))}
                </select>
              </label>
            )}
          </div>
        )}
      </div>
      {loading ? (
        <p className="detail-empty-inline" role="status">正在载入媒体信息…</p>
      ) : error ? (
        <div className="detail-timeline-status" role="status">
          <span>无法载入媒体信息。</span>
          <button type="button" className="btn btn--ghost" onClick={onRetry}>重试</button>
        </div>
      ) : !asset || !version || !source ? (
        <p className="detail-empty-inline">暂无可用的媒体信息</p>
      ) : (
        <DetailMediaTimeline
          key={`${itemId}:${version.id}:${asset.id}:${source.partIndex ?? ''}`}
          itemId={itemId}
          versionId={version.id}
          asset={asset}
          partIndex={source.partIndex}
          fallbackArtworkUrl={artworkUrl}
        />
      )}
    </section>
  );
}
