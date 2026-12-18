import { useEffect, useId, useRef, useState, type KeyboardEvent } from 'react';
import { DetailRailControls, useDetailRail } from './DetailRailControls.tsx';
import { Icon } from '../../components/Icons';
import { api, type EntityCredit, type ItemSummary, type MediaVersion, type MediaStream } from '../../lib/api.ts';
import { DetailMediaTimeline } from './DetailMediaTimeline.tsx';
import { timelineSources } from './mediaTimelineData.ts';
import { formatBitrateBps, formatDurationMs, formatEpisodeCode, progressPercent } from '../../lib/format.ts';
import { formatFileSize } from '../../lib/preferences.ts';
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
  onFocusEpisode: (episodeId: number) => void;
  onResetEpisode: () => void;
  onOpenItem: (item: ItemSummary) => void;
  onPlayItem: (itemId: number, restart?: boolean) => void;
}

export function DetailEpisodesSection({
  title, seasons, selectedSeasonId, onSelectSeason, episodes, focusedEpisode, episodeOverview,
  onFocusEpisode, onResetEpisode, onOpenItem, onPlayItem,
}: DetailEpisodesSectionProps) {
  const hoverTimer = useRef<number | undefined>(undefined);

  function cancelHover() {
    window.clearTimeout(hoverTimer.current);
    hoverTimer.current = undefined;
  }

  useEffect(() => () => window.clearTimeout(hoverTimer.current), [selectedSeasonId]);

  function focusEpisode(episodeId: number) {
    cancelHover();
    onFocusEpisode(episodeId);
  }

  function handleRailKey(event: KeyboardEvent<HTMLDivElement>) {
    if (event.key === 'Escape') {
      cancelHover();
      onResetEpisode();
      return;
    }
    if (event.key !== 'ArrowLeft' && event.key !== 'ArrowRight') return;
    const buttons = Array.from(event.currentTarget.querySelectorAll<HTMLButtonElement>('.detail-episode-picture'));
    const card = (event.target as HTMLElement).closest('.detail-episode-card');
    if (!card) return;
    const index = buttons.findIndex((button) => card.contains(button));
    if (index < 0) return;
    event.preventDefault();
    buttons[index + (event.key === 'ArrowRight' ? 1 : -1)]?.focus();
  }

  return (
    <section className="detail-episodes-page">
      <div className="detail-play-slot">
        {focusedEpisode && (
          <DetailPlayDisc
            label={`${focusedEpisode.user_state.position_ms > 0 ? '继续播放' : '播放'} ${formatEpisodeCode(focusedEpisode.group_num, focusedEpisode.item_num) || focusedEpisode.title}`}
            progress={focusedEpisode.user_state.position_ms > 0 ? progressPercent(focusedEpisode) : 0}
            onPlay={() => onPlayItem(focusedEpisode.id, false)}
          />
        )}
      </div>
      <div className="detail-episodes-content">
        {focusedEpisode && <EpisodeInformation title={title} episode={focusedEpisode} overview={episodeOverview} />}
        <div className="detail-episode-browser">
          <div className="detail-episode-browser-header">
            <div className="detail-secondary-heading">
              <h2>剧集</h2>
              <span>{episodes.length} 集</span>
            </div>
            {seasons.length > 0 && (
              <div className="season-tabs" role="group" aria-label="选择季">
                {seasons.map((season) => (
                  <button key={season.id} type="button" className={`season-tab${selectedSeasonId === season.id ? ' is-active' : ''}`}
                    aria-pressed={selectedSeasonId === season.id} onClick={() => { cancelHover(); onSelectSeason(season.id); }}>
                    {season.title || `第 ${season.group_num ?? ''} 季`}
                  </button>
                ))}
              </div>
            )}
          </div>
          <div key={selectedSeasonId} className="detail-episode-rail" role="group" aria-label="剧集列表" onKeyDown={handleRailKey}>
            {episodes.map((episode, index) => {
              const progress = progressPercent(episode);
              const selected = episode.id === focusedEpisode?.id;
              return (
                <article key={episode.id} className={`detail-episode-card${selected ? ' is-current' : ''}`}
                  onPointerMove={(event) => {
                    if (selected || event.pointerType === 'touch' || hoverTimer.current !== undefined) return;
                    hoverTimer.current = window.setTimeout(() => focusEpisode(episode.id), EPISODE_HOVER_DELAY_MS);
                  }} onPointerLeave={cancelHover}
                  onFocus={(event) => { if (event.target.matches(':focus-visible')) focusEpisode(episode.id); }}>
                  <button type="button" className="detail-episode-picture" aria-label={`播放 ${episode.title}`}
                    aria-current={selected ? 'true' : undefined} onClick={() => onPlayItem(episode.id, false)}>
                    <EpisodeArtwork episode={episode} />
                    <span className="detail-episode-number" aria-hidden="true">{String(episode.item_num ?? index + 1).padStart(2, '0')}</span>
                    <span className="detail-episode-play" aria-hidden="true"><Icon name="play" size={18} /></span>
                    {progress > 0 && progress < 100 && <span className="detail-card-progress" style={{ width: `${progress}%` }} />}
                  </button>
                  <button type="button" className="detail-episode-title" aria-label={`查看 ${episode.title}`} onClick={() => onOpenItem(episode)}>
                    {episode.title}
                  </button>
                  <div className="detail-episode-status">
                    {!!episode.duration_ms && <span>{formatDurationMs(episode.duration_ms)}</span>}
                    {episode.user_state.watched ? <span>已看</span> : progress > 0 && <span>已看 {Math.round(progress)}%</span>}
                    <button type="button" className="detail-episode-preview" aria-label={`预览 ${episode.title}`}
                      aria-pressed={selected} onClick={() => focusEpisode(episode.id)}><Icon name="info" size={15} /> 预览</button>
                  </div>
                </article>
              );
            })}
          </div>
        </div>
      </div>
    </section>
  );
}

