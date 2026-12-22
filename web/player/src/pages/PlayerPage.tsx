import {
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
import { api, type ItemDetail } from '../lib/api.ts';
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
  formatVideoFitLabelZh,
} from './player/playerLabels.ts';
import {
  PlayerHudProvider,
  PlayerUIProvider,
  type PlayerHudContextValue,
  type PlayerUIContextValue,
} from './player/playerUIContext.tsx';
import { computeSubtitleOffsetMs, computeTimelineOffsets } from './player/sessionNegotiator.ts';
import type {
  PanelAnchor,
  PanelTriggerKey,
  PlayerLayoutMode,
  PlayerPageProps,
  PlayerPanelId,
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
import {
  loadDanmakuAppearance,
  loadDanmakuAutoEnable,
  saveDanmakuAppearance,
  type DanmakuAppearance,
} from '../lib/danmaku/appearance.ts';
import type { DanmakuTarget } from '../lib/danmaku/source.ts';
import { AmbientLight } from './player/AmbientLight.tsx';
import { DanmakuPanel, DanmakuTrigger } from './player/DanmakuControls.tsx';
import { DanmakuOverlay } from './player/DanmakuOverlay.tsx';
import { PauseInfo } from './player/PauseInfo.tsx';
import { PlayerControlsBar } from './player/PlayerControlsBar.tsx';
import { useDanmaku } from './player/useDanmaku.ts';
import { PlayerEpisodeDrawer } from './player/PlayerEpisodeDrawer.tsx';
import { PlayerOverlays } from './player/PlayerOverlays.tsx';
import { PlayerStatsOverlay } from './player/PlayerStatsOverlay.tsx';
import { PlayerTopBar } from './player/PlayerTopBar.tsx';
import { MobileActionSheet } from './player/overlays/MobileActionSheet.tsx';

const TOP_PANEL_TRIGGERS = new Set<PanelTriggerKey>();

function readPlayerLayoutMode(): PlayerLayoutMode {
  if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') return 'desktop';
  if (window.matchMedia('(max-width: 719px) and (orientation: portrait)').matches) return 'portrait';
  if (window.matchMedia('(max-height: 539px)').matches) return 'landscape';
  return 'desktop';
}

function usePlayerLayoutMode(): PlayerLayoutMode {
  const [mode, setMode] = useState<PlayerLayoutMode>(readPlayerLayoutMode);
  useEffect(() => {
    if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') return undefined;
    const portraitMql = window.matchMedia('(max-width: 719px) and (orientation: portrait)');
    const landscapeMql = window.matchMedia('(max-height: 539px)');
    const sync = () => setMode(readPlayerLayoutMode());
    sync();
    portraitMql.addEventListener('change', sync);
    landscapeMql.addEventListener('change', sync);
    window.addEventListener('resize', sync);
    return () => {
      portraitMql.removeEventListener('change', sync);
      landscapeMql.removeEventListener('change', sync);
      window.removeEventListener('resize', sync);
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
  const edge: 'top' | 'bottom' = TOP_PANEL_TRIGGERS.has(triggerKey) ? 'top' : 'bottom';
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
    if (edge === 'top') {
      const top = Math.round(btnRect.bottom - shellRect.top + 8);
      const controlsTop = shellEl.querySelector<HTMLElement>('.player-controls')?.getBoundingClientRect().top;
      const bottomReserve = controlsTop ? Math.max(88, Math.round(shellRect.bottom - controlsTop + 12)) : 88;
      const maxHeight = Math.max(180, Math.round(shellRect.height - top - bottomReserve));
      return { edge, left, top, maxHeight, width };
    }
    const bottom = Math.round(shellRect.bottom - btnRect.top + 12);
    const maxHeight = Math.max(180, Math.round(shellRect.height - bottom - 28));
    return { edge, left, bottom, maxHeight, width };
  }

  const fallbackLeft = Math.round(Math.max(12, shellRect.width - width - 12));
  const bottom = 86;
  return {
    edge,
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
    a.edge === b.edge &&
    a.left === b.left &&
    a.top === b.top &&
    a.bottom === b.bottom &&
    a.maxHeight === b.maxHeight &&
    a.width === b.width
  );
}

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
  const [pauseInfoVisible, setPauseInfoVisible] = useState(false);
  const [pauseInfoPosMs, setPauseInfoPosMs] = useState(0);
  const handleToggleAmbientLight = useCallback(() => {
    setAmbientLightEnabled((prev) => {
      const next = !prev;
      saveAmbientLightEnabled(next);
      return next;
    });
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
    durationMs,
    playbackRate,
  } = usePlayerSelector(
    (s) => ({
      item: s.item,
      session: s.session,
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
      durationMs: s.durationMs,
      playbackRate: s.playbackRate,
    }),
    shallowEqual,
  );

  // Track initial resume position so the "[↻ 从头播放]" pill shows while paused until user seeks/restarts.
  useEffect(() => {
    if (session?.item_id !== itemId || restart) return;
    if (session.position_ms > 0 && resumedFromMs === 0) {
      setResumedFromMs(session.position_ms);
    }
  }, [session?.item_id, session?.position_ms, itemId, restart, resumedFromMs]);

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
    const request = new AbortController();
    void api
      .getItem(seriesId, request.signal)
      .then((series) => {
        if (!request.signal.aborted) {
          setFetchedSeries({
            id: seriesId,
            title: series.title,
            tmdbId: Number(series.external_ids?.tmdb) || undefined,
          });
        }
      })
      .catch(() => {
        if (!request.signal.aborted) setFetchedSeries({ id: seriesId });
      });
    return () => request.abort();
  }, [seriesId, resolvedSeries]);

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

  const { vttBlobUrl, primaryVttLines, setVideoFit: setSubtitleVideoFit } = useSubtitleRenderer({
    videoRef,
    assContainerRef,
    pgsCanvasRef,
    session,
    selectedSubIdx,
    localSubtitle,
    subtitleOffsetMs: computeSubtitleOffsetMs(session, subtitleOffsetMs, {
      isLocal: Boolean(localSubtitle),
    }),
    subBottomOffset,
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
    upNextCountdown,
    upNextProgressPct,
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
    nextEpisode,
    loading,
    error,
    playbackClock,
    durationMs,
    paused,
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

  const { hudFeedback, flashHud, isChromeHidden, wakeChrome, toggleChromeIdleOnTap } =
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
      (localSubtitle && (localSubtitle.codec === 'ass' || localSubtitle.codec === 'pgs')) ||
      (selectedSubIdx >= 0 && !vttBlobUrl && session?.subtitle_delivery !== 'burn_in'),
  );

  const {
    videoFit,
    nightAudioMode,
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
    hasCustomSubtitleOverlay,
    vttBlobUrl,
    selectedSubIdx,
    localSubtitle,
    onUserSeek: dismissResumePill,
    flashHud,
    onNotify,
  });

  useEffect(() => {
    setSubtitleVideoFit(videoFit);
  }, [videoFit, setSubtitleVideoFit]);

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
    setActivePanel((current) => {
      if (panel === null) {
        setPanelTriggerKey(null);
        return null;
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
      return panel;
    });
  }, []);

  const handleTogglePanel = useCallback((panel: Exclude<PlayerPanelId, null>) => {
    setActivePanel((current) => {
      const matchesGroup =
        current === panel ||
        (panel === 'subtitles' && current === 'subtitle-tune') ||
        (panel === 'more' && current === 'chapters');
      const next = matchesGroup ? null : panel;
      if (next === null) {
        setPanelTriggerKey(null);
        return null;
      }
      if (isDirectPanelTrigger(next)) {
        setPanelTriggerKey(next);
      } else {
        setPanelTriggerKey((prev) => prev ?? defaultTriggerForPanel(next));
      }
      setShowEpisodes(false);
      setShowShortcuts(false);
      return next;
    });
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

  const mediaArtworkUrl = useMemo(() => {
    const raw = item?.backdrop_url || item?.poster_url || '';
    if (!raw) return '';
    try {
      return api.resolveMediaUrl(raw);
    } catch {
      return '';
    }
  }, [item?.backdrop_url, item?.poster_url]);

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
    setShowEpisodes((v) => {
      const next = !v;
      if (next) {
        setActivePanel(null);
        setShowShortcuts(false);
      }
      return next;
    });
  }, []);
  const handleToggleStats = useCallback(() => setShowStats((v) => !v), []);
  const handleToggleShortcuts = useCallback(() => {
    setShowShortcuts((v) => {
      const next = !v;
      if (next) {
        setActivePanel(null);
        setShowEpisodes(false);
      }
      return next;
    });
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

  const videoFitLabel = formatVideoFitLabelZh(videoFit);
  const hasLocalSubtitle = localSubtitle !== null;
  const nativeTrackLabel = useMemo(() => {
    if (activeSubtitleTrack) {
      const { title, detail } = formatSubtitleOptionParts(activeSubtitleTrack);
      return detail ? `${title} · ${detail}` : title;
    }
    return localSubtitle?.label || '字幕';
  }, [activeSubtitleTrack, localSubtitle?.label]);
  const canUpdatePrefs = Boolean(onUpdatePrefs);
  const nightAudioActive = nightAudioMode === 'night';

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
      itemId,
      layoutMode,
      isFullscreen,
      pipSupported,
      effectiveDurationMs,
      chapters,
      nightAudioActive,
      ambientLightEnabled,
      videoFit,
      videoFitLabel,
      hasEpisodes,
      showEpisodes,
      showStats,
      showShortcuts,
      canUseDanmaku,
      danmakuEnabled: danmaku.enabled,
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
      onCycleVideoFit: cycleVideoFit,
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
      itemId,
      layoutMode,
      isFullscreen,
      pipSupported,
      effectiveDurationMs,
      chapters,
      nightAudioActive,
      ambientLightEnabled,
      videoFit,
      videoFitLabel,
      hasEpisodes,
      showEpisodes,
      showStats,
      showShortcuts,
      canUseDanmaku,
      danmaku.enabled,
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
      cycleVideoFit,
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
      hudFeedback,
      activeMarker,
      upNextCountdown,
      upNextProgressPct,
    }),
    [
      isChromeHidden,
      activeChapter,
      hudFeedback,
      activeMarker,
      upNextCountdown,
      upNextProgressPct,
    ],
  );

  const hideMediaOverlays = Boolean(error || ended || (autoplayBlocked && paused));

  return (
    <PlayerUIProvider value={uiContextValue}>
      <PlayerHudProvider value={hudContextValue}>
        <div
          className={`player-shell player-shell--${layoutMode} ${isChromeHidden ? 'player-shell--idle' : ''} ${paused ? 'player-shell--paused' : ''} ${pauseInfoVisible ? 'player-shell--pause-info' : ''} ${hideMediaOverlays ? 'player-shell--hide-media-overlays' : ''}`}
          data-sub-style={subStyle}
          ref={stageRef}
          style={
            activeAccent
              ? ({ ...playerStageStyle, '--player-art-accent': activeAccent } as CSSProperties)
              : playerStageStyle
          }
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
          {signedArtwork && artworkKey !== undefined && !activeAccent && (
            <img
              key={signedArtwork}
              hidden
              alt=""
              decoding="async"
              fetchPriority="low"
              src={api.resolveMediaUrl(signedArtwork)}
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
            <AmbientLight
              enabled={ambientLightEnabled}
              videoRef={videoRef}
              viewportRef={viewportRef}
              videoFit={videoFit}
              layoutMode={layoutMode}
              paused={paused}
            />
            <div className="player-media-frame">
              <video
                ref={videoRef}
                className={`player-video ${videoFit !== 'contain' ? `player-video--${videoFit}` : ''}`}
                playsInline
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
              )}
              <div ref={assContainerRef} style={{ display: 'contents' }} aria-hidden="true" />
              <canvas
                ref={pgsCanvasRef}
                className="player-ass-canvas"
                data-subtitle-layer="bitmap"
                aria-hidden="true"
              />
            </div>

            {!hideMediaOverlays && primaryVttLines.length > 0 && (() => {
              const splitLines = primaryVttLines
                .flatMap((line) => line.split(/\r?\n/))
                .filter((line) => line.length > 0);
              const isBilingualSecond = (idx: number) =>
                idx > 0 &&
                /\p{Script=Han}/u.test(splitLines[0] ?? '') &&
                !/\p{Script=Han}/u.test(splitLines[idx] ?? '');
              return (
                <div className="player-primary-sub" data-testid="player-primary-sub" aria-live="off">
                  {splitLines.map((line, i) => (
                    <div
                      key={i}
                      className={`player-primary-sub__line${isBilingualSecond(i) ? ' is-second' : ''}`}
                      dir="auto"
                    >
                      {line}
                    </div>
                  ))}
                </div>
              );
            })()}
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

            <PlayerEpisodeDrawer
              open={showEpisodes}
              currentItemId={itemId}
              onSelectEpisode={handleSelectEpisodeFromDrawer}
              onClose={handleCloseEpisodes}
            />

            <PlayerStatsOverlay
              open={showStats}
              videoRef={videoRef}
              onClose={handleCloseStats}
            />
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
            danmakuControl={
              canUseDanmaku ? (
                <DanmakuTrigger
                  enabled={danmaku.enabled}
                  open={activePanel === 'danmaku'}
                  busy={
                    danmaku.enabled &&
                    ((!danmakuTarget && !(resolvedSeries && !resolvedSeries.title)) ||
                      danmaku.status === 'searching' ||
                      danmaku.status === 'loading')
                  }
                  needsAttention={
                    danmaku.enabled &&
                    (Boolean(resolvedSeries && !resolvedSeries.title) ||
                      danmaku.status === 'matching' ||
                      danmaku.status === 'error')
                  }
                  onToggle={handleToggleDanmakuPanel}
                />
              ) : undefined
            }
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
            <DanmakuPanel
              danmaku={danmaku}
              target={danmakuTarget}
              metadataError={Boolean(resolvedSeries && !resolvedSeries.title)}
              anchor={panelAnchor}
              layoutMode={layoutMode}
              onClose={() => handleSetActivePanel(null)}
              onRetryMetadata={() => setFetchedSeries(null)}
              onOptIn={handleDanmakuOptIn}
              offsetSec={danmakuOffsetSec}
              onOffset={setDanmakuOffsetSec}
              appearance={danmakuAppearance}
              onAppearance={handleDanmakuAppearance}
            />
          )}
        </div>
      </PlayerHudProvider>
    </PlayerUIProvider>
  );
}
