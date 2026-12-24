import { useCallback, useEffect, useLayoutEffect, useRef, useState, type CSSProperties, type KeyboardEvent, type ReactNode } from 'react';
import { useModalFocusTrap } from '@goby/shared/modalFocusTrap';
import { useQuery } from '@goby/shared/queryCache';
import { ExternalPlayback, type ExternalPlaybackHandle } from '../../components/ExternalPlayback';
import { Icon } from '../../components/Icons';
import {
  api,
  safeResolveMediaUrl,
  type EntityCredit,
  type ItemDetail,
  type ItemSummary,
  type MediaAsset,
  type MediaStream,
  type MediaVersion,
} from '../../lib/api.ts';
import { readArtworkAccent } from '../../lib/artworkAccent.ts';
import { detailQualityCaps, detailTrackVersion, overviewPeople, type DetailPlaybackSelection } from '../../lib/detailPlaybackSelection.ts';
import { availableExternalPlayers, readExternalPlayer, type ExternalPlayerId } from '../../lib/externalPlayback.ts';
import { formatBitrateBps, progressPercent } from '../../lib/format.ts';
import { formatFileSize } from '../../lib/preferences.ts';
import { formatQualityLabel } from '../../lib/quality.ts';
import { formatVersionOptionLabel } from '../../lib/upNext.ts';
import { DetailAdminToolsSection } from './DetailAdminToolsSection.tsx';
import { DetailListPicker } from './DetailListPicker.tsx';
import type { DetailPlaybackOption, PlayerBadgeId } from './DetailPlaybackMenu.tsx';
import {
  automaticPlaybackAsset,
  formatAudioChannels,
  formatAudioMark,
  formatCharacterRole,
  formatChineseEpisodeSuffix,
  formatChineseMediaSubtitle,
  formatDurationZh,
  formatParentalCertificate,
  formatStreamPrimaryLabel,
} from './detailHelpers.ts';
import './detail-mobile.css';

const kindNames: Record<ItemSummary['kind'], string> = {
  movie: '电影', series: '剧集', season: '季', episode: '单集',
  album: '专辑', track: '曲目', other: '媒体',
};

const supportedSubtitleCodecs = new Set([
  'srt', 'subrip', 'vtt', 'webvtt', 'ass', 'ssa', 'pgs', 'hdmv_pgs_subtitle', 'vobsub', 'dvdsub', 'dvd_subtitle',
]);

const externalPlayerDescriptions: Partial<Record<ExternalPlayerId, string>> = {
  vlc: '原文件 · 外部打开',
  iina: '直连原始文件',
  infuse: '直连原始文件',
  mpv: '需 mpv 0.41+',
  potplayer: '直连原始文件',
  mx: '直连原始文件',
  dandanplay: '原文件 · 外部打开',
};

const PLAYER_BADGE_STYLE: Record<Exclude<PlayerBadgeId, 'goby'>, { bg: string; glyph: string }> = {
  vlc: { bg: '#e8730c', glyph: 'V' },
  iina: { bg: '#5552d6', glyph: 'I' },
  infuse: { bg: '#e0560f', glyph: 'In' },
  mpv: { bg: '#6b3fa0', glyph: 'm' },
  potplayer: { bg: '#c99312', glyph: 'P' },
  mx: { bg: '#1d72d8', glyph: 'MX' },
  dandanplay: { bg: '#0a8aa8', glyph: '弹' },
};

type SheetKey = 'quality' | 'audio' | 'subtitle' | 'player' | 'version';

interface SheetRow {
  key: SheetKey;
  label: string;
  value: string;
  triggerValue: string;
  options: readonly DetailPlaybackOption[];
  onChange: (value: string) => void;
  footer?: (closeSheet: () => void) => ReactNode;
}

function MobilePlayerBadge({ id }: { id: PlayerBadgeId }) {
  if (id === 'goby') {
    return (
      <span className="dm-player-icon is-native" aria-hidden="true">
        <span>G</span>
      </span>
    );
  }
  const spec = PLAYER_BADGE_STYLE[id];
  if (id === 'vlc') {
    return (
      <span className="dm-player-icon" style={{ background: spec.bg }} aria-hidden="true">
        <svg width="17" height="17" viewBox="0 0 24 24" fill="none" aria-hidden="true">
          <path d="M12 3 6.5 19h11L12 3Z" fill="#fff" />
          <path d="M8.5 13h7M9.6 9.5h4.8" stroke="#e8730c" strokeWidth="2.1" strokeLinecap="round" />
          <rect x="4.5" y="18.5" width="15" height="2.4" rx="1.2" fill="#fff" />
        </svg>
      </span>
    );
  }
  if (id === 'mpv') {
    return (
      <span className="dm-player-icon" style={{ background: spec.bg }} aria-hidden="true">
        <svg width="17" height="17" viewBox="0 0 24 24" fill="none" aria-hidden="true">
          <circle cx="12" cy="12" r="8.5" stroke="#fff" strokeWidth="2" />
          <path d="M10 8.8v6.4L15.6 12 10 8.8Z" fill="#fff" />
        </svg>
      </span>
    );
  }
  if (id === 'infuse') {
    return (
      <span className="dm-player-icon" style={{ background: spec.bg }} aria-hidden="true">
        <svg width="16" height="16" viewBox="0 0 24 24" fill="none" aria-hidden="true">
          <path d="M6.5 5.5v13l12-6.5-12-6.5Z" fill="#fff" />
        </svg>
      </span>
    );
  }
  return (
    <span className="dm-player-icon" style={{ background: spec.bg }} aria-hidden="true">
      <span>{spec.glyph}</span>
    </span>
  );
}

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