function EpisodeInformation({ title, episode, overview }: { title: string; episode: ItemSummary; overview?: string }) {
  const code = formatEpisodeCode(episode.group_num, episode.item_num);
  const progress = progressPercent(episode);
  const metadata = [
    code,
    episode.duration_ms ? formatDurationMs(episode.duration_ms) : '',
    episode.user_state.watched ? '已看过' : progress > 0 ? `已看 ${Math.round(progress)}%` : '',
  ].filter(Boolean).join(' · ');

  return (
    <div className="detail-episode-info">
      <div className="detail-episode-info__heading">
        {episode.item_num !== undefined && (
          <span className="detail-episode-info__number" aria-hidden="true">{String(episode.item_num).padStart(2, '0')}</span>
        )}
        <div>
          <p className="detail-kicker">{title}</p>
          <h3>{episode.title}</h3>
          {metadata && <p className="detail-episode-info__meta">{metadata}</p>}
        </div>
      </div>
      <p className="detail-episode-info__overview">{overview}</p>
    </div>
  );
}

function EpisodeArtwork({ episode }: { episode: ItemSummary }) {
  const [failedSrc, setFailedSrc] = useState('');
  const url = episode.backdrop_url || episode.poster_url;
  const src = url ? api.resolveMediaUrl(url) : '';
  return src && src !== failedSrc ? (
    <img src={src} alt="" loading="lazy" onError={() => setFailedSrc(src)} />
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
    <section className="shelf detail-track-shelf">
      <div className="shelf__header"><h2>曲目</h2></div>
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
              {!!track.duration_ms && <span className="episode-row__bottom">{formatDurationMs(track.duration_ms)}</span>}
            </button>
            {onEnqueueTrack && <button type="button" className="btn btn--ghost" onClick={() => onEnqueueTrack(track)}>加入队列</button>}
          </div>
        ))}
      </div>
    </section>
  );
}

const creditRoles: Record<string, string> = {
  director: '导演', actor: '演员', writer: '编剧', producer: '制片人',
  composer: '作曲', screenplay: '编剧', author: '原作者',
};

