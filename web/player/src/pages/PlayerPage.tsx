import {
  Suspense,
  lazy,
  memo,
  useCallback,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  type CSSProperties,
  type RefObject,
} from 'react';
import { useQueryCache } from '@goby/shared/queryCache';
import { api, safeResolveMediaUrl, type ItemDetail } from '../lib/api.ts';
import '../styles/player.css';
import '../styles/player-overlays.css';
import '../styles/subtitles.css';
import { readArtworkAccent } from '../lib/artworkAccent.ts';
import {
  DEFAULT_USER_PREFS,
  type SubtitleStyle,
  type UserPlaybackPrefs,
} from '../lib/preferences.ts';
import { Icon, type IconName } from '../components/Icons';
import {
  PlayerControllerProvider,
  shallowEqual,
  usePlayerController,
  usePlayerSelector,
} from './player/playerContext.tsx';
import {
  formatMarkerNounZh,
  formatSubtitleOptionParts,
} from './player/playerLabels.ts';
import {
  PlayerHudProvider,
  PlayerUIProvider,
  type PlayerHudContextValue,
  type PlayerUIContextValue,
} from './player/playerUIContext.tsx';
import { computeSubtitleOffsetMs, computeTimelineOffsets } from './player/sessionNegotiator.ts';
import {
  blurOnPointerClick,
  type PanelAnchor,
  type PanelTriggerKey,
  type PlayerLayoutMode,
  type PlayerPageProps,
  type PlayerPanelId,
} from './player/types.ts';
import { useLocalSubtitleDrop } from './player/useLocalSubtitleDrop.ts';
import { useMediaSession } from './player/useMediaSession.ts';
import { usePlaybackEngine } from './player/usePlaybackEngine.ts';
import { usePlayerChrome } from './player/usePlayerChrome.ts';
import { usePlayerInput } from './player/usePlayerInput.ts';
import { usePlayerTracksAndQuality } from './player/usePlayerTracksAndQuality.ts';
import { usePlayerTransport } from './player/usePlayerTransport.ts';
import { useChapterMarkers } from './player/useScrubPreview.ts';
import { useSecondarySubtitle } from './player/useSecondarySubtitle.ts';
import { useSubtitlePrefs } from './player/useSubtitlePrefs.ts';
import { useSubtitleRenderer } from './player/useSubtitleRenderer.ts';
import { useUpNextAndMarkers } from './player/useUpNextAndMarkers.ts';
import {
  loadAmbientLightEnabled,
  saveAmbientLightEnabled,
} from '../lib/ambientLight.ts';
import type { VideoFitMode } from '../lib/videoFit.ts';
import {
  loadDanmakuAppearance,
  loadDanmakuAutoEnable,
  saveDanmakuAppearance,
  type DanmakuAppearance,
} from '../lib/danmaku/appearance.ts';
import type { DanmakuTarget } from '../lib/danmaku/source.ts';
import { PauseInfo } from './player/PauseInfo.tsx';
import { PlayerControlsBar } from './player/PlayerControlsBar.tsx';
import { useDanmaku } from './player/useDanmaku.ts';
import { PlayerOverlays } from './player/PlayerOverlays.tsx';
import { PlayerTopBar } from './player/PlayerTopBar.tsx';
import { MobileActionSheet } from './player/overlays/MobileActionSheet.tsx';

const AmbientLight = lazy(() =>
  import('./player/AmbientLight.tsx').then((m) => ({ default: m.AmbientLight })),
);
const DanmakuPanel = lazy(() =>
  import('./player/DanmakuControls.tsx').then((m) => ({ default: m.DanmakuPanel })),
);
const DanmakuOverlay = lazy(() =>
  import('./player/DanmakuOverlay.tsx').then((m) => ({ default: m.DanmakuOverlay })),
);
const PlayerEpisodeDrawer = lazy(() =>
  import('./player/PlayerEpisodeDrawer.tsx').then((m) => ({ default: m.PlayerEpisodeDrawer })),
);
const PlayerStatsOverlay = lazy(() =>
  import('./player/PlayerStatsOverlay.tsx').then((m) => ({ default: m.PlayerStatsOverlay })),
);

function DanmakuTrigger({
  enabled,
  open,
  busy = false,
  needsAttention = false,
  onToggle,
}: {
  enabled: boolean;
  open: boolean;
  busy?: boolean;
  needsAttention?: boolean;
  onToggle: () => void;
}) {
  return (
    <button
      type="button"
      className={`player-bar-btn ${enabled ? 'is-active' : 'is-off'} ${open ? 'is-open' : ''}`}
      data-panel-trigger="danmaku"
      data-testid="danmaku-trigger-btn"
      title={enabled ? '弹幕 · 已开启（D）' : '弹幕（D）'}
      aria-label="弹幕"
      aria-expanded={open}
      onClick={(e) => {
        blurOnPointerClick(e);
        onToggle();
      }}
    >
      <Icon name={enabled ? 'danmakuFilled' : 'danmaku'} size={21} />
      {busy && <span className="danmaku-trigger-spin" aria-hidden="true" />}
      {!busy && needsAttention && <span className="danmaku-trigger-badge" aria-hidden="true" />}
    </button>
  );
}

const PORTRAIT_MEDIA_QUERY = '(max-width: 719px) and (orientation: portrait)';
const LANDSCAPE_MEDIA_QUERY = '(max-height: 539px)';

function resolvePlayerLayoutMode(portrait: boolean, landscape: boolean): PlayerLayoutMode {
  if (portrait) return 'portrait';
  if (landscape) return 'landscape';
  return 'desktop';
}

function readPlayerLayoutMode(): PlayerLayoutMode {
  if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') return 'desktop';
  return resolvePlayerLayoutMode(
    window.matchMedia(PORTRAIT_MEDIA_QUERY).matches,
    window.matchMedia(LANDSCAPE_MEDIA_QUERY).matches,
  );
}

function usePlayerLayoutMode(): PlayerLayoutMode {
  const [mode, setMode] = useState<PlayerLayoutMode>(readPlayerLayoutMode);
  useEffect(() => {
    if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') return undefined;
    const portraitMql = window.matchMedia(PORTRAIT_MEDIA_QUERY);
    const landscapeMql = window.matchMedia(LANDSCAPE_MEDIA_QUERY);
    const sync = () => setMode(resolvePlayerLayoutMode(portraitMql.matches, landscapeMql.matches));
    sync();
    portraitMql.addEventListener('change', sync);
    landscapeMql.addEventListener('change', sync);
    return () => {
      portraitMql.removeEventListener('change', sync);
      landscapeMql.removeEventListener('change', sync);
    };
  }, []);
  return mode;
}