function EpisodeThumb({ episode }: { episode: ItemSummary }) {
  const [failedSrc, setFailedSrc] = useState('');
  const src = safeResolveMediaUrl(api, episode.backdrop_url || episode.poster_url) ?? '';
  return src && src !== failedSrc ? (
    <img src={src} alt="" loading="lazy" onError={() => setFailedSrc(src)} />
  ) : null;
}

function SimilarPoster({ item }: { item: ItemSummary }) {
  const [failedSrc, setFailedSrc] = useState('');
  const src = safeResolveMediaUrl(api, item.poster_url || item.backdrop_url) ?? '';
  const watched = item.user_state.watched;
  const pct = !watched && item.user_state.position_ms > 0 ? progressPercent(item) : 0;
  return (
    <span className="dm-sim-poster">
      {src && src !== failedSrc ? (
        <img src={src} alt="" loading="lazy" onError={() => setFailedSrc(src)} />
      ) : (
        <span className="dm-sim-fallback" aria-hidden="true">{item.title}</span>
      )}
      {watched && (
        <span className="dm-sim-watched" aria-label="已观看">
          <Icon name="check" size={13} strokeWidth={2.5} />
        </span>
      )}
      {pct > 0 && pct < 100 && (
        <span className="dm-sim-progress" aria-label={`已观看 ${Math.round(pct)}%`}>
          <i style={{ width: `${pct}%` }} />
        </span>
      )}
    </span>
  );
}

export interface DetailMobileViewProps {
  detail: ItemDetail;
  canPlayItem: boolean;
  versions: MediaVersion[];
  selectedVersion: MediaVersion | undefined;
  onSelectVersionId: (versionId: number | null) => void;
  asset: MediaAsset | undefined;
  adminAsset: MediaAsset | undefined;
  seasons: ItemSummary[];
  selectedSeasonId: number | null;
  onSelectSeason: (seasonId: number) => void;
  episodes: ItemSummary[];
  nextEpisodeToPlay: ItemSummary | undefined;
  tracks: ItemSummary[];
  people: EntityCredit[];
  recommendations: ItemSummary[] | undefined;
  childrenLoading: boolean;
  childrenError: boolean;
  onRetryChildren: () => void;
  allowDownload: boolean;
  allowTranscode: boolean;
  isAdmin: boolean;
  busyAction: boolean;
  onBusyChange: (busy: boolean) => void;
  showListPicker: boolean;
  onToggleListPicker: () => void;
  onCloseListPicker: () => void;
  onBack: () => void;
  onOpenItem: (item: ItemSummary) => void;
  onPlayItem: (itemId: number, restart?: boolean, initialPlayback?: DetailPlaybackSelection) => void;
  onPlayEpisode: (episode: ItemSummary) => void;
  onPlayTracks?: (tracks: readonly ItemSummary[], startIndex?: number) => void;
  onEnqueueTrack?: (track: ItemSummary) => void;
  onToggleWatched: () => void;
  onToggleFavorite: () => void;
  onToggleEpisodeWatched: (episode: ItemSummary) => Promise<void> | void;
  onDownloadAsset: (assetId?: number) => void;
  onDetailRefreshed: (next: ItemDetail) => void;
  onStateChanged: () => void;
  onNotify: (message: string) => void;
}

