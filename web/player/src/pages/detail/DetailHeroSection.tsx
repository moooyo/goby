import { Icon } from '../../components/Icons';
import { ExternalPlayback } from '../../components/ExternalPlayback';
import type { ItemDetail, ItemSummary, MediaAsset, MediaVersion } from '../../lib/api.ts';
import { formatDurationMs, formatEpisodeCode, progressPercent } from '../../lib/format.ts';
import { formatFileSize } from '../../lib/preferences.ts';
import { formatVersionOptionLabel } from '../../lib/upNext.ts';
import { DetailListPicker } from './DetailListPicker.tsx';

const kindNames: Record<ItemSummary['kind'], string> = {
  movie: '电影', series: '剧集', season: '季', episode: '单集',
  album: '专辑', track: '曲目', other: '媒体',
};

export interface DetailHeroSectionProps {
  detail: ItemDetail;
  canPlayItem: boolean;
  versions: MediaVersion[];
  selectedVersion: MediaVersion | undefined;
  onSelectVersionId: (versionId: number | null) => void;
  asset: MediaAsset | undefined;
  albumTracks: ItemSummary[];
  seasonCount: number;
  nextEpisodeToPlay: ItemSummary | undefined;
  episodesPending: boolean;
  allowDownload: boolean;
  busyAction: boolean;
  onBusyChange: (busy: boolean) => void;
  showListPicker: boolean;
  onToggleListPicker: () => void;
  onCloseListPicker: () => void;
  onPlayItem: (itemId: number, restart?: boolean) => void;
  onPlayTracks?: (tracks: readonly ItemSummary[], startIndex?: number) => void;
  onEnqueueTrack?: (track: ItemSummary) => void;
  onToggleWatched: () => void;
  onToggleFavorite: () => void;
  onDownloadAsset: (assetId?: number) => void;
  onNotify: (message: string) => void;
}

export function DetailPlayDisc({
  label, progress = 0, onPlay, onRestart,
}: {
  label: string;
  progress?: number;
  onPlay: () => void;
  onRestart?: () => void;
}) {
  return (
    <div className="central-play">
      <div className="play-core">
        <button type="button" className="play-disc" aria-label={label} onClick={onPlay}>
          <Icon name="play" size={36} />
        </button>
        {progress > 0 && (
          <svg className="play-progress" viewBox="0 0 104 104" aria-hidden="true">
            <circle cx="52" cy="52" r="50" fill="none" stroke="rgba(255,255,255,.2)" strokeWidth="3" />
            <circle cx="52" cy="52" r="50" fill="none" stroke="currentColor" strokeWidth="3" strokeLinecap="round"
              pathLength="100" strokeDasharray={`${progress} 100`} transform="rotate(-90 52 52)" />
          </svg>
        )}
      </div>
      <strong aria-hidden="true">{label}</strong>
      {onRestart && (
        <button type="button" className="detail-restart" onClick={onRestart}>
          <Icon name="restart" size={15} /> 从头播放
        </button>
      )}
    </div>
  );
}

