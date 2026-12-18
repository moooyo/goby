import { useRef, useState } from 'react';
import { useQuery } from '@goby/shared/queryCache';
import { Icon } from '../../components/Icons';
import { ExternalPlayback, type ExternalPlaybackHandle } from '../../components/ExternalPlayback';
import { api, type ItemDetail, type ItemSummary, type MediaAsset, type MediaStream, type MediaVersion } from '../../lib/api.ts';
import { detailQualityCaps, detailTrackVersion, finishTimeEstimate, overviewPeople, type DetailPlaybackSelection } from '../../lib/detailPlaybackSelection.ts';
import { availableExternalPlayers, readExternalPlayer, type ExternalPlayerId } from '../../lib/externalPlayback.ts';
import { formatBitrateBps, formatDurationMs, formatEpisodeCode, progressPercent } from '../../lib/format.ts';
import { formatFileSize } from '../../lib/preferences.ts';
import { formatQualityLabel } from '../../lib/quality.ts';
import { formatVersionOptionLabel } from '../../lib/upNext.ts';
import { automaticPlaybackAsset } from './detailHelpers.ts';
import { DetailListPicker } from './DetailListPicker.tsx';
import { DetailPlaybackMenu, type DetailPlaybackOption } from './DetailPlaybackMenu.tsx';

const kindNames: Record<ItemSummary['kind'], string> = {
  movie: '电影', series: '剧集', season: '季', episode: '单集',
  album: '专辑', track: '曲目', other: '媒体',
};

const autoTrack: DetailPlaybackOption = { value: 'auto', label: '自动选择', description: '使用播放器的语言和轨道偏好' };
const supportedSubtitleCodecs = new Set(['srt', 'subrip', 'vtt', 'webvtt', 'ass', 'ssa', 'pgs', 'hdmv_pgs_subtitle', 'vobsub', 'dvdsub', 'dvd_subtitle']);

function streamOption(stream: MediaStream): DetailPlaybackOption {
  const label = stream.title || stream.language?.toUpperCase() || `轨道 ${stream.stream_index}`;
  return {
    value: String(stream.stream_index), label,
    description: [stream.codec.toUpperCase(), stream.channels ? `${stream.channels} 声道` : '', stream.is_external ? '外挂' : '', stream.is_forced ? '强制' : '', stream.is_default ? '默认' : ''].filter(Boolean).join(' · '),
  };
}

