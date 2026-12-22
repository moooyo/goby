import { useRef, useState } from 'react';
import { useQuery } from '@goby/shared/queryCache';
import { Icon } from '../../components/Icons';
import { ExternalPlayback, type ExternalPlaybackHandle } from '../../components/ExternalPlayback';
import { api, type ItemDetail, type ItemSummary, type MediaAsset, type MediaStream, type MediaVersion } from '../../lib/api.ts';
import { detailQualityCaps, detailTrackVersion, finishTimeEstimate, overviewPeople, type DetailPlaybackSelection } from '../../lib/detailPlaybackSelection.ts';
import { availableExternalPlayers, readExternalPlayer, type ExternalPlayerId } from '../../lib/externalPlayback.ts';
import { formatBitrateBps, progressPercent } from '../../lib/format.ts';
import { formatFileSize } from '../../lib/preferences.ts';
import { formatQualityLabel } from '../../lib/quality.ts';
import { formatVersionOptionLabel } from '../../lib/upNext.ts';
import {
  automaticPlaybackAsset,
  formatAudioChannels,
  formatAudioMark,
  formatChineseEpisodeSuffix,
  formatChineseMediaSubtitle,
  formatDurationZh,
  formatParentalCertificate,
  formatStreamPrimaryLabel,
} from './detailHelpers.ts';
import { DetailListPicker } from './DetailListPicker.tsx';
import { DetailPlaybackMenu, type DetailPlaybackOption, type PlayerBadgeId } from './DetailPlaybackMenu.tsx';

const kindNames: Record<ItemSummary['kind'], string> = {
  movie: '电影', series: '剧集', season: '季', episode: '单集',
  album: '专辑', track: '曲目', other: '媒体',
};

const supportedSubtitleCodecs = new Set(['srt', 'subrip', 'vtt', 'webvtt', 'ass', 'ssa', 'pgs', 'hdmv_pgs_subtitle', 'vobsub', 'dvdsub', 'dvd_subtitle']);

const externalPlayerDescriptions: Partial<Record<ExternalPlayerId, string>> = {
  vlc: '原文件 · 外部打开',
  iina: '直连原始文件',
  infuse: '直连原始文件',
  mpv: '需 mpv 0.41+',
  potplayer: '直连原始文件',
  mx: '直连原始文件',
  dandanplay: '原文件 · 外部打开',
};

function audioStreamOption(stream: MediaStream): DetailPlaybackOption {
  const primary = formatStreamPrimaryLabel(stream, 'audio');
  const ch = formatAudioChannels(stream.channels, stream.channel_layout, true);
  const codecPart = [stream.codec.toUpperCase(), ch].filter(Boolean).join(' ');
  const mark = formatAudioMark(stream);
  const markDesc = mark && mark.title.toUpperCase() !== stream.codec.toUpperCase() && !/^AAC|OPUS/i.test(mark.title)
    ? [mark.title, formatAudioChannels(stream.channels, stream.channel_layout)].filter(Boolean).join(' ')
    : '';
  return {
    value: String(stream.stream_index),
    label: [primary, codecPart].filter(Boolean).join(' '),
    selectedLabel: [primary, codecPart].filter(Boolean).join(' · '),
    description: markDesc || undefined,
    isDefault: Boolean(stream.is_default),
  };
}

function subtitleStreamOption(stream: MediaStream): DetailPlaybackOption {
  const primary = formatStreamPrimaryLabel(stream, 'subtitle');
  return {
    value: String(stream.stream_index),
    label: primary,
    selectedLabel: primary,
    description: [
      stream.codec.toUpperCase(),
      stream.is_external ? '外挂' : '内封',
      stream.is_forced ? '强制' : '',
    ].filter(Boolean).join(' · '),
    isDefault: Boolean(stream.is_default),
  };
}

function videoHeightTag(asset: MediaAsset | undefined): string {
  const video = asset?.streams?.find(({ kind }) => kind === 'video');
  if (!video?.height) return '';
  if (video.height >= 2100) return '4K';
  return `${video.height}p`;
}