export function DetailCreditsShelf({ people }: { people: EntityCredit[] }) {
  const railId = useId();
  const { rail, edges, move, updateEdges } = useDetailRail(people.length);
  return (
    <section aria-label="演职员">
      <div className="detail-secondary-heading">
        <h2>演职员</h2>
        <DetailRailControls id={railId} previousLabel="上一组演职员" nextLabel="下一组演职员" edges={edges} move={move} />
      </div>
      <div id={railId} ref={rail} className="detail-cast-rail" onScroll={updateEdges}>
        {people.map((person) => (
          <article key={`${person.entity_id}-${person.sort_order}`} className="detail-person">
            <div className="detail-person-avatar" aria-hidden="true">
              {Array.from(person.name)[0]}
              {person.image_url && <img src={api.resolveMediaUrl(person.image_url)} alt="" loading="lazy" onError={(event) => { event.currentTarget.hidden = true; }} />}
            </div>
            <strong>{person.name}</strong>
            {(person.character_name || person.role) && <span>{person.character_name || creditRoles[person.role?.toLowerCase() ?? ''] || person.role}</span>}
          </article>
        ))}
      </div>
    </section>
  );
}

function describeVideo(stream: MediaStream) {
  return [
    stream.codec.toUpperCase(),
    stream.width && stream.height ? `${stream.width}×${stream.height}` : '',
    stream.bit_depth ? `${stream.bit_depth}-bit` : '',
    stream.dv_profile ? `Dolby Vision P${stream.dv_profile}`
      : stream.color_transfer === 'smpte2084' ? 'HDR (PQ)'
      : stream.color_transfer === 'arib-std-b67' ? 'HDR (HLG)' : '',
  ].filter(Boolean).join(' · ');
}

export function DetailMediaSection({ itemId, version, episode, loading, error, onRetry }: {
  itemId: number;
  version: MediaVersion | undefined;
  episode?: ItemSummary;
  loading?: boolean;
  error?: boolean;
  onRetry: () => void;
}) {
  const [part, setPart] = useState(0);
  const sources = timelineSources(version);
  const source = sources[part] ?? sources[0];
  const asset = source?.asset;
  const video = asset?.streams?.find((stream) => stream.kind === 'video');
  const audio = asset?.streams?.filter((stream) => stream.kind === 'audio') ?? [];
  const subtitles = asset?.streams?.filter((stream) => stream.kind === 'subtitle') ?? [];
  return (
    <section className="detail-secondary-content">
      <div className="detail-secondary-heading">
        <h2>媒体信息</h2>
        {episode && <span>{[formatEpisodeCode(episode.group_num, episode.item_num), episode.title].filter(Boolean).join(' · ')}</span>}
      </div>
      {loading ? <p className="muted" role="status">正在载入媒体信息…</p>
        : error ? <div role="status">无法载入媒体信息。 <button type="button" className="btn btn--ghost" onClick={onRetry}>重试</button></div>
        : !asset || !version || !source ? <p className="detail-unavailable">暂无可用的媒体信息</p> : (
          <>
          {sources.length > 1 && <label className="detail-media-parts">媒体片段
            <select value={sources[part] ? part : 0} onChange={(event) => setPart(Number(event.currentTarget.value))}>
              {sources.map((entry, index) => <option value={index} key={`${entry.asset.id}:${entry.partIndex ?? index}`}>第 {index + 1} 段</option>)}
            </select>
          </label>}
          <dl className="detail-media-specs">
            {asset.container && <div><dt>封装格式</dt><dd>{asset.container.toUpperCase()}</dd></div>}
            {video && <div><dt>视频</dt><dd>{describeVideo(video)}</dd></div>}
            {asset.bitrate_bps > 0 && <div><dt>码率</dt><dd>{formatBitrateBps(asset.bitrate_bps)}</dd></div>}
            {asset.file_size > 0 && <div><dt>大小</dt><dd>{formatFileSize(asset.file_size)}</dd></div>}
            {audio.length > 0 && <div><dt>音轨</dt><dd>{audio.map((stream) => (
              <span key={stream.stream_index}>{[stream.title || stream.language?.toUpperCase(), stream.codec.toUpperCase(), stream.channels ? `${stream.channels}ch` : ''].filter(Boolean).join(' · ')}</span>
            ))}</dd></div>}
            {subtitles.length > 0 && <div><dt>字幕</dt><dd>{subtitles.map((stream) => (
              <span key={stream.stream_index}>{[stream.title || stream.language?.toUpperCase(), stream.codec.toUpperCase()].filter(Boolean).join(' · ')}</span>
            ))}</dd></div>}
          </dl>
          <DetailMediaTimeline key={`${itemId}:${version.id}:${asset.id}:${source.partIndex ?? ''}`} itemId={itemId}
            versionId={version.id} asset={asset} partIndex={source.partIndex} />
          </>
        )}
    </section>
  );
}