function isDirectPanelTrigger(panel: Exclude<PlayerPanelId, null>): panel is PanelTriggerKey {
  return (
    panel === 'subtitles' ||
    panel === 'danmaku' ||
    panel === 'audio' ||
    panel === 'more' ||
    panel === 'quality' ||
    panel === 'speed'
  );
}

function defaultTriggerForPanel(panel: Exclude<PlayerPanelId, null>): PanelTriggerKey {
  if (panel === 'subtitle-tune') return 'subtitles';
  if (panel === 'chapters') return 'more';
  return panel;
}

function computePanelAnchor(
  shellEl: HTMLElement | null,
  triggerKey: PanelTriggerKey,
  activePanel: Exclude<PlayerPanelId, null>,
): PanelAnchor | null {
  if (!shellEl) return null;
  const shellRect = shellEl.getBoundingClientRect();
  if (shellRect.width <= 0 || shellRect.height <= 0) return null;

  const baseWidth = activePanel === 'quality' || activePanel === 'speed' ? 286 : 320;
  const width = Math.round(Math.min(baseWidth, Math.max(180, shellRect.width - 24)));
  const triggers = shellEl.querySelectorAll<HTMLElement>(`[data-panel-trigger="${triggerKey}"]`);
  let triggerEl: HTMLElement | null = null;
  for (const el of triggers) {
    const rect = el.getBoundingClientRect();
    if (rect.width > 0 && rect.height > 0) {
      triggerEl = el;
      break;
    }
  }

  if (triggerEl) {
    const btnRect = triggerEl.getBoundingClientRect();
    const centerX = btnRect.left - shellRect.left + btnRect.width / 2;
    const left = Math.round(
      Math.max(12, Math.min(shellRect.width - width - 12, centerX - width / 2)),
    );
    let anchorTop = btnRect.top;
    const controlsEl = triggerEl.closest('.player-controls');
    if (controlsEl) {
      for (const selector of ['.player-scrubber', '.player-dock-aside']) {
        const rect = controlsEl.querySelector<HTMLElement>(selector)?.getBoundingClientRect();
        if (rect && rect.height > 0) {
          anchorTop = Math.min(anchorTop, rect.top);
        }
      }
    }
    const bottom = Math.round(shellRect.bottom - anchorTop + 12);
    const maxHeight = Math.max(180, Math.round(shellRect.height - bottom - 28));
    return { left, bottom, maxHeight, width };
  }

  const fallbackLeft = Math.round(Math.max(12, shellRect.width - width - 12));
  const bottom = 86;
  return {
    left: fallbackLeft,
    bottom,
    maxHeight: Math.max(180, Math.round(shellRect.height - bottom - 28)),
    width,
  };
}

function panelAnchorsEqual(a: PanelAnchor | null, b: PanelAnchor | null): boolean {
  if (a === b) return true;
  if (!a || !b) return false;
  return (
    a.left === b.left &&
    a.bottom === b.bottom &&
    a.maxHeight === b.maxHeight &&
    a.width === b.width
  );
}

const PrimarySubtitleOverlay = memo(function PrimarySubtitleOverlay({
  lines,
}: {
  lines: readonly string[];
}) {
  if (lines.length === 0) return null;
  const splitLines = lines.flatMap((line) => line.split(/\r?\n/)).filter((line) => line.length > 0);
  if (splitLines.length === 0) return null;
  const firstIsHan = /\p{Script=Han}/u.test(splitLines[0] ?? '');
  return (
    <div className="player-primary-sub" data-testid="player-primary-sub" aria-live="off">
      {splitLines.map((line, i) => {
        const isSecond = i > 0 && firstIsHan && !/\p{Script=Han}/u.test(line);
        return (
          <div
            key={i}
            className={`player-primary-sub__line${isSecond ? ' is-second' : ''}`}
            dir="auto"
          >
            {line}
          </div>
        );
      })}
    </div>
  );
});

const SecondarySubtitleOverlay = memo(function SecondarySubtitleOverlay({
  videoRef,
}: {
  videoRef: RefObject<HTMLVideoElement | null>;
}) {
  const controller = usePlayerController();
  const { session, secondarySubIdx, subtitleOffsetMs } = usePlayerSelector(
    (s) => ({
      session: s.session,
      secondarySubIdx: s.secondarySubIdx,
      subtitleOffsetMs: s.subtitleOffsetMs,
    }),
    shallowEqual,
  );
  const lines = useSecondarySubtitle({
    session,
    secondarySubIdx,
    videoRef,
    playbackClock: controller.playbackClock,
    subtitleOffsetMs: computeSubtitleOffsetMs(session, subtitleOffsetMs),
  });
  if (lines.length === 0) return null;
  return (
    <div className="player-secondary-sub" data-testid="player-secondary-sub" aria-live="off">
      {lines.map((line, i) => (
        <div key={i} className="player-secondary-sub__line" dir="auto">
          {line}
        </div>
      ))}
    </div>
  );
});

export function PlayerPage({
  itemId,
  assetId,
  versionId,
  initialPlayback,
  restart = false,
  prefs = DEFAULT_USER_PREFS,
  onUpdatePrefs,
  onExit,
  onPlayItem,
  onStateChanged,
  onNotify,
}: PlayerPageProps) {
  const videoRef = useRef<HTMLVideoElement>(null);
  const resetScrubRef = useRef<() => void>(() => undefined);

  const pipSupported =
    typeof document !== 'undefined' &&
    (Boolean(document.pictureInPictureEnabled) ||
      Boolean(
        (window as unknown as { documentPictureInPicture?: unknown }).documentPictureInPicture,
      ));

  const subtitlePrefs = useSubtitlePrefs({ prefs, onUpdatePrefs });

  const handleAssetReset = useCallback(() => {
    resetScrubRef.current();
  }, []);

  const { controller } = usePlaybackEngine({
    itemId,
    assetId,
    versionId,
    initialPlayback,
    restart,
    prefs,
    videoRef,
    pipSupported,
    flushDebouncedPrefs: subtitlePrefs.flushDebouncedPrefs,
    onStateChanged,
    onAssetReset: handleAssetReset,
  });

  return (
    <PlayerControllerProvider controller={controller}>
      <PlayerPageBody
        itemId={itemId}
        assetId={assetId}
        versionId={versionId}
        restart={restart}
        prefs={prefs}
        videoRef={videoRef}
        resetScrubRef={resetScrubRef}
        pipSupported={pipSupported}
        subtitlePrefs={subtitlePrefs}
        onUpdatePrefs={onUpdatePrefs}
        onExit={onExit}
        onPlayItem={onPlayItem}
        onNotify={onNotify}
      />
    </PlayerControllerProvider>
  );
}

