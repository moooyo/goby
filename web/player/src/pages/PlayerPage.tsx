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
import { formatSubtitleLabel } from '../lib/format.ts';
import { DEFAULT_USER_PREFS, type UserPlaybackPrefs } from '../lib/preferences.ts';
import { formatVideoFitLabel, formatVideoFitShortBadge } from '../lib/videoFit.ts';
import { Icon, type IconName } from '../components/Icons';
import {
  PlayerControllerProvider,
  shallowEqual,
  usePlayerController,
  usePlayerSelector,
} from './player/playerContext.tsx';
import {
  PlayerHudProvider,
  PlayerUIProvider,
  type PlayerHudContextValue,
  type PlayerUIContextValue,
} from './player/playerUIContext.tsx';
import { computeSubtitleOffsetMs, computeTimelineOffsets } from './player/sessionNegotiator.ts';
import type { PlayerPageProps } from './player/types.ts';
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
import { loadDanmakuAppearance, saveDanmakuAppearance, type DanmakuAppearance } from '../lib/danmaku/appearance.ts';
import type { DanmakuTarget } from '../lib/danmaku/source.ts';
import { DanmakuControls } from './player/DanmakuControls.tsx';
import { DanmakuOverlay } from './player/DanmakuOverlay.tsx';
import { PlayerControlsBar } from './player/PlayerControlsBar.tsx';
import { useDanmaku } from './player/useDanmaku.ts';
import { PlayerEpisodeDrawer } from './player/PlayerEpisodeDrawer.tsx';
import { PlayerOverlays } from './player/PlayerOverlays.tsx';
import { PlayerStatsOverlay } from './player/PlayerStatsOverlay.tsx';
import { PlayerTopBar } from './player/PlayerTopBar.tsx';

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
    subFontScale: number;
    subBgOpacity: number;
    subBottomOffset: number;
    subBrightness: number;
    flushDebouncedPrefs: () => void;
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
  const stageRef = useRef<HTMLDivElement>(null);
  const viewportRef = useRef<HTMLDivElement>(null);
  const assContainerRef = useRef<HTMLDivElement>(null);
  const pgsCanvasRef = useRef<HTMLCanvasElement>(null);
  const subTuneAnchorRef = useRef<HTMLDivElement>(null);

  const mediaKey = `${itemId}:${assetId ?? 0}:${versionId ?? 0}:${restart ? 'restart' : 'resume'}`;
  const prevMediaKeyRef = useRef(mediaKey);

  // Pure UI / modal state local to the page shell (60fps scrub state lives inside PlayerScrubber).
  const [hoveringControls, setHoveringControls] = useState(false);
  const [controlsFocused, setControlsFocused] = useState(false);
  const [isScrubbing, setIsScrubbing] = useState(false);
  const [showShortcuts, setShowShortcuts] = useState(false);
  const [showStats, setShowStats] = useState(false);
  const [showEpisodes, setShowEpisodes] = useState(false);
  const [showMobileSheet, setShowMobileSheet] = useState(false);
  const [showSubTune, setShowSubTune] = useState(false);
  const [showDanmaku, setShowDanmaku] = useState(false);
  const [danmakuOffsetSec, setDanmakuOffsetSec] = useState(0);
  const [danmakuAppearance, setDanmakuAppearance] = useState(loadDanmakuAppearance);
  const handleDanmakuAppearance = (appearance: DanmakuAppearance) => {
    setDanmakuAppearance(appearance);
    saveDanmakuAppearance(appearance);
  };
  const [danmakuSeries, setDanmakuSeries] = useState<{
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
    setLocalSubtitle(null);
    setShowMobileSheet(false);
    setShowSubTune(false);
    setDanmakuOffsetSec(0);
    setIsScrubbing(false);
    resetScrubRef.current();
  }, [mediaKey, setLocalSubtitle, resetScrubRef]);

  const {
    subFontScale,
    subBgOpacity,
    subBottomOffset,
    subBrightness,
    flushDebouncedPrefs,
    handleInlineSubFontScale,
    handleInlineSubBgOpacity,
    handleInlineSubBottomOffset,
    handleInlineSubBrightness,
    playerStageStyle,
  } = subtitlePrefs;

  // Fine-grained page-level slice: excludes high-frequency / leaf-only fields
  // (volume, muted, buffering, isPip, seriesEpisodes) so leaf mutations never
  // re-render the page shell or unrelated siblings.
  const {
    item,
    session,
    loading,
    error,
    previousEpisode,
    nextEpisode,
    hasMultipleEpisodes,
    selectedSubIdx,
    secondarySubIdx,
    subtitleOffsetMs,
    paused,
    ended,
    durationMs,
    playbackRate,
  } = usePlayerSelector(
    (s) => ({
      item: s.item,
      session: s.session,
      loading: s.loading,
      error: s.error,
      previousEpisode: s.previousEpisode,
      nextEpisode: s.nextEpisode,
      hasMultipleEpisodes: s.seriesEpisodes.length > 1,
      selectedSubIdx: s.selectedSubIdx,
      secondarySubIdx: s.secondarySubIdx,
      subtitleOffsetMs: s.subtitleOffsetMs,
      paused: s.paused,
      ended: s.ended,
      durationMs: s.durationMs,
      playbackRate: s.playbackRate,
    }),
    shallowEqual,
  );

  const { playbackClock } = controller;
  const currentItem = item?.id === itemId ? item : null;
  const danmakuMovie = currentItem?.kind === 'movie' ? currentItem : null;
  const danmakuEpisode = currentItem?.kind === 'episode' ? currentItem : null;
  const seriesId = danmakuEpisode?.series_id;
  const currentSeries = seriesId && danmakuSeries?.id === seriesId ? danmakuSeries : null;
  const queryCache = useQueryCache();
  const parentArtwork = seriesId ? queryCache.getQueryData<ItemDetail>(['item', seriesId]) : undefined;
  const signedArtwork = parentArtwork?.artwork_urls?.poster || parentArtwork?.poster_url
    || currentItem?.artwork_urls?.poster || currentItem?.poster_url;
  const artworkKey = parentArtwork?.id ?? seriesId ?? currentItem?.id;
  const [artAccent, setArtAccent] = useState<{ key: number; color: string }>();
  const activeAccent = artAccent?.key === artworkKey ? artAccent?.color : undefined;
  const danmakuTarget: DanmakuTarget | null = danmakuMovie ? {
    key: mediaKey,
    kind: 'movie',
    title: danmakuMovie.title,
    tmdbId: Number(danmakuMovie.external_ids?.tmdb) || undefined,
  } : danmakuEpisode && currentSeries?.title ? {
    key: mediaKey,
    kind: 'episode',
    title: currentSeries.title,
    tmdbId: currentSeries.tmdbId,
    seasonNumber: danmakuEpisode.group_num,
    episodeNumber: danmakuEpisode.item_num,
  } : null;
  const danmaku = useDanmaku(danmakuTarget);
  useEffect(() => {
    if (!danmaku.enabled || !seriesId || currentSeries) return;
    const request = new AbortController();
    void api.getItem(seriesId, request.signal).then((series) => {
      if (!request.signal.aborted) setDanmakuSeries({
        id: seriesId,
        title: series.title,
        tmdbId: Number(series.external_ids?.tmdb) || undefined,
      });
    }).catch(() => {
      if (!request.signal.aborted) setDanmakuSeries({ id: seriesId });
    });
    return () => request.abort();
  }, [danmaku.enabled, seriesId, currentSeries]);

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

  const seekToMs = useCallback(
    (targetMs: number) => {
      const video = videoRef.current;
      if (!video) return;
      controller.seekPresentation(video, targetMs);
    },
    [controller],
  );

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
    !showSubTune &&
    !showDanmaku &&
    !showShortcuts &&
    !showMobileSheet &&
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
    flashHud,
    onNotify,
  });

  useEffect(() => {
    setSubtitleVideoFit(videoFit);
  }, [videoFit, setSubtitleVideoFit]);

  const {
    qualityOptions,
    activeQualityOptionId,
    activeSubtitleTrack,
    activeHeightBadge,
    secondarySubCandidates,
    wasmAudioActive,
    handleSubtitleChange,
    cycleSubtitles,
    handleAudioChange,
    handleQualityChange,
  } = usePlayerTracksAndQuality({
    setLocalSubtitle,
    setShowSubTune,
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
    const label =
      activeMarker.title ||
      (activeMarker.kind === 'credits'
        ? 'Credits'
        : activeMarker.kind === 'recap'
          ? 'Recap'
          : 'Intro');
    flashHud(`Skipped ${label}`, 'skipForward');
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

  const {
    handleVideoPointerDown,
    handleVideoPointerMove,
    handleVideoPointerUpOrCancel,
    handleVideoClick,
  } = usePlayerInput({
    controller,
    subTuneAnchorRef,
    showShortcuts,
    setShowShortcuts,
    showStats,
    setShowStats,
    showEpisodes,
    setShowEpisodes,
    hasEpisodes,
    showSubTune,
    setShowSubTune,
    showMobileSheet,
    setShowMobileSheet,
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
        onNotify(updated.watched ? 'Marked as watched.' : 'Marked as unwatched.');
      }
    } catch {
      onNotify('Unable to update watched status.');
    }
  }, [item, controller, onNotify]);

  const handleToggleFavorite = useCallback(async () => {
    if (!item) return;
    try {
      const updated = await controller.toggleFavorite();
      if (updated) {
        onNotify(updated.favorite ? 'Added to favorites.' : 'Removed from favorites.');
      }
    } catch {
      onNotify('Unable to update favorite status.');
    }
  }, [item, controller, onNotify]);

  const handleCloseShortcuts = useCallback(() => setShowShortcuts(false), []);
  const handleCloseMobileSheet = useCallback(() => setShowMobileSheet(false), []);
  const handleCloseEpisodes = useCallback(() => setShowEpisodes(false), []);
  const handleCloseStats = useCallback(() => setShowStats(false), []);
  const handleToggleEpisodes = useCallback(() => setShowEpisodes((v) => !v), []);
  const handleToggleStats = useCallback(() => setShowStats((v) => !v), []);
  const handleToggleShortcuts = useCallback(() => setShowShortcuts((v) => !v), []);
  const handleToggleSubTune = useCallback(() => setShowSubTune((v) => !v), []);
  const handleCloseSubTune = useCallback(() => setShowSubTune(false), []);
  const handleToggleMobileSheet = useCallback(() => setShowMobileSheet((v) => !v), []);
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

  const videoFitLabel = formatVideoFitLabel(videoFit);
  const hasLocalSubtitle = localSubtitle !== null;
  const canUpdatePrefs = Boolean(onUpdatePrefs);
  const nightAudioActive = nightAudioMode === 'night';

  const uiContextValue = useMemo<PlayerUIContextValue>(
    () => ({
      videoRef,
      resetScrubRef,
      subTuneAnchorRef,
      isFullscreen,
      pipSupported,
      effectiveDurationMs,
      chapters,
      nightAudioActive,
      videoFitLabel,
      qualityOptions,
      activeQualityOptionId,
      secondarySubCandidates,
      hasLocalSubtitle,
      canUpdatePrefs,
      subFontScale,
      subBgOpacity,
      subBottomOffset,
      subBrightness,
      showSubTune,
      showMobileSheet,
      showShortcuts,
      undoAutoSkip,
      upNextVisible,
      nextEpisodeThumbUrl,
      autoPlayNext,
      onHoverChange: setHoveringControls,
      onFocusChange: setControlsFocused,
      onWakeChrome: wakeChrome,
      onScrubbingChange: setIsScrubbing,
      onTogglePlayPause: handleControlPlayPause,
      onSeekByMs: handleControlSeekByMs,
      onToggleMute: handleControlMute,
      onVolumeChange: handleControlVolume,
      onSelectChapter: seekToMs,
      onQualityChange: handleQualityChange,
      onAudioChange: handleAudioChange,
      onSubtitleChange: handleSubtitleChange,
      onPickLocalSubtitle: pickLocalSubtitle,
      onToggleSubTune: handleToggleSubTune,
      onCloseSubTune: handleCloseSubTune,
      onSubFontScaleChange: handleInlineSubFontScale,
      onSubBgOpacityChange: handleInlineSubBgOpacity,
      onSubBottomOffsetChange: handleInlineSubBottomOffset,
      onSubBrightnessChange: handleInlineSubBrightness,
      onPlaybackRateChange: handlePlaybackRateSelect,
      onToggleMobileSheet: handleToggleMobileSheet,
      onCloseMobileSheet: handleCloseMobileSheet,
      onCloseShortcuts: handleCloseShortcuts,
      onToggleNightAudio: toggleNightAudio,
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
      isFullscreen,
      pipSupported,
      effectiveDurationMs,
      chapters,
      nightAudioActive,
      videoFitLabel,
      qualityOptions,
      activeQualityOptionId,
      secondarySubCandidates,
      hasLocalSubtitle,
      canUpdatePrefs,
      subFontScale,
      subBgOpacity,
      subBottomOffset,
      subBrightness,
      showSubTune,
      showMobileSheet,
      showShortcuts,
      undoAutoSkip,
      upNextVisible,
      nextEpisodeThumbUrl,
      autoPlayNext,
      wakeChrome,
      handleControlPlayPause,
      handleControlSeekByMs,
      handleControlMute,
      handleControlVolume,
      seekToMs,
      handleQualityChange,
      handleAudioChange,
      handleSubtitleChange,
      pickLocalSubtitle,
      handleToggleSubTune,
      handleCloseSubTune,
      handleInlineSubFontScale,
      handleInlineSubBgOpacity,
      handleInlineSubBottomOffset,
      handleInlineSubBrightness,
      handlePlaybackRateSelect,
      handleToggleMobileSheet,
      handleCloseMobileSheet,
      handleCloseShortcuts,
      toggleNightAudio,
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

  return (
    <PlayerUIProvider value={uiContextValue}>
    <PlayerHudProvider value={hudContextValue}>
    <div
      className={`player-shell ${isChromeHidden ? 'player-shell--idle' : ''}`}
      ref={stageRef}
      style={activeAccent ? { ...playerStageStyle, '--player-art-accent': activeAccent } as CSSProperties : playerStageStyle}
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
        <img key={signedArtwork} hidden alt="" decoding="async" fetchPriority="low" src={api.resolveMediaUrl(signedArtwork)}
          onLoad={(event) => {
            const color = readArtworkAccent(event.currentTarget);
            if (color) setArtAccent({ key: artworkKey, color });
          }} />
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
              label={activeSubtitleTrack ? formatSubtitleLabel(activeSubtitleTrack) : 'Subtitles'}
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

        {danmaku.enabled && danmaku.comments.length > 0 && (
          <DanmakuOverlay
            comments={danmaku.comments}
            videoRef={videoRef}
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
        {primaryVttLines.length > 0 && (
          <div className="player-primary-sub" data-testid="player-primary-sub" aria-live="off">
            {primaryVttLines.map((line, i) => (
              <div key={i} className="player-primary-sub__line" dir="auto">
                {line}
              </div>
            ))}
          </div>
        )}
        <SecondarySubtitleOverlay videoRef={videoRef} />

        <PlayerOverlays />

        {longPressBoostRate !== null && (
          <div
            className="player-speed-boost-pill"
            data-testid="player-speed-boost-pill"
            aria-live="polite"
          >
            <Icon name="skipForward" size={14} />
            <span>{longPressBoostRate}× Speed</span>
          </div>
        )}

        {isDraggingSubtitle && (
          <div className="player-drop-overlay" data-testid="player-subtitle-drop-overlay">
            <div className="player-drop-overlay__card">
              <Icon name="subtitles" size={28} />
              <strong>Drop subtitle to load</strong>
              <span>Supports .srt, .vtt, .ass, .ssa, .sup (local only)</span>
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
        activeHeightBadge={activeHeightBadge}
        wasmAudioActive={wasmAudioActive}
        nightAudioActive={nightAudioMode === 'night'}
        videoFitBadge={formatVideoFitShortBadge(videoFit)}
        localSubtitleLabel={localSubtitle?.label}
        hasEpisodes={hasEpisodes}
        showEpisodes={showEpisodes}
        showStats={showStats}
        showShortcuts={showShortcuts}
        onExit={handleExit}
        onToggleNightAudio={toggleNightAudio}
        onCycleVideoFit={cycleVideoFit}
        onPickLocalSubtitle={pickLocalSubtitle}
        onClearLocalSubtitle={clearLocalSubtitle}
        onToggleEpisodes={handleToggleEpisodes}
        onToggleStats={handleToggleStats}
        onToggleShortcuts={handleToggleShortcuts}
        onToggleWatched={handleToggleWatchedClick}
        onToggleFavorite={handleToggleFavoriteClick}
        onHoverChange={setHoveringControls}
        onFocusChange={setControlsFocused}
        onWakeChrome={wakeChrome}
      />

      <PlayerControlsBar
        itemId={itemId}
        onNextEpisode={nextEpisode && onPlayItem ? handlePlayNextEpisode : undefined}
        danmakuControl={session && (danmakuMovie || seriesId) ? (
          <DanmakuControls
            danmaku={danmaku}
            target={danmakuTarget}
            metadataError={Boolean(currentSeries && !currentSeries.title)}
            open={showDanmaku}
            onOpen={setShowDanmaku}
            onRetryMetadata={() => setDanmakuSeries(null)}
            offsetSec={danmakuOffsetSec}
            onOffset={setDanmakuOffsetSec}
            appearance={danmakuAppearance}
            onAppearance={handleDanmakuAppearance}
          />
        ) : undefined}
      />
    </div>
    </PlayerHudProvider>
    </PlayerUIProvider>
  );
}