function videoDescription(asset: MediaAsset | undefined): string {
  const video = asset?.streams?.find(({ kind }) => kind === 'video');
  return [video?.height ? `${video.height}p` : '', video?.dv_profile ? 'Dolby Vision' :
    video?.color_transfer === 'smpte2084' ? 'HDR' : video?.color_transfer === 'arib-std-b67' ? 'HLG' : '', formatBitrateBps(asset?.bitrate_bps)].filter(Boolean).join(' · ');
}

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
  allowTranscode: boolean;
  busyAction: boolean;
  onBusyChange: (busy: boolean) => void;
  showListPicker: boolean;
  onToggleListPicker: () => void;
  onCloseListPicker: () => void;
  onPlayItem: (itemId: number, restart?: boolean, initialPlayback?: DetailPlaybackSelection) => void;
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
  seasonCount, nextEpisodeToPlay, episodesPending, allowDownload, allowTranscode, busyAction, onBusyChange, showListPicker,
  onToggleListPicker, onCloseListPicker, onPlayItem, onPlayTracks, onEnqueueTrack,
  onToggleWatched, onToggleFavorite, onDownloadAsset, onNotify,
}: DetailHeroSectionProps) {
  const isEpisodeContainer = detail.kind === 'series' || detail.kind === 'season';
  const isTrack = detail.kind === 'track';
  const playAlbum = detail.kind === 'album' && albumTracks.length > 0 && onPlayTracks;
  const target = nextEpisodeToPlay ?? (canPlayItem ? detail : undefined);
  const overviewEpisode = useQuery(nextEpisodeToPlay ? (['item', nextEpisodeToPlay.id] as const) : null,
    (signal) => api.getItem(nextEpisodeToPlay!.id, signal), { staleTimeMs: 30_000 });
  const source = nextEpisodeToPlay ? overviewEpisode.data : detail;
  const sourceAsset = nextEpisodeToPlay ? source && automaticPlaybackAsset(source) : asset;
  const sourceVersionId = detailTrackVersion(selectedVersion ? [selectedVersion] : source?.versions, sourceAsset);
  const resumeMs = target && !target.user_state.watched ? target.user_state.position_ms : 0;
  const progress = target && resumeMs > 0 ? progressPercent(target) : 0;
  const finish = target && !isTrack ? finishTimeEstimate(source?.duration_ms || target.duration_ms || sourceAsset?.duration_ms || 0, resumeMs) : '';
  const { directors, actors } = overviewPeople(detail);
  const capabilities = useQuery(target && !isTrack && allowTranscode ? 'playback-capabilities' : null,
    (signal) => api.getPlaybackCapabilities(signal), { staleTimeMs: 60_000 });
  const qualityCaps = detailQualityCaps(sourceVersionId ? sourceAsset : undefined, capabilities.data);
  const originalVideo = videoDescription(sourceAsset);
  const [baseTracks, setBaseTracks] = useState<{ assetId?: number; itemId?: number; audio?: string; subtitle?: string; quality?: string }>({});
  const selection = baseTracks.assetId === sourceAsset?.id && baseTracks.itemId === target?.id ? baseTracks : {};
  const setSelection = (key: 'audio' | 'subtitle' | 'quality', value: string) =>
    setBaseTracks({ ...selection, assetId: sourceAsset?.id, itemId: target?.id, [key]: value });
  const externalPlayback = useRef<ExternalPlaybackHandle>(null);
  const availableExternal = allowDownload && target && sourceAsset && !isTrack ? availableExternalPlayers() : [];
  const [preferredPlayer, setPreferredPlayer] = useState<ExternalPlayerId | 'goby'>(() => {
    const stored = readExternalPlayer();
    return stored === 'manual' ? 'goby' : stored;
  });
  const selectedExternal = availableExternal.find(({ id }) => id === preferredPlayer);
  const audioTracks = sourceVersionId ? (sourceAsset?.streams ?? []).filter(({ kind }) => kind === 'audio') : [];
  const subtitleTracks = sourceVersionId ? (sourceAsset?.streams ?? []).filter(({ kind, codec }) => kind === 'subtitle' && supportedSubtitleCodecs.has(codec.toLowerCase())) : [];
  const quality = qualityCaps.find(({ id }) => id === selection.quality);
  const audio = audioTracks.find(({ stream_index }) => String(stream_index) === selection.audio)?.stream_index;
  const subtitle = selection.subtitle === '-1' ? -1 : subtitleTracks.find(({ stream_index }) => String(stream_index) === selection.subtitle)?.stream_index;
  const chosenPlayback: DetailPlaybackSelection = {
    ...(audio !== undefined || (subtitle !== undefined && subtitle >= 0) || quality ? { versionId: sourceVersionId } : {}),
    ...(audio !== undefined ? { audioIndex: audio } : {}),
    ...(subtitle !== undefined ? { subtitleIndex: subtitle } : {}),
    ...(selection.quality === 'auto' ? { qualityCap: null } : quality ? { qualityCap: quality } : {}),
  };
  const episodeLabel = nextEpisodeToPlay
    ? formatEpisodeCode(nextEpisodeToPlay.group_num, nextEpisodeToPlay.item_num) || nextEpisodeToPlay.title
    : '';
  const playLabel = playAlbum ? '播放专辑' : `${selectedExternal ? `${selectedExternal.label} · 播放` : resumeMs > 0 ? '继续播放' : '播放'}${episodeLabel ? ` ${episodeLabel}` : isTrack ? '曲目' : ''}`;
  const unavailable = isEpisodeContainer && !nextEpisodeToPlay && !episodesPending
    ? '暂无可播放剧集'
    : !target && (isTrack || detail.kind === 'movie' || detail.kind === 'episode' || detail.kind === 'other')
      ? '暂无可播放片源'
      : null;

  function play() {
    if (playAlbum) playAlbum(albumTracks, 0);
    else if (isTrack && onPlayTracks) onPlayTracks([detail], 0);
    else if (target && selectedExternal) externalPlayback.current?.open(selectedExternal.id, document.activeElement as HTMLElement | null);
    else if (target) onPlayItem(target.id, false, chosenPlayback);
  }

  return (
    <section className="detail-overview-page">
      <div className="detail-play-slot">
        {(target || playAlbum) && (
          <DetailPlayDisc
            label={playLabel}
            progress={progress}
            onPlay={play}
            onRestart={target && !isTrack && !selectedExternal && resumeMs > 0
              ? () => onPlayItem(target.id, true, chosenPlayback) : undefined}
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
          {finish && <span className="detail-finish">预计 {finish} 结束</span>}
        </div>
        {detail.tagline && <p className="detail-tagline">{detail.tagline}</p>}
        {detail.overview && <p className="detail-overview-description">{detail.overview}</p>}
        {(directors || actors) && <p className="detail-credit-line">{[directors && `导演 ${directors}`, actors && `主演 ${actors}`].filter(Boolean).join('　·　')}</p>}
        <div className="detail-actions">
          {unavailable && <span className="detail-unavailable">{unavailable}</span>}
          {target && !isTrack && <>
            <DetailPlaybackMenu label="画质" value={selection.quality ?? 'auto'} onChange={(value) => setSelection('quality', value)}
              options={[
                { value: 'auto', label: originalVideo ? `原画优先 · ${originalVideo}` : '原画优先', description: '根据浏览器能力自动匹配，保留原始画质优先' },
                ...qualityCaps.map((cap) => ({ value: cap.id, label: formatQualityLabel(cap.height, cap.bitrateBps), description: '限制播放画质，按需转码' })),
              ]} />
            <DetailPlaybackMenu label="音轨" value={selection.audio ?? 'auto'} onChange={(value) => setSelection('audio', value)}
              options={[sourceVersionId ? autoTrack : { ...autoTrack, description: '轨道只能在播放时按当前片段选择' }, ...audioTracks.map(streamOption)]} />
            <DetailPlaybackMenu label="字幕" value={selection.subtitle ?? 'auto'} onChange={(value) => setSelection('subtitle', value)}
              options={[autoTrack, { value: '-1', label: '关闭', description: '本次播放不显示字幕' }, ...subtitleTracks.map(streamOption)]} />
            <DetailPlaybackMenu label="播放器" value={selectedExternal?.id ?? 'goby'} onChange={(value) => setPreferredPlayer(value as ExternalPlayerId | 'goby')}
              options={[
                { value: 'goby', label: '内置播放器', description: '网页内播放，支持进度同步与字幕样式' },
                ...availableExternal.map(({ id, label }) => ({ value: id, label, description: '原文件 · 另行确认 · 不同步观看进度' })),
              ]} />
          </>}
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
            </>
          )}
          {availableExternal.length > 0 && target && sourceAsset && (
            <ExternalPlayback ref={externalPlayback} key={sourceAsset.id} itemId={target.id} assetId={sourceAsset.id} />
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