export function DetailHeroSection({
  detail, canPlayItem, versions, selectedVersion, onSelectVersionId, asset, albumTracks,
  seasonCount, nextEpisodeToPlay, episodesPending, allowDownload, busyAction, onBusyChange, showListPicker,
  onToggleListPicker, onCloseListPicker, onPlayItem, onPlayTracks, onEnqueueTrack,
  onToggleWatched, onToggleFavorite, onDownloadAsset, onNotify,
}: DetailHeroSectionProps) {
  const isEpisodeContainer = detail.kind === 'series' || detail.kind === 'season';
  const isTrack = detail.kind === 'track';
  const playAlbum = detail.kind === 'album' && albumTracks.length > 0 && onPlayTracks;
  const target = nextEpisodeToPlay ?? (canPlayItem ? detail : undefined);
  const resumeMs = target?.user_state.position_ms ?? 0;
  const progress = target && resumeMs > 0 ? progressPercent(target) : 0;
  const episodeLabel = nextEpisodeToPlay
    ? formatEpisodeCode(nextEpisodeToPlay.group_num, nextEpisodeToPlay.item_num) || nextEpisodeToPlay.title
    : '';
  const playLabel = playAlbum ? '播放专辑' : `${resumeMs > 0 ? '继续播放' : '播放'}${episodeLabel ? ` ${episodeLabel}` : isTrack ? '曲目' : ''}`;
  const unavailable = isEpisodeContainer && !nextEpisodeToPlay && !episodesPending
    ? '暂无可播放剧集'
    : !target && (isTrack || detail.kind === 'movie' || detail.kind === 'episode' || detail.kind === 'other')
      ? '暂无可播放片源'
      : null;

  function play() {
    if (playAlbum) playAlbum(albumTracks, 0);
    else if (isTrack && onPlayTracks) onPlayTracks([detail], 0);
    else if (target) onPlayItem(target.id, false);
  }

  return (
    <section className="detail-overview-page">
      <div className="detail-play-slot">
        {(target || playAlbum) && (
          <DetailPlayDisc
            label={playLabel}
            progress={progress}
            onPlay={play}
            onRestart={target && target.id === detail.id && !isTrack && resumeMs > 0
              ? () => onPlayItem(detail.id, true) : undefined}
          />
        )}
      </div>
      <div className="detail-overview-info">
        <div className="detail-kicker">
          <strong>{kindNames[detail.kind]}</strong>
          {!!detail.genres?.length && <span>{detail.genres.join(' / ')}</span>}
        </div>
        <h1>{detail.title}</h1>
        <div className="detail-meta">
          {detail.community_rating != null && <span className="detail-rating">★ {detail.community_rating.toFixed(1)}</span>}
          {!!detail.release_year && <span>{detail.release_year}</span>}
          {detail.kind === 'episode' && <span>{formatEpisodeCode(detail.group_num, detail.item_num)}</span>}
          {seasonCount > 0 && <span>{seasonCount} 季</span>}
          {!isEpisodeContainer && !!detail.duration_ms && <span>{formatDurationMs(detail.duration_ms)}</span>}
        </div>
        {detail.tagline && <p className="detail-tagline">{detail.tagline}</p>}
        {detail.overview && <p className="detail-overview-description">{detail.overview}</p>}
        <div className="detail-actions">
          {unavailable && <span className="detail-unavailable">{unavailable}</span>}
          {versions.length > 1 && (
            <label className="detail-tool version-picker">
              <span>片源版本</span>
              <select
                className="version-picker__select"
                value={selectedVersion?.id ?? ''}
                onChange={(e) => onSelectVersionId(e.target.value ? Number(e.target.value) : null)}
              >
                <option value="">自动选择</option>
                {versions.map((version) => (
                  <option key={version.id} value={version.id}>{formatVersionOptionLabel(version)}</option>
                ))}
              </select>
            </label>
          )}
          <button type="button" className="detail-tool" disabled={busyAction}
            aria-pressed={detail.user_state.favorite} onClick={onToggleFavorite}>
            <span>收藏</span>
            <Icon name={detail.user_state.favorite ? 'heartFilled' : 'heart'} size={20} />
          </button>
          <button type="button" className="detail-tool" disabled={busyAction}
            aria-pressed={detail.user_state.watched} onClick={onToggleWatched}>
            <span>看过</span><Icon name="check" size={20} />
          </button>
          <button type="button" className="detail-tool" disabled={busyAction}
            aria-expanded={showListPicker} onClick={onToggleListPicker}>
            <span>加入片单</span><Icon name="plus" size={20} />
          </button>
          {isTrack && onEnqueueTrack && (
            <button type="button" className="detail-tool" onClick={() => onEnqueueTrack(detail)}>
              <span>加入队列</span><Icon name="plus" size={20} />
            </button>
          )}
          {allowDownload && canPlayItem && asset && (
            <>
              <button type="button" className="detail-tool" disabled={busyAction} onClick={() => onDownloadAsset(asset.id)}>
                <span>下载原文件{asset.file_size ? ` · ${formatFileSize(asset.file_size)}` : ''}</span>
                <Icon name="download" size={20} />
              </button>
              {!isTrack && <ExternalPlayback key={asset.id} itemId={detail.id} assetId={asset.id} disabled={busyAction} />}
            </>
          )}
        </div>
        {showListPicker && (
          <DetailListPicker itemId={detail.id} busyAction={busyAction} onBusyChange={onBusyChange}
            onClose={onCloseListPicker} onNotify={onNotify} />
        )}
      </div>
    </section>
  );
}