function videoDescription(asset: MediaAsset | undefined): string {
  const video = asset?.streams?.find(({ kind }) => kind === 'video');
  return [
    video?.height ? `${video.height}p` : '',
    video?.dv_profile ? 'Dolby Vision' :
      video?.color_transfer === 'smpte2084' ? 'HDR' :
      video?.color_transfer === 'arib-std-b67' ? 'HLG' : '',
    formatBitrateBps(asset?.bitrate_bps),
  ].filter(Boolean).join(' · ');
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
  label, sublabel, progress = 0, onPlay, onRestart,
}: {
  label: string;
  sublabel?: string;
  progress?: number;
  onPlay: () => void;
  onRestart?: () => void;
}) {
  return (
    <div className="central-play">
      <div className="play-core">
        {progress > 0 && (
          <svg className="play-progress" viewBox="0 0 104 104" aria-hidden="true">
            <circle cx="52" cy="52" r="50" fill="none" stroke="rgba(255,255,255,.2)" strokeWidth={2} />
            <circle cx="52" cy="52" r="50" fill="none" stroke="currentColor" strokeWidth={3} strokeLinecap="round"
              pathLength={100} strokeDasharray={`${progress} 100`} transform="rotate(-90 52 52)" />
          </svg>
        )}
        <button type="button" className="play-disc" aria-label={label} onClick={onPlay}>
          <Icon name="play" size={36} />
        </button>
      </div>
      <div className="central-play-copy" aria-hidden="true">
        <strong>{label}</strong>
        {sublabel && <span>{sublabel}</span>}
      </div>
      {onRestart && (
        <button type="button" className="restart-button" onClick={onRestart}>
          <Icon name="replay" size={15} /> 从头播放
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
  const targetDurationMs = source?.duration_ms || target?.duration_ms || sourceAsset?.duration_ms || 0;
  const remainingMs = resumeMs > 0 && targetDurationMs > resumeMs ? targetDurationMs - resumeMs : 0;
  const finish = target && !isTrack ? finishTimeEstimate(targetDurationMs, resumeMs) : '';
  const { directors, actors } = overviewPeople(detail);
  const capabilities = useQuery(target && !isTrack && allowTranscode ? 'playback-capabilities' : null,
    (signal) => api.getPlaybackCapabilities(signal), { staleTimeMs: 60_000 });
  const qualityCaps = detailQualityCaps(sourceVersionId ? sourceAsset : undefined, capabilities.data);
  const originalHeight = videoHeightTag(sourceAsset);
  const originalVideo = videoDescription(sourceAsset);
  const [baseTracks, setBaseTracks] = useState<{ assetId?: number; itemId?: number; audio?: string; subtitle?: string; quality?: string }>({});
  const selection = baseTracks.assetId === sourceAsset?.id && baseTracks.itemId === target?.id ? baseTracks : {};
  const setSelection = (key: 'audio' | 'subtitle' | 'quality', value: string) =>
    setBaseTracks({ ...selection, assetId: sourceAsset?.id, itemId: target?.id, [key]: value });
  const externalPlayback = useRef<ExternalPlaybackHandle>(null);
  const [copyingLink, setCopyingLink] = useState(false);
  const availableExternal = allowDownload && target && sourceAsset && !isTrack
    ? availableExternalPlayers().filter(({ id }) => id !== 'manual')
    : [];
  const [preferredPlayer, setPreferredPlayer] = useState<ExternalPlayerId | 'goby'>(() => {
    const stored = readExternalPlayer();
    return stored === 'manual' ? 'goby' : stored;
  });
  const selectedExternal = availableExternal.find(({ id }) => id === preferredPlayer);
  const audioTracks = sourceVersionId ? (sourceAsset?.streams ?? []).filter(({ kind }) => kind === 'audio') : [];
  const subtitleTracks = sourceVersionId
    ? (sourceAsset?.streams ?? []).filter(({ kind, codec }) => kind === 'subtitle' && supportedSubtitleCodecs.has(codec.toLowerCase()))
    : [];
  const quality = qualityCaps.find(({ id }) => id === selection.quality);
  const audio = audioTracks.find(({ stream_index }) => String(stream_index) === selection.audio)?.stream_index;
  const subtitle = selection.subtitle === '-1' ? -1 : subtitleTracks.find(({ stream_index }) => String(stream_index) === selection.subtitle)?.stream_index;
  const chosenPlayback: DetailPlaybackSelection = {
    ...(audio !== undefined || (subtitle !== undefined && subtitle >= 0) || quality ? { versionId: sourceVersionId } : {}),
    ...(audio !== undefined ? { audioIndex: audio } : {}),
    ...(subtitle !== undefined ? { subtitleIndex: subtitle } : {}),
    ...(selection.quality === 'auto' ? { qualityCap: null } : quality ? { qualityCap: quality } : {}),
  };

  const epSuffix = nextEpisodeToPlay ? formatChineseEpisodeSuffix(nextEpisodeToPlay) : '';
  const playLabel = playAlbum
    ? '播放专辑'
    : selectedExternal
      ? `${selectedExternal.label} · 播放${epSuffix}`
      : isTrack
        ? '播放曲目'
        : `${resumeMs > 0 ? '继续播放' : '播放'}${epSuffix}`;
  const playSublabel = resumeMs > 0 && !playAlbum && !isTrack
    ? (remainingMs > 0 ? `剩余 ${formatDurationZh(remainingMs)}` : progress > 0 ? `已看 ${Math.round(progress)}%` : undefined)
    : undefined;
  const unavailable = isEpisodeContainer && !nextEpisodeToPlay && !episodesPending
    ? '暂无可播放剧集'
    : detail.kind === 'album' && !episodesPending && albumTracks.length === 0
      ? '暂无可播放曲目'
      : !target && (isTrack || detail.kind === 'movie' || detail.kind === 'episode' || detail.kind === 'other')
        ? '暂无可播放片源'
        : null;

  const certificate = formatParentalCertificate(detail.parental_rating, detail.kind);
  const defaultAudio = audioTracks.find((stream) => stream.is_default) ?? audioTracks[0];
  const defaultAudioSummary = defaultAudio ? audioStreamOption(defaultAudio).selectedLabel : undefined;
  const defaultSubtitle = subtitleTracks.find((stream) => stream.is_default);
  const defaultSubtitleSummary = defaultSubtitle ? formatStreamPrimaryLabel(defaultSubtitle, 'subtitle') : undefined;

  async function copyStreamLink(closeMenu: () => void) {
    if (!target || !sourceAsset || copyingLink) return;
    setCopyingLink(true);
    try {
      const ticket = await api.getItemDownloadUrl(target.id, { asset_id: sourceAsset.id });
      if (!ticket.playback_url) throw new Error('未能生成串流链接。');
      const url = new URL(api.resolveMediaUrl(ticket.playback_url), window.location.origin);
      if (!/^\/media\/v1\/assets\/[1-9]\d*\/direct$/.test(url.pathname) || !url.searchParams.get('ticket')) {
        throw new Error('串流链接无效。');
      }
      await navigator.clipboard.writeText(url.href);
      closeMenu();
      onNotify('串流链接已复制');
    } catch (err) {
      onNotify(err instanceof Error ? err.message : '无法复制串流链接。');
    } finally {
      setCopyingLink(false);
    }
  }

  function play() {
    if (playAlbum) playAlbum(albumTracks, 0);
    else if (isTrack && onPlayTracks) onPlayTracks([detail], 0);
    else if (target && selectedExternal) externalPlayback.current?.open(selectedExternal.id, document.activeElement as HTMLElement | null);
    else if (target) onPlayItem(target.id, false, chosenPlayback);
  }

  const versionOptions: DetailPlaybackOption[] = versions.length > 1
    ? [
        { value: '', label: '自动选择', selectedLabel: '自动选择', description: '优先使用默认片源版本', isDefault: true },
        ...versions.map((version) => {
          const label = formatVersionOptionLabel(version);
          return {
            value: String(version.id),
            label,
            selectedLabel: version.label || label,
            isDefault: version.is_default,
          };
        }),
      ]
    : [];

  return (
    <section className="detail-overview-page" aria-label="概览">
      {(target || playAlbum) && (
        <DetailPlayDisc
          label={playLabel}
          sublabel={playSublabel}
          progress={progress}
          onPlay={play}
          onRestart={target && !isTrack && !selectedExternal && resumeMs > 0
            ? () => onPlayItem(target.id, true, chosenPlayback) : undefined}
        />
      )}
      <div className="detail-overview-info">
        <div className="detail-kicker">
          <strong>{kindNames[detail.kind]}</strong>
          {!!detail.genres?.length && (
            <>
              <i aria-hidden="true" />
              <span>{detail.genres.join(' / ')}</span>
            </>
          )}
        </div>
        <h1>{detail.title}</h1>
        <div className="detail-meta">
          {detail.community_rating != null && (
            <span className="detail-rating">
              <Icon name="star" size={17} />
              {detail.community_rating.toFixed(1)}
            </span>
          )}
          {!!detail.release_year && <span>{detail.release_year}</span>}
          {detail.kind === 'episode' && (detail.group_num || detail.item_num) && (
            <span>{formatChineseMediaSubtitle({ group_num: detail.group_num, item_num: detail.item_num, title: '' })}</span>
          )}
          {seasonCount > 0 && <span>{seasonCount} 季</span>}
          {!isEpisodeContainer && !!detail.duration_ms && <span>{formatDurationZh(detail.duration_ms)}</span>}
          {certificate && <span className="detail-certificate">{certificate}</span>}
          {finish && <span className="detail-finish">预计 {finish} 结束</span>}
        </div>
        {detail.overview && <p className="detail-overview-description">{detail.overview}</p>}
        {(directors || actors) && (
          <p className="detail-credit-line">
            {[directors && `导演 ${directors}`, actors && `主演 ${actors}`].filter(Boolean).join('　·　')}
          </p>
        )}
        <div className="detail-actions">
          {unavailable && (
            <div className="detail-unavailable" role="status">
              <Icon name="clock" size={20} strokeWidth={1.8} />
              <strong>{unavailable}</strong>
            </div>
          )}
          {target && !isTrack && (
            <>
              <DetailPlaybackMenu label="画质" value={selection.quality ?? 'auto'} onChange={(value) => setSelection('quality', value)}
                options={[
                  {
                    value: 'auto',
                    label: '原画',
                    selectedLabel: originalHeight ? `原画 · ${originalHeight}` : '原画',
                    description: originalVideo || '不转码',
                    isDefault: true,
                  },
                  ...qualityCaps.map((cap) => ({
                    value: cap.id,
                    label: `${cap.height}p`,
                    selectedLabel: formatQualityLabel(cap.height, cap.bitrateBps),
                    description: [formatBitrateBps(cap.bitrateBps), '服务器转码'].filter(Boolean).join(' · '),
                  })),
                ]} />
              <DetailPlaybackMenu label="音轨" value={selection.audio ?? 'auto'} onChange={(value) => setSelection('audio', value)}
                options={[
                  {
                    value: 'auto',
                    label: '自动选择',
                    selectedLabel: defaultAudioSummary || '自动选择',
                    description: sourceVersionId ? '使用播放器语言与轨道偏好' : '播放时按当前片段选择',
                    isDefault: !audioTracks.some((stream) => stream.is_default),
                  },
                  ...audioTracks.map(audioStreamOption),
                ]} />
              <DetailPlaybackMenu label="字幕" value={selection.subtitle ?? 'auto'} onChange={(value) => setSelection('subtitle', value)}
                options={[
                  {
                    value: 'auto',
                    label: '自动选择',
                    selectedLabel: defaultSubtitleSummary || '自动选择',
                    description: '按播放器字幕偏好自动选择',
                    isDefault: !defaultSubtitle,
                  },
                  { value: '-1', label: '关闭', selectedLabel: '关闭' },
                  ...subtitleTracks.map(subtitleStreamOption),
                ]} />
              <DetailPlaybackMenu label="播放器" value={selectedExternal?.id ?? 'goby'}
                onChange={(value) => setPreferredPlayer(value as ExternalPlayerId | 'goby')}
                options={[
                  { value: 'goby', label: '内置播放器', selectedLabel: '内置播放器', description: '网页内播放', isDefault: true, playerBadge: 'goby' },
                  ...availableExternal.map(({ id, label }) => ({
                    value: id,
                    label,
                    selectedLabel: label,
                    description: externalPlayerDescriptions[id] || '原文件 · 外部打开',
                    playerBadge: id as PlayerBadgeId,
                  })),
                ]}
                footer={allowDownload && sourceAsset ? (closeMenu) => (
                  <button type="button" className="detail-copy-link" disabled={copyingLink}
                    onClick={() => void copyStreamLink(closeMenu)}>
                    <span className="detail-player-icon" aria-hidden="true">
                      <svg width="17" height="17" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth={2} strokeLinecap="round" strokeLinejoin="round">
                        <rect x="8" y="8" width="13" height="13" rx="2" />
                        <path d="M16 8V3H3v13h5" />
                      </svg>
                    </span>
                    {copyingLink ? '正在生成链接…' : '复制串流链接'}
                  </button>
                ) : undefined} />
              {versionOptions.length > 0 && (
                <DetailPlaybackMenu label="版本" value={selectedVersion ? String(selectedVersion.id) : ''}
                  onChange={(value) => onSelectVersionId(value ? Number(value) : null)}
                  options={versionOptions} />
              )}
              <span className="detail-actions-divider" aria-hidden="true" />
            </>
          )}
          <button type="button" className="detail-setting" disabled={busyAction}
            aria-label={detail.user_state.favorite ? '取消收藏' : '收藏'}
            aria-pressed={detail.user_state.favorite} onClick={onToggleFavorite}>
            <span className="detail-setting-label">收藏</span>
            <span className={`detail-action-icon${detail.user_state.favorite ? ' is-selected' : ''}`}>
              <Icon name={detail.user_state.favorite ? 'heartFilled' : 'heart'} size={20} />
            </span>
          </button>
          <button type="button" className="detail-setting" disabled={busyAction}
            aria-label={detail.user_state.watched ? '标记为未看' : '标记为已看'}
            aria-pressed={detail.user_state.watched} onClick={onToggleWatched}>
            <span className="detail-setting-label">看过</span>
            <span className={`detail-action-icon${detail.user_state.watched ? ' is-selected' : ''}`}>
              <Icon name="check" size={20} />
            </span>
          </button>
          <div className="detail-list-anchor">
            <button type="button" className="detail-setting" disabled={busyAction}
              data-list-picker-toggle=""
              aria-label="加入片单" aria-expanded={showListPicker} onClick={onToggleListPicker}>
              <span className="detail-setting-label">片单</span>
              <span className={`detail-action-icon${showListPicker ? ' is-selected' : ''}`}>
                <Icon name="plus" size={20} />
              </span>
            </button>
            {showListPicker && (
              <DetailListPicker itemId={detail.id} busyAction={busyAction} onBusyChange={onBusyChange}
                onClose={onCloseListPicker} onNotify={onNotify} />
            )}
          </div>
          {isTrack && onEnqueueTrack && (
            <button type="button" className="detail-setting" aria-label="加入队列" onClick={() => onEnqueueTrack(detail)}>
              <span className="detail-setting-label">队列</span>
              <span className="detail-action-icon"><Icon name="plus" size={20} /></span>
            </button>
          )}
          {allowDownload && canPlayItem && asset && (
            <button type="button" className="detail-setting" disabled={busyAction}
              aria-label={`下载原文件${asset.file_size ? `（${formatFileSize(asset.file_size)}）` : ''}`}
              title={asset.file_size ? `下载原文件 · ${formatFileSize(asset.file_size)}` : '下载原文件'}
              onClick={() => onDownloadAsset(asset.id)}>
              <span className="detail-setting-label">下载</span>
              <span className="detail-action-icon"><Icon name="download" size={20} /></span>
            </button>
          )}
          {availableExternal.length > 0 && target && sourceAsset && (
            <ExternalPlayback ref={externalPlayback} key={sourceAsset.id} itemId={target.id} assetId={sourceAsset.id} />
          )}
        </div>
      </div>
    </section>
  );
}