interface PlayerPageBodyProps {
  itemId: number;
  assetId?: number;
  versionId?: number;
  restart: boolean;
  prefs: UserPlaybackPrefs;
  videoRef: RefObject<HTMLVideoElement | null>;
  resetScrubRef: RefObject<() => void>;
  pipSupported: boolean;
  subtitlePrefs: {
    subStyle: SubtitleStyle;
    subFontScale: number;
    subBgOpacity: number;
    subBottomOffset: number;
    subBrightness: number;
    flushDebouncedPrefs: () => void;
    handleInlineSubStyle: (next: SubtitleStyle) => void;
    handleInlineSubFontScale: (next: number) => void;
    handleInlineSubBgOpacity: (next: number) => void;
    handleInlineSubBottomOffset: (next: number) => void;
    handleInlineSubBrightness: (next: number) => void;
    playerStageStyle: CSSProperties;
  };
  onUpdatePrefs?: PlayerPageProps['onUpdatePrefs'];
  onExit: PlayerPageProps['onExit'];
  onPlayItem?: PlayerPageProps['onPlayItem'];
  onNotify: PlayerPageProps['onNotify'];
}

function PlayerPageBody({
  itemId,
  assetId,
  versionId,
  restart,
  prefs,
  videoRef,
  resetScrubRef,
  pipSupported,
  subtitlePrefs,
  onUpdatePrefs,
  onExit,
  onPlayItem,
  onNotify,
}: PlayerPageBodyProps) {
  const controller = usePlayerController();
  const layoutMode = usePlayerLayoutMode();
  const stageRef = useRef<HTMLDivElement>(null);
  const viewportRef = useRef<HTMLDivElement>(null);
  const assContainerRef = useRef<HTMLDivElement>(null);
  const pgsCanvasRef = useRef<HTMLCanvasElement>(null);

  const mediaKey = `${itemId}:${assetId ?? 0}:${versionId ?? 0}:${restart ? 'restart' : 'resume'}`;
  const prevMediaKeyRef = useRef(mediaKey);

  // Pure UI / modal state local to the page shell.
  const [hoveringControls, setHoveringControls] = useState(false);
  const [controlsFocused, setControlsFocused] = useState(false);
  const [isScrubbing, setIsScrubbing] = useState(false);
  const [showShortcuts, setShowShortcuts] = useState(false);
  const [showStats, setShowStats] = useState(false);
  const [showEpisodes, setShowEpisodes] = useState(false);
  const [activePanel, setActivePanel] = useState<PlayerPanelId>(null);
  const [panelTriggerKey, setPanelTriggerKey] = useState<PanelTriggerKey | null>(null);
  const [subtitleTuneReturnPanel, setSubtitleTuneReturnPanel] = useState<'subtitles' | 'more'>('subtitles');
  const [panelAnchor, setPanelAnchor] = useState<PanelAnchor | null>(null);
  const [resumedFromMs, setResumedFromMs] = useState(0);
  const [resumeDismissed, setResumeDismissed] = useState(false);
  const [danmakuAutoEnable] = useState(loadDanmakuAutoEnable);
  const [danmakuOptedIn, setDanmakuOptedIn] = useState(danmakuAutoEnable);
  const [danmakuOffsetSec, setDanmakuOffsetSec] = useState(0);
  const [danmakuAppearance, setDanmakuAppearance] = useState(loadDanmakuAppearance);
  const [ambientLightEnabled, setAmbientLightEnabled] = useState(loadAmbientLightEnabled);
  const [videoFit, setVideoFit] = useState<VideoFitMode>('contain');
  const [pauseInfoVisible, setPauseInfoVisible] = useState(false);
  const [pauseInfoPosMs, setPauseInfoPosMs] = useState(0);
  const ambientLightEnabledRef = useRef(ambientLightEnabled);
  ambientLightEnabledRef.current = ambientLightEnabled;
  const activePanelRef = useRef(activePanel);
  activePanelRef.current = activePanel;
  const showEpisodesRef = useRef(showEpisodes);
  showEpisodesRef.current = showEpisodes;
  const showShortcutsRef = useRef(showShortcuts);
  showShortcutsRef.current = showShortcuts;
  const handleToggleAmbientLight = useCallback(() => {
    const next = !ambientLightEnabledRef.current;
    ambientLightEnabledRef.current = next;
    saveAmbientLightEnabled(next);
    setAmbientLightEnabled(next);
  }, []);
  const handleDanmakuAppearance = useCallback((appearance: DanmakuAppearance) => {
    setDanmakuAppearance(appearance);
    saveDanmakuAppearance(appearance);
  }, []);
  const [fetchedSeries, setFetchedSeries] = useState<{
    id: number;
    title?: string;
    tmdbId?: number;
  } | null>(null);

  const flashHudRef = useRef<(label: string, icon?: IconName) => void>(() => undefined);
  const {
    localSubtitle,
    setLocalSubtitle,
    isDraggingSubtitle,
    localSubInputRef,
    loadLocalSubtitleFile,
    clearLocalSubtitle,
    pickLocalSubtitle,
    dragHandlers,
  } = useLocalSubtitleDrop({ flashHudRef, onNotify });

  // Reset per-episode modal/UI state before paint when switching episodes so
  // PlayerPage never needs to remount (preserving active fullscreen across Up Next).
  useLayoutEffect(() => {
    if (prevMediaKeyRef.current === mediaKey) return;
    prevMediaKeyRef.current = mediaKey;
    setControlsFocused(false);
    setShowShortcuts(false);
    setShowEpisodes(false);
    setActivePanel(null);
    setPanelTriggerKey(null);
    setPanelAnchor(null);
    setResumedFromMs(0);
    setResumeDismissed(false);
    setLocalSubtitle(null);
    setDanmakuOffsetSec(0);
    setIsScrubbing(false);
    resetScrubRef.current();
  }, [mediaKey, setLocalSubtitle, resetScrubRef]);

  const {
    subStyle,
    subFontScale,
    subBgOpacity,
    subBottomOffset,
    subBrightness,
    flushDebouncedPrefs,
    handleInlineSubStyle,
    handleInlineSubFontScale,
    handleInlineSubBgOpacity,
    handleInlineSubBottomOffset,
    handleInlineSubBrightness,
    playerStageStyle,
  } = subtitlePrefs;

  const {
    item,
    session,
    initialAutoSkip,
    phase,
    loading,
    buffering,
    error,
    previousEpisode,
    nextEpisode,
    hasMultipleEpisodes,
    selectedSubIdx,
    secondarySubIdx,
    subtitleOffsetMs,
    paused,
    autoplayBlocked,
    ended,
    nightMode,
    durationMs,
    playbackRate,
  } = usePlayerSelector(
    (s) => ({
      item: s.item,
      session: s.session,
      initialAutoSkip: s.initialAutoSkip,
      phase: s.phase,
      loading: s.loading,
      buffering: s.buffering,
      error: s.error,
      previousEpisode: s.previousEpisode,
      nextEpisode: s.nextEpisode,
      hasMultipleEpisodes: s.seriesEpisodes.length > 1,
      selectedSubIdx: s.selectedSubIdx,
      secondarySubIdx: s.secondarySubIdx,
      subtitleOffsetMs: s.subtitleOffsetMs,
      paused: s.paused,
      autoplayBlocked: s.autoplayBlocked,
      ended: s.ended,
      nightMode: s.nightMode,
      durationMs: s.durationMs,
      playbackRate: s.playbackRate,
    }),
    shallowEqual,
  );

  // Track initial resume position so the "[↻ 从头播放]" pill shows while paused until user seeks/restarts.
  useEffect(() => {
    if (session?.item_id !== itemId || restart) return;
    const rawResumeMs = initialAutoSkip ? initialAutoSkip.fromMs : session.position_ms;
    if (rawResumeMs > 0 && resumedFromMs === 0) {
      setResumedFromMs(rawResumeMs);
    }
  }, [session?.item_id, session?.position_ms, initialAutoSkip, itemId, restart, resumedFromMs]);

  const { playbackClock } = controller;
  const currentItem = item?.id === itemId ? item : null;
  const danmakuMovie = currentItem?.kind === 'movie' ? currentItem : null;
  const danmakuEpisode = currentItem?.kind === 'episode' ? currentItem : null;
  const seriesId = danmakuEpisode?.series_id;

  const queryCache = useQueryCache();
  const cachedSeries = seriesId ? queryCache.getQueryData<ItemDetail>(['item', seriesId]) : undefined;
  const resolvedSeries =
    seriesId && fetchedSeries?.id === seriesId
      ? fetchedSeries
      : seriesId && cachedSeries
        ? {
            id: seriesId,
            title: cachedSeries.title,
            tmdbId: Number(cachedSeries.external_ids?.tmdb) || undefined,
          }
        : null;

  // Always load parent series title for episodes (even when danmaku is disabled) so top bar H1 shows series title.
  useEffect(() => {
    if (!seriesId || resolvedSeries) return;
    let cancelled = false;
    void queryCache
      .fetch(['item', seriesId], (signal) => api.getItem(seriesId, signal), {
        staleTimeMs: 60_000,
      })
      .then((series) => {
        if (!cancelled) {
          setFetchedSeries({
            id: seriesId,
            title: series.title,
            tmdbId: Number(series.external_ids?.tmdb) || undefined,
          });
        }
      })
      .catch(() => {
        if (!cancelled) setFetchedSeries({ id: seriesId });
      });
    return () => {
      cancelled = true;
    };
  }, [seriesId, resolvedSeries, queryCache]);

  const signedArtwork =
    cachedSeries?.artwork_urls?.poster ||
    cachedSeries?.poster_url ||
    currentItem?.artwork_urls?.poster ||
    currentItem?.poster_url;
  const artworkKey = cachedSeries?.id ?? seriesId ?? currentItem?.id;
  const [artAccent, setArtAccent] = useState<{ key: number; color: string }>();
  const activeAccent = artAccent?.key === artworkKey ? artAccent?.color : undefined;

  const danmakuTarget: DanmakuTarget | null = danmakuMovie
    ? {
        key: mediaKey,
        kind: 'movie',
        title: danmakuMovie.title,
        tmdbId: Number(danmakuMovie.external_ids?.tmdb) || undefined,
      }
    : danmakuEpisode && resolvedSeries?.title
      ? {
          key: mediaKey,
          kind: 'episode',
          title: resolvedSeries.title,
          tmdbId: resolvedSeries.tmdbId,
          seasonNumber: danmakuEpisode.group_num,
          episodeNumber: danmakuEpisode.item_num,
        }
      : null;
  const danmaku = useDanmaku(danmakuTarget, danmakuAutoEnable);
  const canUseDanmaku = Boolean(session && (danmakuMovie || seriesId));

  const plannedSubtitleInitialSec = session
    ? controller.toElementSec(controller.getLatestPositionMs())
    : 0;

  const { vttBlobUrl, primaryVttLines, resolvedSubtitleKind } = useSubtitleRenderer({
    videoRef,
    assContainerRef,
    pgsCanvasRef,
    session,
    selectedSubIdx,
    localSubtitle,
    initialTimeSec: plannedSubtitleInitialSec,
    subtitleOffsetMs: computeSubtitleOffsetMs(session, subtitleOffsetMs, {
      isLocal: Boolean(localSubtitle),
    }),
    subBottomOffset,
    videoFit,
    onNotify,
    onFallbackRenegotiate: controller.requestRenegotiate,
  });

  const dismissResumePill = useCallback(() => {
    setResumeDismissed(true);
  }, []);

  const seekToMs = useCallback(
    (targetMs: number) => {
      const video = videoRef.current;
      if (!video) return;
      setResumeDismissed(true);
      controller.seekPresentation(video, targetMs);
    },
    [controller, videoRef],
  );

  const handleRestartFromBeginning = useCallback(() => {
    const video = videoRef.current;
    setResumeDismissed(true);
    if (!video) return;
    controller.seekPresentation(video, 0);
    if (video.paused || video.ended) {
      void video.play().catch(() => undefined);
    }
  }, [controller, videoRef]);

  const {
    upNextVisible,
    autoPlayNext,
    nextEpisodeThumbUrl,
    activeMarker,
    undoAutoSkip,
    handleUndoAutoSkip,
    dismissUpNext,
    handlePlayNextEpisode,
    handleToggleAutoPlayNext,
  } = useUpNextAndMarkers({
    itemId,
    session,
    initialAutoSkip,
    nextEpisode,
    loading,
    error,
    playbackClock,
    durationMs,
    ended,
    prefs,
    onUpdatePrefs,
    onPlayItem,
    flushDebouncedPrefs,
    sendStopOnce: controller.sendStopOnce,
    seekToMs,
    onNotify,
  });

  const allowManualHide =
    !loading &&
    !error &&
    activePanel === null &&
    !showShortcuts &&
    !showEpisodes &&
    !upNextVisible;

  const canAutoHide =
    allowManualHide &&
    !paused &&
    !showStats &&
    !isScrubbing &&
    !hoveringControls &&
    !controlsFocused;

  const { hudFeedbackStore, flashHud, isChromeHidden, wakeChrome, toggleChromeIdleOnTap } =
    usePlayerChrome(canAutoHide, allowManualHide);
  flashHudRef.current = flashHud;

  // Separate 4-second pause-info inactivity timer (leaves 3s playback auto-hide untouched).
  const canShowPauseInfo =
    phase === 'ready' &&
    paused &&
    !loading &&
    !buffering &&
    !error &&
    !ended &&
    !autoplayBlocked &&
    activePanel === null &&
    !showEpisodes &&
    !showShortcuts &&
    !upNextVisible &&
    !isScrubbing;

  useEffect(() => {
    if (!canShowPauseInfo) {
      setPauseInfoVisible(false);
      return undefined;
    }
    let timer = 0;
    const arm = () => {
      window.clearTimeout(timer);
      timer = window.setTimeout(() => {
        setPauseInfoPosMs(playbackClock.getPositionMs());
        setPauseInfoVisible(true);
      }, 4_000);
    };
    const onActivity = () => {
      setPauseInfoVisible(false);
      arm();
    };
    arm();
    window.addEventListener('pointermove', onActivity, { passive: true });
    window.addEventListener('pointerdown', onActivity, { passive: true });
    window.addEventListener('keydown', onActivity);
    window.addEventListener('touchstart', onActivity, { passive: true });
    return () => {
      window.clearTimeout(timer);
      window.removeEventListener('pointermove', onActivity);
      window.removeEventListener('pointerdown', onActivity);
      window.removeEventListener('keydown', onActivity);
      window.removeEventListener('touchstart', onActivity);
    };
  }, [canShowPauseInfo, playbackClock]);

  const hasCustomSubtitleOverlay = Boolean(
    secondarySubIdx >= 0 ||
      (resolvedSubtitleKind !== null && resolvedSubtitleKind !== 'vtt'),
  );

  const stageStyle = useMemo<CSSProperties>(
    () =>
      activeAccent
        ? ({ ...playerStageStyle, '--player-art-accent': activeAccent } as CSSProperties)
        : playerStageStyle,
    [activeAccent, playerStageStyle],
  );

  const {
    longPressBoostRate,
    isFullscreen,
    togglePlayPause,
    seekByMs,
    updateVolume,
    toggleMute,
    updatePlaybackRate,
    toggleFullscreen,
    togglePip,
    toggleNightAudio,
    setVideoFitMode,
    cycleVideoFit,
    handleTemporarySpeedChange,
    isVideoPaused,
  } = usePlayerTransport({
    controller,
    stageRef,
    viewportRef,
    videoRef,
    videoFit,
    onVideoFitChange: setVideoFit,
    hasCustomSubtitleOverlay,
    subStyle,
    playerStageStyle: stageStyle,
    onUserSeek: dismissResumePill,
    flashHud,
    onNotify,
  });

  const handleCloseSubtitleTune = useCallback(() => {
    setActivePanel((current) => (current === 'subtitle-tune' ? null : current));
  }, []);

  const {
    qualityOptions,
    activeQualityOptionId,
    activeSubtitleTrack,
    secondarySubCandidates,
    handleSubtitleChange,
    cycleSubtitles,
    handleAudioChange,
    handleQualityChange,
  } = usePlayerTracksAndQuality({
    setLocalSubtitle,
    onCloseSubtitleTune: handleCloseSubtitleTune,
    flashHud,
    onNotify,
  });

  const effectiveDurationMs = Math.max(durationMs, session?.duration_ms ?? 0, 1);

  const { chapters, activeChapter } = useChapterMarkers(session?.markers, playbackClock);

  const handleExit = useCallback(() => {
    flushDebouncedPrefs();
    controller.sendStopOnce();
    onExit();
  }, [flushDebouncedPrefs, controller, onExit]);

  const triggerSkipActiveMarker = useCallback(() => {
    if (!activeMarker) return;
    seekToMs(activeMarker.end_ms);
    flashHud(`已跳过${formatMarkerNounZh(activeMarker)}`, 'skipForward');
  }, [activeMarker, seekToMs, flashHud]);

  const handlePlayPreviousEpisode = useCallback(() => {
    if (!previousEpisode || !onPlayItem) return;
    flushDebouncedPrefs();
    controller.sendStopOnce();
    onPlayItem(previousEpisode.id, false);
  }, [previousEpisode, onPlayItem, flushDebouncedPrefs, controller]);

  const hasEpisodes = Boolean(hasMultipleEpisodes && onPlayItem);

  const handleSelectEpisodeFromDrawer = useCallback(
    (episodeId: number) => {
      if (!onPlayItem) return;
      setShowEpisodes(false);
      flushDebouncedPrefs();
      controller.sendStopOnce();
      onPlayItem(episodeId, false);
    },
    [onPlayItem, flushDebouncedPrefs, controller],
  );

  const handleSetActivePanel = useCallback((panel: PlayerPanelId) => {
    const current = activePanelRef.current;
    activePanelRef.current = panel;
    setActivePanel(panel);
    if (panel === null) {
      setPanelTriggerKey(null);
      return;
    }
    if (panel === 'subtitle-tune') {
      setSubtitleTuneReturnPanel(current === 'more' ? 'more' : 'subtitles');
    }
    if (isDirectPanelTrigger(panel)) {
      setPanelTriggerKey(panel);
    } else {
      setPanelTriggerKey((prev) => prev ?? defaultTriggerForPanel(panel));
    }
    setShowEpisodes(false);
    setShowShortcuts(false);
  }, []);

  const handleTogglePanel = useCallback((panel: Exclude<PlayerPanelId, null>) => {
    const current = activePanelRef.current;
    const matchesGroup =
      current === panel ||
      (panel === 'subtitles' && current === 'subtitle-tune') ||
      (panel === 'more' && current === 'chapters');
    const next = matchesGroup ? null : panel;
    activePanelRef.current = next;
    setActivePanel(next);
    if (next === null) {
      setPanelTriggerKey(null);
      return;
    }
    if (isDirectPanelTrigger(next)) {
      setPanelTriggerKey(next);
    } else {
      setPanelTriggerKey((prev) => prev ?? defaultTriggerForPanel(next));
    }
    setShowEpisodes(false);
    setShowShortcuts(false);
  }, []);

  useLayoutEffect(() => {
    if (activePanel === null || layoutMode !== 'desktop') {
      if (activePanel === null) setPanelTriggerKey(null);
      setPanelAnchor(null);
      return undefined;
    }
    const trigger = panelTriggerKey ?? defaultTriggerForPanel(activePanel);
    const recompute = () => {
      const next = computePanelAnchor(stageRef.current, trigger, activePanel);
      setPanelAnchor((prev) => (panelAnchorsEqual(prev, next) ? prev : next));
    };
    recompute();
    window.addEventListener('resize', recompute);
    let observer: ResizeObserver | null = null;
    if (typeof ResizeObserver !== 'undefined' && stageRef.current) {
      observer = new ResizeObserver(recompute);
      observer.observe(stageRef.current);
    }
    return () => {
      window.removeEventListener('resize', recompute);
      observer?.disconnect();
    };
  }, [activePanel, panelTriggerKey, isFullscreen, layoutMode]);

  const handleToggleDanmakuShortcut = useCallback(() => {
    if (!danmakuOptedIn && !danmaku.enabled) {
      handleSetActivePanel('danmaku');
      return;
    }
    const next = !danmaku.enabled;
    danmaku.setEnabled(next);
    flashHud(next ? '已开启弹幕' : '已关闭弹幕', 'danmaku');
  }, [danmakuOptedIn, danmaku, handleSetActivePanel, flashHud]);

  const {
    handleVideoPointerDown,
    handleVideoPointerMove,
    handleVideoPointerUpOrCancel,
    handleVideoClick,
  } = usePlayerInput({
    controller,
    showShortcuts,
    setShowShortcuts,
    showStats,
    setShowStats,
    showEpisodes,
    setShowEpisodes,
    hasEpisodes,
    activePanel,
    setActivePanel,
    canUseDanmaku,
    onToggleDanmakuShortcut: handleToggleDanmakuShortcut,
    effectiveDurationMs,
    pipSupported,
    activeMarker,
    upNextVisible,
    nextEpisode,
    hasOnPlayItem: Boolean(onPlayItem),
    handleExit,
    wakeChrome,
    toggleChromeIdleOnTap,
    flashHud,
    togglePlayPause,
    seekByMs,
    seekToMs,
    updateVolume,
    updatePlaybackRate,
    toggleMute,
    toggleNightAudio,
    cycleSubtitles,
    toggleFullscreen,
    togglePip,
    cycleVideoFit,
    onTemporarySpeedChange: handleTemporarySpeedChange,
    isVideoPaused,
    triggerSkipActiveMarker,
    handlePlayNextEpisode,
  });

  const mediaArtworkUrl = useMemo(
    () => safeResolveMediaUrl(api, item?.backdrop_url || item?.poster_url) ?? '',
    [item?.backdrop_url, item?.poster_url],
  );
  const signedArtworkSrc = useMemo(
    () => safeResolveMediaUrl(api, signedArtwork),
    [signedArtwork],
  );

  const timelineOffsets = computeTimelineOffsets(session);

  useMediaSession({
    itemId,
    item,
    artworkUrl: mediaArtworkUrl,
    videoRef,
    getLatestPositionMs: controller.getLatestPositionMs,
    prerollMs: timelineOffsets.mediaSessionPrerollMs,
    paused,
    durationMs: effectiveDurationMs,
    playbackRate,
    previousEpisode,
    nextEpisode,
    hasOnPlayItem: Boolean(onPlayItem),
    onPlay: () => {
      const v = videoRef.current;
      if (v && v.paused) {
        void v.play().catch(() => undefined);
      }
    },
    onPause: () => {
      const v = videoRef.current;
      if (v && !v.paused) {
        v.pause();
      }
    },
    onSeekByMs: (deltaMs) => seekByMs(deltaMs, false),
    onSeekToMs: (targetMs) => seekToMs(targetMs),
    onPreviousEpisode: handlePlayPreviousEpisode,
    onNextEpisode: handlePlayNextEpisode,
  });

  const handleToggleWatched = useCallback(async () => {
    if (!item) return;
    try {
      const updated = await controller.toggleWatched();
      if (updated) {
        onNotify(updated.watched ? '已标记为已看' : '已标记为未看');
      }
    } catch {
      onNotify('无法更新观看状态');
    }
  }, [item, controller, onNotify]);

  const handleToggleFavorite = useCallback(async () => {
    if (!item) return;
    try {
      const updated = await controller.toggleFavorite();
      if (updated) {
        onNotify(updated.favorite ? '已加入收藏' : '已取消收藏');
      }
    } catch {
      onNotify('无法更新收藏状态');
    }
  }, [item, controller, onNotify]);

  const handleCloseShortcuts = useCallback(() => setShowShortcuts(false), []);
  const handleCloseEpisodes = useCallback(() => setShowEpisodes(false), []);
  const handleCloseStats = useCallback(() => setShowStats(false), []);
  const handleToggleEpisodes = useCallback(() => {
    const next = !showEpisodesRef.current;
    showEpisodesRef.current = next;
    setShowEpisodes(next);
    if (next) {
      activePanelRef.current = null;
      setActivePanel(null);
      showShortcutsRef.current = false;
      setShowShortcuts(false);
    }
  }, []);
  const handleToggleStats = useCallback(() => setShowStats((v) => !v), []);
  const handleToggleShortcuts = useCallback(() => {
    const next = !showShortcutsRef.current;
    showShortcutsRef.current = next;
    setShowShortcuts(next);
    if (next) {
      activePanelRef.current = null;
      setActivePanel(null);
      showEpisodesRef.current = false;
      setShowEpisodes(false);
    }
  }, []);
  const handleToggleMorePanel = useCallback(() => handleTogglePanel('more'), [handleTogglePanel]);
  const handleToggleDanmakuPanel = useCallback(
    () => handleTogglePanel('danmaku'),
    [handleTogglePanel],
  );
  const handleToggleWatchedClick = useCallback(() => {
    void handleToggleWatched();
  }, [handleToggleWatched]);
  const handleToggleFavoriteClick = useCallback(() => {
    void handleToggleFavorite();
  }, [handleToggleFavorite]);
  const handlePlaybackRateSelect = useCallback(
    (rate: number) => updatePlaybackRate(rate, true),
    [updatePlaybackRate],
  );
  const handleControlPlayPause = useCallback(() => togglePlayPause(false), [togglePlayPause]);
  const handleControlSeekByMs = useCallback(
    (deltaMs: number) => seekByMs(deltaMs, true),
    [seekByMs],
  );
  const handleControlMute = useCallback(() => toggleMute(false), [toggleMute]);
  const handleControlVolume = useCallback(
    (nextVol: number) => updateVolume(nextVol, false),
    [updateVolume],
  );
  const handleDanmakuOptIn = useCallback(() => setDanmakuOptedIn(true), []);

  const hasLocalSubtitle = localSubtitle !== null;
  const nativeTrackLabel = useMemo(() => {
    if (activeSubtitleTrack) {
      const { title, detail } = formatSubtitleOptionParts(activeSubtitleTrack);
      return detail ? `${title} · ${detail}` : title;
    }
    return localSubtitle?.label || '字幕';
  }, [activeSubtitleTrack, localSubtitle?.label]);
  const canUpdatePrefs = Boolean(onUpdatePrefs);
  const nightAudioActive = nightMode;

  const showResumePill =
    resumedFromMs > 0 &&
    !resumeDismissed &&
    phase === 'ready' &&
    paused &&
    !ended &&
    !loading &&
    !error &&
    activePanel === null &&
    !showEpisodes &&
    !showShortcuts &&
    !upNextVisible;

  const uiContextValue = useMemo<PlayerUIContextValue>(
    () => ({
      videoRef,
      resetScrubRef,
      hudFeedbackStore,
      itemId,
      layoutMode,
      isFullscreen,
      pipSupported,
      effectiveDurationMs,
      chapters,
      nightAudioActive,
      ambientLightEnabled,
      videoFit,
      hasEpisodes,
      showEpisodes,
      showStats,
      showShortcuts,
      showResumePill,
      qualityOptions,
      activeQualityOptionId,
      secondarySubCandidates,
      hasLocalSubtitle,
      localSubtitleLabel: localSubtitle?.label,
      canUpdatePrefs,
      subStyle,
      subFontScale,
      subBgOpacity,
      subBottomOffset,
      subBrightness,
      activePanel,
      panelAnchor,
      subtitleTuneReturnPanel,
      undoAutoSkip,
      upNextVisible,
      nextEpisodeThumbUrl,
      autoPlayNext,
      onHoverChange: setHoveringControls,
      onFocusChange: setControlsFocused,
      onWakeChrome: wakeChrome,
      onScrubbingChange: setIsScrubbing,
      onSetActivePanel: handleSetActivePanel,
      onTogglePanel: handleTogglePanel,
      onTogglePlayPause: handleControlPlayPause,
      onSeekByMs: handleControlSeekByMs,
      onRestartFromBeginning: handleRestartFromBeginning,
      onToggleMute: handleControlMute,
      onVolumeChange: handleControlVolume,
      onSelectChapter: seekToMs,
      onQualityChange: handleQualityChange,
      onAudioChange: handleAudioChange,
      onSubtitleChange: handleSubtitleChange,
      onPickLocalSubtitle: pickLocalSubtitle,
      onClearLocalSubtitle: clearLocalSubtitle,
      onSubStyleChange: handleInlineSubStyle,
      onSubFontScaleChange: handleInlineSubFontScale,
      onSubBgOpacityChange: handleInlineSubBgOpacity,
      onSubBottomOffsetChange: handleInlineSubBottomOffset,
      onSubBrightnessChange: handleInlineSubBrightness,
      onPlaybackRateChange: handlePlaybackRateSelect,
      onToggleEpisodes: handleToggleEpisodes,
      onToggleStats: handleToggleStats,
      onToggleShortcuts: handleToggleShortcuts,
      onCloseShortcuts: handleCloseShortcuts,
      onToggleWatched: handleToggleWatchedClick,
      onToggleFavorite: handleToggleFavoriteClick,
      onToggleNightAudio: toggleNightAudio,
      onToggleAmbientLight: handleToggleAmbientLight,
      onSetVideoFit: setVideoFitMode,
      onTogglePip: togglePip,
      onToggleFullscreen: toggleFullscreen,
      onExit: handleExit,
      onSkipActiveMarker: triggerSkipActiveMarker,
      onUndoAutoSkip: handleUndoAutoSkip,
      onPlayNextEpisode: handlePlayNextEpisode,
      onDismissUpNext: dismissUpNext,
      onToggleAutoPlayNext: handleToggleAutoPlayNext,
    }),
    [
      videoRef,
      resetScrubRef,
      hudFeedbackStore,
      itemId,
      layoutMode,
      isFullscreen,
      pipSupported,
      effectiveDurationMs,
      chapters,
      nightAudioActive,
      ambientLightEnabled,
      videoFit,
      hasEpisodes,
      showEpisodes,
      showStats,
      showShortcuts,
      showResumePill,
      qualityOptions,
      activeQualityOptionId,
      secondarySubCandidates,
      hasLocalSubtitle,
      localSubtitle?.label,
      canUpdatePrefs,
      subStyle,
      subFontScale,
      subBgOpacity,
      subBottomOffset,
      subBrightness,
      activePanel,
      panelAnchor,
      subtitleTuneReturnPanel,
      undoAutoSkip,
      upNextVisible,
      nextEpisodeThumbUrl,
      autoPlayNext,
      wakeChrome,
      handleSetActivePanel,
      handleTogglePanel,
      handleControlPlayPause,
      handleControlSeekByMs,
      handleRestartFromBeginning,
      handleControlMute,
      handleControlVolume,
      seekToMs,
      handleQualityChange,
      handleAudioChange,
      handleSubtitleChange,
      pickLocalSubtitle,
      clearLocalSubtitle,
      handleInlineSubStyle,
      handleInlineSubFontScale,
      handleInlineSubBgOpacity,
      handleInlineSubBottomOffset,
      handleInlineSubBrightness,
      handlePlaybackRateSelect,
      handleToggleEpisodes,
      handleToggleStats,
      handleToggleShortcuts,
      handleCloseShortcuts,
      handleToggleWatchedClick,
      handleToggleFavoriteClick,
      toggleNightAudio,
      handleToggleAmbientLight,
      setVideoFitMode,
      togglePip,
      toggleFullscreen,
      handleExit,
      triggerSkipActiveMarker,
      handleUndoAutoSkip,
      handlePlayNextEpisode,
      dismissUpNext,
      handleToggleAutoPlayNext,
    ],
  );

  const hudContextValue = useMemo<PlayerHudContextValue>(
    () => ({
      isChromeHidden,
      activeChapter,
      activeMarker,
    }),
    [isChromeHidden, activeChapter, activeMarker],
  );

  const danmakuBusy =
    danmaku.enabled &&
    ((!danmakuTarget && !(resolvedSeries && !resolvedSeries.title)) ||
      danmaku.status === 'searching' ||
      danmaku.status === 'loading');
  const danmakuNeedsAttention =
    danmaku.enabled &&
    (Boolean(resolvedSeries && !resolvedSeries.title) ||
      danmaku.status === 'matching' ||
      danmaku.status === 'error');
  const danmakuOpen = activePanel === 'danmaku';
  const danmakuControl = useMemo(
    () =>
      canUseDanmaku ? (
        <DanmakuTrigger
          enabled={danmaku.enabled}
          open={danmakuOpen}
          busy={danmakuBusy}
          needsAttention={danmakuNeedsAttention}
          onToggle={handleToggleDanmakuPanel}
        />
      ) : undefined,
    [
      canUseDanmaku,
      danmaku.enabled,
      danmakuOpen,
      danmakuBusy,
      danmakuNeedsAttention,
      handleToggleDanmakuPanel,
    ],
  );

  const hideMediaOverlays = Boolean(error || ended || (autoplayBlocked && paused));

  return (
    <PlayerUIProvider value={uiContextValue}>
      <PlayerHudProvider value={hudContextValue}>
        <div
          className={`player-shell player-shell--${layoutMode} ${isChromeHidden ? 'player-shell--idle' : ''} ${pauseInfoVisible ? 'player-shell--pause-info' : ''} ${hideMediaOverlays ? 'player-shell--hide-media-overlays' : ''}`}
          data-sub-style={subStyle}
          ref={stageRef}
          style={stageStyle}
          onPointerMove={(e) => {
            if (e.pointerType !== 'touch') {
              wakeChrome();
            }
          }}
          onPointerDown={(e) => {
            if (e.pointerType !== 'touch') {
              wakeChrome();
            }
          }}
          {...dragHandlers}
        >
          {signedArtworkSrc && artworkKey !== undefined && !activeAccent && (
            <img
              key={signedArtworkSrc}
              hidden
              alt=""
              decoding="async"
              fetchPriority="low"
              src={signedArtworkSrc}
              onLoad={(event) => {
                const color = readArtworkAccent(event.currentTarget);
                if (color) setArtAccent({ key: artworkKey, color });
              }}
            />
          )}
          <input
            ref={localSubInputRef}
            type="file"
            accept=".srt,.vtt,.ass,.ssa,.sup"
            style={{ display: 'none' }}
            onChange={(e) => {
              const f = e.target.files?.[0];
              e.target.value = '';
              if (f) {
                void loadLocalSubtitleFile(f);
              }
            }}
          />
          <div className="player-viewport" ref={viewportRef}>
            {ambientLightEnabled && videoFit !== 'cover' && videoFit !== 'fill' && (
              <Suspense fallback={null}>
                <AmbientLight
                  enabled={ambientLightEnabled}
                  videoRef={videoRef}
                  viewportRef={viewportRef}
                  videoFit={videoFit}
                  layoutMode={layoutMode}
                  sourceKey={`${mediaKey}:${session?.playback_id ?? ''}`}
                />
              </Suspense>
            )}
            <div className="player-media-frame">
              <video
                ref={videoRef}
                className={`player-video ${videoFit !== 'contain' ? `player-video--${videoFit}` : ''}`}
                playsInline
                preload="metadata"
                onPointerDown={handleVideoPointerDown}
                onPointerMove={handleVideoPointerMove}
                onPointerUp={handleVideoPointerUpOrCancel}
                onPointerCancel={handleVideoPointerUpOrCancel}
                onPointerLeave={handleVideoPointerUpOrCancel}
                onClick={handleVideoClick}
              >
                {vttBlobUrl && (
                  <track
                    key={vttBlobUrl}
                    kind="subtitles"
                    src={vttBlobUrl}
                    srcLang={activeSubtitleTrack?.language || 'und'}
                    label={nativeTrackLabel}
                    default
                    onLoad={(e) => {
                      const tt = e.currentTarget.track;
                      if (tt) {
                        tt.mode = 'showing';
                      }
                    }}
                  />
                )}
              </video>

              {!hideMediaOverlays && danmaku.enabled && danmaku.comments.length > 0 && (
                <Suspense fallback={null}>
                  <DanmakuOverlay
                    comments={danmaku.comments}
                    videoRef={videoRef}
                    videoFit={videoFit}
                    layoutMode={layoutMode}
                    isChromeHidden={isChromeHidden}
                    subBottomOffset={subBottomOffset}
                    subFontScale={subFontScale}
                    offsetSec={danmakuOffsetSec}
                    appearance={danmakuAppearance}
                  />
                </Suspense>
              )}
              <div ref={assContainerRef} style={{ display: 'contents' }} aria-hidden="true" />
              <canvas
                ref={pgsCanvasRef}
                className="player-ass-canvas"
                data-subtitle-layer="bitmap"
                aria-hidden="true"
              />
            </div>

            {!hideMediaOverlays && <PrimarySubtitleOverlay lines={primaryVttLines} />}
            {!hideMediaOverlays && <SecondarySubtitleOverlay videoRef={videoRef} />}

            <PauseInfo
              visible={pauseInfoVisible}
              item={currentItem}
              seriesTitle={resolvedSeries?.title}
              positionMs={pauseInfoPosMs}
              durationMs={durationMs || session?.duration_ms || 0}
              playbackRate={playbackRate}
              layoutMode={layoutMode}
            />

            <PlayerOverlays />

            {longPressBoostRate !== null && (
              <div
                className="player-speed-boost-pill"
                data-testid="player-speed-boost-pill"
                aria-live="polite"
              >
                <Icon name="skipForwardDouble" size={14} />
                <span>{longPressBoostRate}× 倍速</span>
              </div>
            )}

            {isDraggingSubtitle && (
              <div className="player-drop-overlay" data-testid="player-subtitle-drop-overlay">
                <div className="player-drop-overlay__card">
                  <Icon name="subtitles" size={28} />
                  <strong>拖放字幕文件即可载入</strong>
                  <span>支持 .srt、.vtt、.ass、.ssa、.sup（仅本地载入）</span>
                </div>
              </div>
            )}

            {showEpisodes && (
              <Suspense fallback={null}>
                <PlayerEpisodeDrawer
                  open={showEpisodes}
                  currentItemId={itemId}
                  onSelectEpisode={handleSelectEpisodeFromDrawer}
                  onClose={handleCloseEpisodes}
                />
              </Suspense>
            )}

            {showStats && (
              <Suspense fallback={null}>
                <PlayerStatsOverlay
                  open={showStats}
                  videoRef={videoRef}
                  onClose={handleCloseStats}
                />
              </Suspense>
            )}
          </div>

          <PlayerTopBar
            itemId={itemId}
            seriesTitle={resolvedSeries?.title}
            settingsOpen={activePanel === 'more' || activePanel === 'chapters'}
            onExit={handleExit}
            onToggleSettings={handleToggleMorePanel}
            onHoverChange={setHoveringControls}
            onFocusChange={setControlsFocused}
            onWakeChrome={wakeChrome}
          />

          <PlayerControlsBar
            itemId={itemId}
            seriesTitle={resolvedSeries?.title}
            danmakuControl={danmakuControl}
          />

          {activePanel !== null && (
            <button
              type="button"
              className="player-panel-dismiss"
              tabIndex={-1}
              aria-label="关闭播放菜单"
              onClick={() => handleSetActivePanel(null)}
            />
          )}

          <MobileActionSheet />

          {activePanel === 'danmaku' && canUseDanmaku && (
            <Suspense fallback={null}>
              <DanmakuPanel
                danmaku={danmaku}
                target={danmakuTarget}
                metadataError={Boolean(resolvedSeries && !resolvedSeries.title)}
                anchor={panelAnchor}
                layoutMode={layoutMode}
                onRetryMetadata={() => setFetchedSeries(null)}
                onOptIn={handleDanmakuOptIn}
                offsetSec={danmakuOffsetSec}
                onOffset={setDanmakuOffsetSec}
                appearance={danmakuAppearance}
                onAppearance={handleDanmakuAppearance}
              />
            </Suspense>
          )}
        </div>
      </PlayerHudProvider>
    </PlayerUIProvider>
  );
}