export function DetailMobileView({
  detail, canPlayItem, versions, selectedVersion, onSelectVersionId, asset, adminAsset,
  seasons, selectedSeasonId, onSelectSeason, episodes, nextEpisodeToPlay, tracks, people, recommendations,
  childrenLoading, childrenError, onRetryChildren, allowDownload, allowTranscode, isAdmin,
  busyAction, onBusyChange, showListPicker, onToggleListPicker, onCloseListPicker,
  onBack, onOpenItem, onPlayItem, onPlayEpisode, onPlayTracks, onEnqueueTrack,
  onToggleWatched, onToggleFavorite, onToggleEpisodeWatched, onDownloadAsset,
  onDetailRefreshed, onStateChanged, onNotify,
}: DetailMobileViewProps) {
  const [failedArtwork, setFailedArtwork] = useState<ReadonlySet<string>>(() => new Set());
  const [accent, setAccent] = useState<{ url: string; color: string }>();
  const [overviewExpanded, setOverviewExpanded] = useState(false);
  const [overviewOverflows, setOverviewOverflows] = useState(false);
  const [togglingEpisodeId, setTogglingEpisodeId] = useState<number | null>(null);
  const [openSheetKey, setOpenSheetKey] = useState<SheetKey | null>(null);
  const [copyingLink, setCopyingLink] = useState(false);

  const overviewRef = useRef<HTMLParagraphElement>(null);
  const sheetRef = useRef<HTMLDivElement>(null);
  const externalPlayback = useRef<ExternalPlaybackHandle>(null);

  const isEpisodeContainer = detail.kind === 'series' || detail.kind === 'season';
  const isTrack = detail.kind === 'track';
  const playAlbum = detail.kind === 'album' && tracks.length > 0 && onPlayTracks;
  const target = nextEpisodeToPlay ?? (canPlayItem ? detail : undefined);
  const episodesPending = childrenLoading || childrenError;

  const overviewEpisode = useQuery(
    nextEpisodeToPlay ? (['item', nextEpisodeToPlay.id] as const) : null,
    (signal) => api.getItem(nextEpisodeToPlay!.id, signal),
    { staleTimeMs: 30_000 },
  );
  const source = nextEpisodeToPlay ? overviewEpisode.data : detail;
  const sourceAsset = nextEpisodeToPlay ? source && automaticPlaybackAsset(source) : asset;
  const sourceVersionId = detailTrackVersion(selectedVersion ? [selectedVersion] : source?.versions, sourceAsset);

  const capabilities = useQuery(
    target && !isTrack && allowTranscode ? 'playback-capabilities' : null,
    (signal) => api.getPlaybackCapabilities(signal),
    { staleTimeMs: 60_000 },
  );
  const qualityCaps = detailQualityCaps(sourceVersionId ? sourceAsset : undefined, capabilities.data);
  const originalHeight = videoHeightTag(sourceAsset);
  const originalVideo = videoDescription(sourceAsset);

  const [baseTracks, setBaseTracks] = useState<{ assetId?: number; itemId?: number; audio?: string; subtitle?: string; quality?: string }>({});
  const selection = baseTracks.assetId === sourceAsset?.id && baseTracks.itemId === target?.id ? baseTracks : {};
  const setSelection = (key: 'audio' | 'subtitle' | 'quality', value: string) =>
    setBaseTracks({ ...selection, assetId: sourceAsset?.id, itemId: target?.id, [key]: value });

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
  const subtitle = selection.subtitle === '-1'
    ? -1
    : subtitleTracks.find(({ stream_index }) => String(stream_index) === selection.subtitle)?.stream_index;

  const chosenPlayback: DetailPlaybackSelection = {
    ...(audio !== undefined || (subtitle !== undefined && subtitle >= 0) || quality ? { versionId: sourceVersionId } : {}),
    ...(audio !== undefined ? { audioIndex: audio } : {}),
    ...(subtitle !== undefined ? { subtitleIndex: subtitle } : {}),
    ...(selection.quality === 'auto' ? { qualityCap: null } : quality ? { qualityCap: quality } : {}),
  };

  const resumeMs = target && !target.user_state.watched ? target.user_state.position_ms : 0;
  const progress = target && resumeMs > 0 ? progressPercent(target) : 0;
  const resumePct = progress > 0 ? Math.round(progress) : 0;
  const epSuffix = nextEpisodeToPlay ? formatChineseEpisodeSuffix(nextEpisodeToPlay) : '';
  const playLabel = playAlbum
    ? '播放专辑'
    : selectedExternal
      ? `${selectedExternal.label} · 播放${epSuffix}`
      : isTrack
        ? '播放曲目'
        : `${resumeMs > 0 ? '继续播放' : '播放'}${epSuffix}`;

  const unavailable = isEpisodeContainer && !nextEpisodeToPlay && !episodesPending
    ? '暂无可播放剧集'
    : detail.kind === 'album' && !episodesPending && tracks.length === 0
      ? '暂无可播放曲目'
      : !target && (isTrack || detail.kind === 'movie' || detail.kind === 'episode' || detail.kind === 'other')
        ? '暂无可播放片源'
        : null;

  const certificate = formatParentalCertificate(detail.parental_rating, detail.kind);
  const { directors, actors } = overviewPeople(detail);
  const creditLine = [directors && `导演 ${directors}`, actors && `主演 ${actors}`].filter(Boolean).join('　·　');

  const wideArtwork = detail.artwork_urls?.backdrop || detail.backdrop_url;
  const posterArtwork = detail.artwork_urls?.poster || detail.poster_url;
  const artwork = [
    { url: wideArtwork, isPoster: false },
    { url: posterArtwork, isPoster: true },
  ].find((candidate) => candidate.url && !failedArtwork.has(candidate.url));
  const artworkUrl = artwork?.url;
  const activeAccent = artworkUrl && accent?.url === artworkUrl ? accent.color : undefined;
  const rootStyle: CSSProperties | undefined = activeAccent
    ? ({
        '--accent': activeAccent,
        '--detail-accent': activeAccent,
        '--accent-soft': `color-mix(in srgb, ${activeAccent} 16%, transparent)`,
        '--accent-line': `color-mix(in srgb, ${activeAccent} 55%, transparent)`,
      } as CSSProperties)
    : undefined;

  useLayoutEffect(() => {
    const node = overviewRef.current;
    if (!node || overviewExpanded) return;
    setOverviewOverflows(node.scrollHeight > node.clientHeight + 1);
  }, [detail.overview, overviewExpanded]);

  const canExpandOverview = Boolean(detail.overview && (detail.overview.length > 60 || overviewOverflows));

  async function copyStreamLink(closeSheet: () => void) {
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
      closeSheet();
      onNotify('串流链接已复制');
    } catch (err) {
      onNotify(err instanceof Error ? err.message : '无法复制串流链接。');
    } finally {
      setCopyingLink(false);
    }
  }

  function play() {
    if (playAlbum) playAlbum(tracks, 0);
    else if (isTrack && onPlayTracks) onPlayTracks([detail], 0);
    else if (target && selectedExternal) externalPlayback.current?.open(selectedExternal.id, document.activeElement as HTMLElement | null);
    else if (target) onPlayItem(target.id, false, chosenPlayback);
  }

  async function handleToggleEpisodeWatched(episode: ItemSummary) {
    if (togglingEpisodeId !== null) return;
    setTogglingEpisodeId(episode.id);
    try {
      await onToggleEpisodeWatched(episode);
    } finally {
      setTogglingEpisodeId(null);
    }
  }

  const defaultAudio = audioTracks.find((stream) => stream.is_default) ?? audioTracks[0];
  const defaultAudioSummary = defaultAudio ? audioStreamOption(defaultAudio).selectedLabel : undefined;
  const defaultSubtitle = subtitleTracks.find((stream) => stream.is_default);
  const defaultSubtitleSummary = defaultSubtitle ? formatStreamPrimaryLabel(defaultSubtitle, 'subtitle') : undefined;

  const qualityOptions: DetailPlaybackOption[] = [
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
  ];

  const audioOptions: DetailPlaybackOption[] = [
    {
      value: 'auto',
      label: '自动选择',
      selectedLabel: defaultAudioSummary || '自动选择',
      description: sourceVersionId ? '使用播放器语言与轨道偏好' : '播放时按当前片段选择',
      isDefault: !audioTracks.some((stream) => stream.is_default),
    },
    ...audioTracks.map(audioStreamOption),
  ];

  const subtitleOptions: DetailPlaybackOption[] = [
    {
      value: 'auto',
      label: '自动选择',
      selectedLabel: defaultSubtitleSummary || '自动选择',
      description: '按播放器字幕偏好自动选择',
      isDefault: !defaultSubtitle,
    },
    { value: '-1', label: '关闭', selectedLabel: '关闭' },
    ...subtitleTracks.map(subtitleStreamOption),
  ];

  const playerOptions: DetailPlaybackOption[] = [
    { value: 'goby', label: '内置播放器', selectedLabel: '内置播放器', description: '网页内播放', isDefault: true, playerBadge: 'goby' },
    ...availableExternal.map(({ id, label }) => ({
      value: id,
      label,
      selectedLabel: label,
      description: externalPlayerDescriptions[id] || '原文件 · 外部打开',
      playerBadge: id as PlayerBadgeId,
    })),
  ];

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

  function resolveTriggerValue(options: readonly DetailPlaybackOption[], value: string) {
    const picked = options.find((opt) => opt.value === value) ?? options[0];
    return picked?.selectedLabel ?? picked?.label ?? '自动选择';
  }

  const settingRows: SheetRow[] = [];
  if (target && !isTrack) {
    const qualityVal = selection.quality ?? 'auto';
    settingRows.push({
      key: 'quality',
      label: '画质',
      value: qualityVal,
      triggerValue: resolveTriggerValue(qualityOptions, qualityVal),
      options: qualityOptions,
      onChange: (value) => setSelection('quality', value),
    });

    if (!sourceVersionId || audioTracks.length > 0) {
      const audioVal = selection.audio ?? 'auto';
      settingRows.push({
        key: 'audio',
        label: '音轨',
        value: audioVal,
        triggerValue: resolveTriggerValue(audioOptions, audioVal),
        options: audioOptions,
        onChange: (value) => setSelection('audio', value),
      });
    }

    const subtitleVal = selection.subtitle ?? 'auto';
    settingRows.push({
      key: 'subtitle',
      label: '字幕',
      value: subtitleVal,
      triggerValue: resolveTriggerValue(subtitleOptions, subtitleVal),
      options: subtitleOptions,
      onChange: (value) => setSelection('subtitle', value),
    });

    const playerVal = selectedExternal?.id ?? 'goby';
    settingRows.push({
      key: 'player',
      label: '播放器',
      value: playerVal,
      triggerValue: resolveTriggerValue(playerOptions, playerVal),
      options: playerOptions,
      onChange: (value) => setPreferredPlayer(value as ExternalPlayerId | 'goby'),
      footer: allowDownload && sourceAsset
        ? (closeSheet) => (
            <button
              type="button"
              className="dm-copy-link"
              disabled={copyingLink}
              onClick={() => void copyStreamLink(closeSheet)}
            >
              <span className="dm-player-icon" aria-hidden="true">
                <svg width="17" height="17" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth={2} strokeLinecap="round" strokeLinejoin="round">
                  <rect x="8" y="8" width="13" height="13" rx="2" />
                  <path d="M16 8V3H3v13h5" />
                </svg>
              </span>
              {copyingLink ? '正在生成链接…' : '复制串流链接'}
            </button>
          )
        : undefined,
    });

    if (versionOptions.length > 0) {
      const versionVal = selectedVersion ? String(selectedVersion.id) : '';
      settingRows.push({
        key: 'version',
        label: '版本',
        value: versionVal,
        triggerValue: resolveTriggerValue(versionOptions, versionVal),
        options: versionOptions,
        onChange: (value) => onSelectVersionId(value ? Number(value) : null),
      });
    }
  }

  const activeSheet = settingRows.find((row) => row.key === openSheetKey) ?? null;
  const isSheetOpen = Boolean(activeSheet);

  const closeSheet = useCallback(() => {
    setOpenSheetKey(null);
  }, []);

  useModalFocusTrap({
    active: isSheetOpen,
    containerRef: sheetRef,
    onEscape: closeSheet,
  });

  useEffect(() => {
    if (!isSheetOpen) return;
    const previousOverflow = document.body.style.overflow;
    document.body.style.overflow = 'hidden';
    return () => {
      document.body.style.overflow = previousOverflow;
    };
  }, [isSheetOpen]);

  useEffect(() => {
    if (!activeSheet) return;
    const sheet = sheetRef.current;
    if (!sheet) return;
    const initial = sheet.querySelector<HTMLElement>('[aria-checked="true"]') ?? sheet.querySelector<HTMLElement>('.dm-sheet-option');
    initial?.focus();
  }, [activeSheet?.key]);

  function onSheetKeyDown(event: KeyboardEvent<HTMLDivElement>) {
    if (!['ArrowDown', 'ArrowUp', 'Home', 'End'].includes(event.key)) return;
    const items = [...event.currentTarget.querySelectorAll<HTMLButtonElement>('.dm-sheet-option:not(:disabled), .dm-copy-link:not(:disabled)')];
    if (!items.length) return;
    event.preventDefault();
    const index = items.indexOf(document.activeElement as HTMLButtonElement);
    const next = event.key === 'Home' ? 0 : event.key === 'End' ? items.length - 1 :
      (index + (event.key === 'ArrowDown' ? 1 : items.length - 1)) % items.length;
    items[next]?.focus();
  }

  const showAdminTools = Boolean(isAdmin && canPlayItem && adminAsset);
  const heroArtSrc = safeResolveMediaUrl(api, artworkUrl);

  return (
    <div className="detail-mobile" style={rootStyle}>
      <div className="dm-hero">
        {artworkUrl && heroArtSrc && (
          <img
            key={artworkUrl}
            className={`dm-hero-art${artwork?.isPoster ? ' is-poster' : ''}`}
            src={heroArtSrc}
            alt=""
            onLoad={(event) => {
              const color = readArtworkAccent(event.currentTarget);
              if (color) setAccent({ url: artworkUrl, color });
            }}
            onError={() => setFailedArtwork((prev) => new Set(prev).add(artworkUrl))}
          />
        )}
        <div className="dm-hero-fade" aria-hidden="true" />
        <button type="button" className="dm-back" aria-label="返回" onClick={onBack}>
          <Icon name="back" size={24} />
        </button>
        {(target || playAlbum) && (
          <button type="button" className="dm-fab" aria-label="快速播放" onClick={play}>
            <Icon name="play" size={30} />
          </button>
        )}
        <div className="dm-hero-info">
          <div className="dm-kicker">
            <strong>{kindNames[detail.kind]}</strong>
            {!!detail.genres?.length && <span>{detail.genres.join(' / ')}</span>}
          </div>
          <h1>{detail.title}</h1>
          <div className="dm-meta">
            {detail.community_rating != null && (
              <span className="dm-rating">
                <Icon name="star" size={15} />
                {detail.community_rating.toFixed(1)}
              </span>
            )}
            {!!detail.release_year && <span>{detail.release_year}</span>}
            {detail.kind === 'episode' && (detail.group_num || detail.item_num) && (
              <span>{formatChineseMediaSubtitle({ group_num: detail.group_num, item_num: detail.item_num, title: '' })}</span>
            )}
            {seasons.filter((s) => (s.group_num ?? 0) > 0).length > 0 && (
              <span>{seasons.filter((s) => (s.group_num ?? 0) > 0).length} 季</span>
            )}
            {!isEpisodeContainer && !!detail.duration_ms && <span>{formatDurationZh(detail.duration_ms)}</span>}
            {certificate && <span>{certificate}</span>}
          </div>
        </div>
      </div>

      <div className="dm-body">
        <div className="dm-cta">
          {target || playAlbum ? (
            <button type="button" className="dm-play" onClick={play}>
              <Icon name="play" size={20} />
              <span>{playLabel}</span>
              {resumePct > 0 && !playAlbum && !isTrack && !selectedExternal && (
                <small>· {resumePct}%</small>
              )}
            </button>
          ) : unavailable ? (
            <div className="dm-unavailable" role="status">
              <Icon name="clock" size={18} strokeWidth={1.8} />
              <strong>{unavailable}</strong>
            </div>
          ) : (
            <div className="dm-unavailable" role="status">
              <strong>
                {childrenError
                  ? (detail.kind === 'album' ? '无法载入曲目' : '无法载入剧集')
                  : (detail.kind === 'album' ? '正在载入曲目…' : '正在载入剧集…')}
              </strong>
            </div>
          )}

          <button
            type="button"
            className={`dm-circ${detail.user_state.favorite ? ' on' : ''}`}
            disabled={busyAction}
            aria-label={detail.user_state.favorite ? '取消收藏' : '收藏'}
            aria-pressed={detail.user_state.favorite}
            onClick={onToggleFavorite}
          >
            <Icon name={detail.user_state.favorite ? 'heartFilled' : 'heart'} size={22} />
          </button>

          <button
            type="button"
            className={`dm-circ${detail.user_state.watched ? ' on' : ''}`}
            disabled={busyAction}
            aria-label={detail.user_state.watched ? '标记为未看' : '标记为已看'}
            aria-pressed={detail.user_state.watched}
            onClick={onToggleWatched}
          >
            <Icon name="check" size={22} />
          </button>
        </div>

        {target && !isTrack && !selectedExternal && resumeMs > 0 && (
          <div className="dm-restart-row">
            <button
              type="button"
              className="dm-restart-link"
              onClick={() => onPlayItem(target.id, true, chosenPlayback)}
            >
              <Icon name="replay" size={14} />
              <span>从头播放</span>
            </button>
          </div>
        )}

        {detail.overview && (
          <>
            <p ref={overviewRef} className={overviewExpanded ? 'dm-ov' : 'dm-ov is-clamp'}>
              {detail.overview}
            </p>
            {canExpandOverview && (
              <button
                type="button"
                className="dm-more"
                aria-expanded={overviewExpanded}
                onClick={() => setOverviewExpanded((prev) => !prev)}
              >
                {overviewExpanded ? '收起' : '展开'}
              </button>
            )}
          </>
        )}

        {creditLine && <div className="dm-credit">{creditLine}</div>}

        {settingRows.length > 0 && (
          <div className="dm-card">
            {settingRows.map((row) => (
              <button
                key={row.key}
                type="button"
                className="dm-row"
                aria-label={`${row.label}：${row.triggerValue}`}
                aria-haspopup="menu"
                aria-expanded={openSheetKey === row.key}
                onClick={(event) => {
                  event.currentTarget.focus();
                  setOpenSheetKey(row.key);
                }}
              >
                <span className="dm-row-label">{row.label}</span>
                <span className="dm-row-value">
                  <span>{row.triggerValue}</span>
                  <Icon name="chevronDown" size={15} />
                </span>
              </button>
            ))}
          </div>
        )}

        <div className="dm-sub-actions">
          <button
            type="button"
            className={`dm-sub-btn${showListPicker ? ' is-active' : ''}`}
            disabled={busyAction}
            data-list-picker-toggle=""
            aria-expanded={showListPicker}
            onClick={onToggleListPicker}
          >
            <Icon name="plus" size={14} />
            <span>加入片单</span>
          </button>
          {isTrack && onEnqueueTrack && (
            <button
              type="button"
              className="dm-sub-btn"
              onClick={() => onEnqueueTrack(detail)}
            >
              <Icon name="plus" size={14} />
              <span>加入队列</span>
            </button>
          )}
          {allowDownload && canPlayItem && asset && (
            <button
              type="button"
              className="dm-sub-btn"
              disabled={busyAction}
              aria-label={`下载原文件${asset.file_size ? `（${formatFileSize(asset.file_size)}）` : ''}`}
              onClick={() => onDownloadAsset(asset.id)}
            >
              <Icon name="download" size={14} />
              <span>下载原文件{asset.file_size ? ` · ${formatFileSize(asset.file_size)}` : ''}</span>
            </button>
          )}
        </div>

        {showListPicker && (
          <div className="dm-list-picker-wrap">
            <DetailListPicker
              itemId={detail.id}
              busyAction={busyAction}
              onBusyChange={onBusyChange}
              onClose={onCloseListPicker}
              onNotify={onNotify}
            />
          </div>
        )}

        {childrenLoading && (
          <p className="dm-status-inline" role="status">
            {detail.kind === 'album' ? '正在载入曲目…' : '正在载入剧集…'}
          </p>
        )}

        {childrenError && (
          <div className="dm-status-inline" role="status">
            <span>{detail.kind === 'album' ? '无法载入曲目。' : '无法载入剧集。'}</span>
            <button type="button" className="btn btn--ghost" onClick={onRetryChildren}>重试</button>
          </div>
        )}

        {episodes.length > 0 && (
          <section aria-label="剧集">
            {seasons.length > 0 ? (
              <div className="dm-seasons" role="tablist" aria-label="选择季">
                {seasons.map((season) => {
                  const isSelected = selectedSeasonId === season.id;
                  return (
                    <button
                      key={season.id}
                      type="button"
                      role="tab"
                      aria-selected={isSelected}
                      className={isSelected ? 'on' : undefined}
                      onClick={() => onSelectSeason(season.id)}
                    >
                      {season.title || `第 ${season.group_num ?? ''} 季`}
                    </button>
                  );
                })}
                <small>{episodes.length} 集</small>
              </div>
            ) : (
              <div className="dm-seasons">
                <span className="dm-seasons-heading">剧集</span>
                <small>{episodes.length} 集</small>
              </div>
            )}

            <div className="dm-ep-list" role="group" aria-label="剧集列表">
              {episodes.map((ep, index) => {
                const epNum = ep.item_num ?? index + 1;
                const watched = ep.user_state.watched;
                const epProg = !watched && ep.user_state.position_ms > 0 ? progressPercent(ep) : 0;
                const epMeta = [
                  ep.duration_ms ? formatDurationZh(ep.duration_ms) : '',
                  watched ? '已看' : epProg > 0 ? `看到 ${Math.round(epProg)}%` : '',
                ].filter(Boolean).join(' · ');

                return (
                  <div key={ep.id} className="dm-ep">
                    <button
                      type="button"
                      className="dm-ep-main"
                      aria-label={`播放第 ${epNum} 集 ${ep.title}`}
                      onClick={() => onPlayEpisode(ep)}
                    >
                      <span className="dm-ep-pic">
                        <EpisodeThumb episode={ep} />
                        <span className="dm-ep-shade" aria-hidden="true" />
                        <b aria-hidden="true">{String(epNum).padStart(2, '0')}</b>
                        {epProg > 0 && epProg < 100 && (
                          <em aria-hidden="true"><u style={{ width: `${epProg}%` }} /></em>
                        )}
                      </span>
                      <span className="dm-ep-copy">
                        <strong>{ep.title}</strong>
                        {epMeta && <span>{epMeta}</span>}
                      </span>
                    </button>
                    <button
                      type="button"
                      className={`dm-ep-check${watched ? ' on' : ''}`}
                      aria-label={watched ? '标记为未看' : '标记为已看'}
                      aria-pressed={watched}
                      disabled={togglingEpisodeId === ep.id}
                      onClick={() => void handleToggleEpisodeWatched(ep)}
                    >
                      <Icon name="check" size={20} />
                    </button>
                  </div>
                );
              })}
            </div>
          </section>
        )}

        {tracks.length > 0 && (
          <section aria-label="曲目">
            <div className="dm-seasons">
              <span className="dm-seasons-heading">曲目</span>
              <small>{tracks.length} 首</small>
            </div>
            <div className="dm-track-list">
              {tracks.map((track, idx) => (
                <div key={track.id} className="dm-track">
                  <button
                    type="button"
                    className="dm-track-main"
                    aria-label={`播放 ${track.title}`}
                    onClick={() => (onPlayTracks ? onPlayTracks(tracks, idx) : onPlayItem(track.id, false))}
                  >
                    <span className="dm-track-num" aria-hidden="true">{String(track.item_num ?? idx + 1).padStart(2, '0')}</span>
                    <span className="dm-track-copy">
                      <strong>{track.title}</strong>
                      {!!track.duration_ms && <span>{formatDurationZh(track.duration_ms)}</span>}
                    </span>
                  </button>
                  {onEnqueueTrack && (
                    <button
                      type="button"
                      className="dm-track-queue"
                      aria-label={`将 ${track.title} 加入队列`}
                      onClick={() => onEnqueueTrack(track)}
                    >
                      <Icon name="plus" size={16} />
                    </button>
                  )}
                </div>
              ))}
            </div>
          </section>
        )}

        {people.length > 0 && (
          <section aria-label="演职员">
            <h2>演职员</h2>
            <div className="dm-scroll">
              {people.map((person) => {
                const roleText = formatCharacterRole(person.character_name, person.role);
                const personImgSrc = safeResolveMediaUrl(api, person.image_url);
                return (
                  <article key={`${person.entity_id}-${person.sort_order}`} className="dm-person">
                    <div className="dm-person-avatar" aria-hidden="true">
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
                    <strong>{person.name}</strong>
                    {roleText && <span>{roleText}</span>}
                  </article>
                );
              })}
            </div>
          </section>
        )}

        {recommendations && recommendations.length > 0 && (
          <section aria-label="相似推荐">
            <h2>相似推荐</h2>
            <div className="dm-scroll">
              {recommendations.map((rec) => (
                <button
                  key={rec.id}
                  type="button"
                  className="dm-sim"
                  aria-label={rec.title}
                  onClick={() => onOpenItem(rec)}
                >
                  <SimilarPoster item={rec} />
                  <strong>{rec.title}</strong>
                  {!!rec.release_year && <span>{rec.release_year}</span>}
                </button>
              ))}
            </div>
          </section>
        )}

        {showAdminTools && adminAsset && (
          <details className="dm-admin">
            <summary>管理工具</summary>
            <div className="dm-admin-body">
              <DetailAdminToolsSection
                key={`mobile-admin-${detail.id}-${adminAsset.id}`}
                detail={detail}
                asset={adminAsset}
                onDetailRefreshed={onDetailRefreshed}
                onStateChanged={onStateChanged}
                onNotify={onNotify}
              />
            </div>
          </details>
        )}
      </div>

      {availableExternal.length > 0 && target && sourceAsset && (
        <ExternalPlayback ref={externalPlayback} key={sourceAsset.id} itemId={target.id} assetId={sourceAsset.id} />
      )}

      {activeSheet && (
        <div
          className="dm-sheet-backdrop"
          onClick={(event) => {
            if (event.target === event.currentTarget) closeSheet();
          }}
        >
          <div
            ref={sheetRef}
            className="dm-sheet"
            role="menu"
            aria-modal="true"
            aria-label={activeSheet.label}
            tabIndex={-1}
            onKeyDown={onSheetKeyDown}
          >
            <div className="dm-sheet-handle" aria-hidden="true" />
            <div className="dm-sheet-head">
              <span className="dm-sheet-title">{activeSheet.label}</span>
              <button type="button" className="dm-sheet-close" aria-label="关闭" onClick={closeSheet}>
                <Icon name="close" size={16} />
              </button>
            </div>
            <div className="dm-sheet-list">
              {activeSheet.options.map((option) => (
                <button
                  key={option.value}
                  type="button"
                  className={`dm-sheet-option${option.playerBadge ? ' has-icon' : ''}`}
                  role="menuitemradio"
                  aria-checked={option.value === activeSheet.value}
                  onClick={() => {
                    activeSheet.onChange(option.value);
                    closeSheet();
                  }}
                >
                  {option.playerBadge && <MobilePlayerBadge id={option.playerBadge} />}
                  <span className="dm-sheet-copy">
                    <span className="dm-sheet-option-title">
                      <span>{option.label}</span>
                      {option.isDefault && <small className="dm-sheet-default">默认</small>}
                    </span>
                    {option.description && <span className="dm-sheet-desc">{option.description}</span>}
                  </span>
                  {option.value === activeSheet.value && (
                    <span className="dm-sheet-check" aria-hidden="true">
                      <Icon name="check" size={16} />
                    </span>
                  )}
                </button>
              ))}
            </div>
            {activeSheet.footer && (
              <div className="dm-sheet-footer">{activeSheet.footer(closeSheet)}</div>
            )}
          </div>
        </div>
      )}
    </div>
  );
}
