import { memo, useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { api, type PlaybackSessionResponse } from '../lib/api.ts';
import { formatSubtitleLabel, msToSeconds, secondsToMs } from '../lib/format.ts';
import { DEFAULT_RENDITION_LADDER, type QualityCap } from '../lib/quality.ts';
import { DEFAULT_USER_PREFS, loadLocalPlaybackPrefs } from '../lib/preferences.ts';
import { computeRetryResumeTargetMs, formatVideoMediaError } from '../lib/playbackHelpers.ts';
import { formatVideoFitLabel, formatVideoFitShortBadge } from '../lib/videoFit.ts';
import { Icon, type IconName } from '../components/Icons';
import { PlaybackClock } from './player/playbackClock.ts';
import {
  BUFFERING_DEBOUNCE_MS,
  resolveStoredQualityCap,
  type PlayerPageProps,
  type ScrubPreviewState,
} from './player/types.ts';
import { useLocalSubtitleDrop } from './player/useLocalSubtitleDrop.ts';
import { useMediaSession } from './player/useMediaSession.ts';
import { usePlaybackEngine } from './player/usePlaybackEngine.ts';
import { usePlayerChrome } from './player/usePlayerChrome.ts';
import { usePlayerInput } from './player/usePlayerInput.ts';
import { usePlayerTracksAndQuality } from './player/usePlayerTracksAndQuality.ts';
import { usePlayerTransport } from './player/usePlayerTransport.ts';
import { useScrubPreview } from './player/useScrubPreview.ts';
import { useSecondarySubtitle } from './player/useSecondarySubtitle.ts';
import { useSubtitlePrefs } from './player/useSubtitlePrefs.ts';
import { useSubtitleRenderer } from './player/useSubtitleRenderer.ts';
import { useUpNextAndMarkers } from './player/useUpNextAndMarkers.ts';
import { PlayerControlsBar } from './player/PlayerControlsBar.tsx';
import { PlayerEpisodeDrawer } from './player/PlayerEpisodeDrawer.tsx';
import { PlayerOverlays } from './player/PlayerOverlays.tsx';
import { PlayerStatsOverlay } from './player/PlayerStatsOverlay.tsx';
import { PlayerTopBar } from './player/PlayerTopBar.tsx';

const SecondarySubtitleOverlay = memo(function SecondarySubtitleOverlay({
  session,
  secondarySubIdx,
  playbackClock,
  subtitleOffsetMs,
}: {
  session: PlaybackSessionResponse | null;
  secondarySubIdx: number;
  playbackClock: PlaybackClock;
  subtitleOffsetMs: number;
}) {
  const lines = useSecondarySubtitle({
    session,
    secondarySubIdx,
    playbackClock,
    subtitleOffsetMs,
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
  restart = false,
  prefs = DEFAULT_USER_PREFS,
  onUpdatePrefs,
  onExit,
  onPlayItem,
  onStateChanged,
  onNotify,
}: PlayerPageProps) {
  const stageRef = useRef<HTMLDivElement>(null);
  const viewportRef = useRef<HTMLDivElement>(null);
  const videoRef = useRef<HTMLVideoElement>(null);
  const assContainerRef = useRef<HTMLDivElement>(null);
  const pgsCanvasRef = useRef<HTMLCanvasElement>(null);
  const scrubberTrackRef = useRef<HTMLDivElement>(null);
  const subTuneAnchorRef = useRef<HTMLDivElement>(null);
  const playbackClockRef = useRef<PlaybackClock | null>(null);
  if (!playbackClockRef.current) {
    playbackClockRef.current = new PlaybackClock();
  }
  const playbackClock = playbackClockRef.current;

  const initialLocalPrefs = useMemo(() => loadLocalPlaybackPrefs(), []);
  const initialQualityCap = useMemo(
    () => resolveStoredQualityCap(initialLocalPrefs.qualityCap, DEFAULT_RENDITION_LADDER),
    [initialLocalPrefs.qualityCap],
  );

  const mediaKey = `${itemId}:${assetId ?? 0}:${restart ? 'restart' : 'resume'}`;
  const [trackedMediaKey, setTrackedMediaKey] = useState(mediaKey);

  const [paused, setPaused] = useState(true);
  const [buffering, setBuffering] = useState(false);
  const [muted, setMuted] = useState(initialLocalPrefs.muted);
  const [volume, setVolume] = useState(initialLocalPrefs.volume);
  const [playbackRate, setPlaybackRate] = useState<number>(initialLocalPrefs.playbackRate);
  const [isPip, setIsPip] = useState(false);
  const [ended, setEnded] = useState(false);
  const [durationMs, setDurationMs] = useState(0);

  const [hoveringControls, setHoveringControls] = useState(false);
  const [controlsFocused, setControlsFocused] = useState(false);
  const [showShortcuts, setShowShortcuts] = useState(false);
  const [showStats, setShowStats] = useState(false);
  const [showEpisodes, setShowEpisodes] = useState(false);
  const [showMobileSheet, setShowMobileSheet] = useState(false);
  const [showSubTune, setShowSubTune] = useState(false);

  const [selectedAudioIdx, setSelectedAudioIdx] = useState<number | undefined>(undefined);
  const [negotiatedAudioIdx, setNegotiatedAudioIdx] = useState<number | undefined>(undefined);
  const [selectedSubIdx, setSelectedSubIdx] = useState<number>(-1);
  const [secondarySubIdx, setSecondarySubIdx] = useState<number>(-1);
  const [subtitleOffsetMs, setSubtitleOffsetMs] = useState<number>(0);
  const [renegotiateNonce, setRenegotiateNonce] = useState(0);

  const [qualityCap, setQualityCap] = useState<QualityCap | null>(initialQualityCap);
  const [selectedQualityId, setSelectedQualityId] = useState<string>(
    initialQualityCap ? initialQualityCap.id : 'auto',
  );
  const [scrubPreview, setScrubPreview] = useState<ScrubPreviewState | null>(null);
  const [scrubbingMs, setScrubbingMs] = useState<number | null>(null);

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

  // Reset per-episode UI state synchronously when switching episodes so PlayerPage
  // never needs to remount (preserving active fullscreen across Up Next transitions).
  if (trackedMediaKey !== mediaKey) {
    setTrackedMediaKey(mediaKey);
    playbackClock.reset(0);
    setPaused(true);
    setBuffering(false);
    setEnded(false);
    setDurationMs(0);
    setControlsFocused(false);
    setShowShortcuts(false);
    setShowEpisodes(false);
    setLocalSubtitle(null);
    setSecondarySubIdx(-1);
    setShowMobileSheet(false);
    setShowSubTune(false);
    setSelectedAudioIdx(undefined);
    setNegotiatedAudioIdx(undefined);
    setSelectedSubIdx(-1);
    setSubtitleOffsetMs(0);
    setScrubPreview(null);
    setScrubbingMs(null);
  }

  const volumeRef = useRef<number>(volume);
  const mutedRef = useRef<boolean>(muted);
  const playbackRateRef = useRef<number>(playbackRate);
  const subPreferenceTouchedRef = useRef(false);
  const userAudioTouchedRef = useRef(false);
  const userSubTouchedRef = useRef(false);
  const bufferingTimerRef = useRef<number | null>(null);
  const seekedProgressTimerRef = useRef<number | null>(null);

  volumeRef.current = volume;
  mutedRef.current = muted;
  playbackRateRef.current = playbackRate;

  const pipSupported =
    typeof document !== 'undefined' &&
    (Boolean(document.pictureInPictureEnabled) ||
      Boolean(
        (window as unknown as { documentPictureInPicture?: unknown }).documentPictureInPicture,
      ));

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
  } = useSubtitlePrefs({ prefs, onUpdatePrefs });

  const clearBuffering = useCallback(() => {
    if (bufferingTimerRef.current !== null) {
      window.clearTimeout(bufferingTimerRef.current);
      bufferingTimerRef.current = null;
    }
    setBuffering(false);
  }, []);

  const scheduleBuffering = useCallback(() => {
    if (bufferingTimerRef.current !== null) return;
    bufferingTimerRef.current = window.setTimeout(() => {
      bufferingTimerRef.current = null;
      setBuffering(true);
    }, BUFFERING_DEBOUNCE_MS);
  }, []);

  useEffect(() => {
    return () => {
      if (bufferingTimerRef.current !== null) {
        window.clearTimeout(bufferingTimerRef.current);
        bufferingTimerRef.current = null;
      }
      if (seekedProgressTimerRef.current !== null) {
        window.clearTimeout(seekedProgressTimerRef.current);
        seekedProgressTimerRef.current = null;
      }
    };
  }, [mediaKey]);

  const emitPositionMs = useCallback(
    (ms: number) => {
      playbackClock.emit(ms);
    },
    [playbackClock],
  );

  const handleAssetReset = useCallback(() => {
    clearBuffering();
    setScrubbingMs(null);
    setScrubPreview(null);
  }, [clearBuffering]);

  const {
    item,
    setItem,
    session,
    loading,
    error,
    setError,
    previousEpisode,
    nextEpisode,
    seriesEpisodes,
    renditionLadder,
    hlsLevels,
    activeHlsLevelIdx,
    setActiveHlsLevelIdx,
    videoHeightPx,
    setVideoHeightPx,
    bifReadyNonce,
    nativePlayerRef,
    scrubTrackerRef,
    bifCacheRef,
    latestPosMsRef,
    latestDurMsRef,
    resumeTargetMsRef,
    sendStopOnce,
    ensureBifLoaded,
    scheduleBifPrefetch,
  } = usePlaybackEngine({
    itemId,
    assetId,
    restart,
    prefs,
    videoRef,
    qualityCap,
    volumeRef,
    mutedRef,
    playbackRate,
    playbackRateRef,
    pipSupported,
    selectedAudioIdx,
    setSelectedAudioIdx,
    negotiatedAudioIdx,
    setNegotiatedAudioIdx,
    selectedSubIdx,
    setSelectedSubIdx,
    subPreferenceTouchedRef,
    userAudioTouchedRef,
    userSubTouchedRef,
    renegotiateNonce,
    setRenegotiateNonce,
    onPositionMs: emitPositionMs,
    setDurationMs,
    setEnded,
    setIsPip,
    flushDebouncedPrefs,
    onStateChanged,
    onAssetReset: handleAssetReset,
  });

  const handleSubtitleFallbackRenegotiate = useCallback(() => {
    clearBuffering();
    resumeTargetMsRef.current = computeRetryResumeTargetMs({
      hasSession: session !== null,
      latestPosMs: latestPosMsRef.current,
      currentResumeTargetMs: resumeTargetMsRef.current,
    });
    setRenegotiateNonce((n) => n + 1);
  }, [clearBuffering, session, resumeTargetMsRef, latestPosMsRef]);

  const { vttBlobUrl, setVideoFit: setSubtitleVideoFit } = useSubtitleRenderer({
    videoRef,
    assContainerRef,
    pgsCanvasRef,
    session,
    selectedSubIdx,
    localSubtitle,
    subtitleOffsetMs,
    subBottomOffset,
    onNotify,
    onFallbackRenegotiate: handleSubtitleFallbackRenegotiate,
  });

  const seekToMs = useCallback(
    (targetMs: number) => {
      const video = videoRef.current;
      if (!video) return;
      const safeMs = Math.max(0, targetMs);
      video.currentTime = msToSeconds(safeMs);
      playbackClock.emit(safeMs);
      latestPosMsRef.current = safeMs;
    },
    [latestPosMsRef, playbackClock],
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
    sendStopOnce,
    seekToMs,
    onNotify,
  });

  const allowManualHide =
    !loading &&
    !error &&
    !showSubTune &&
    !showShortcuts &&
    !showMobileSheet &&
    !showEpisodes &&
    !upNextVisible;

  const canAutoHide =
    allowManualHide &&
    !paused &&
    !showStats &&
    scrubbingMs === null &&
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
    stageRef,
    viewportRef,
    videoRef,
    latestPosMsRef,
    latestDurMsRef,
    mutedRef,
    playbackRateRef,
    onPositionMs: emitPositionMs,
    setVolume,
    setMuted,
    setPlaybackRate,
    setIsPip,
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
    itemId,
    item,
    session,
    renditionLadder,
    hlsLevels,
    activeHlsLevelIdx,
    setActiveHlsLevelIdx,
    videoHeightPx,
    qualityCap,
    setQualityCap,
    selectedQualityId,
    setSelectedQualityId,
    selectedAudioIdx,
    setSelectedAudioIdx,
    setNegotiatedAudioIdx,
    selectedSubIdx,
    setSelectedSubIdx,
    secondarySubIdx,
    setSecondarySubIdx,
    setShowSubTune,
    setLocalSubtitle,
    setRenegotiateNonce,
    subPreferenceTouchedRef,
    userAudioTouchedRef,
    userSubTouchedRef,
    nativePlayerRef,
    resumeTargetMsRef,
    latestPosMsRef,
    flashHud,
    onNotify,
  });

  const effectiveDurationMs = Math.max(durationMs, session?.duration_ms ?? 0, 1);

  const {
    chapters,
    activeChapter,
    updateScrubPreviewFromClientX,
    clearPendingScrubHover,
    commitActiveScrub,
    handleScrubChange,
  } = useScrubPreview({
    scrubberTrackRef,
    markers: session?.markers,
    playbackClock,
    effectiveDurationMs,
    bifReadyNonce,
    bifCacheRef,
    scrubTrackerRef,
    setScrubPreview,
    setScrubbingMs,
    ensureBifLoaded,
    seekToMs,
  });

  const handleExit = useCallback(() => {
    flushDebouncedPrefs();
    sendStopOnce();
    onExit();
  }, [flushDebouncedPrefs, sendStopOnce, onExit]);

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
    sendStopOnce();
    onPlayItem(previousEpisode.id, false);
  }, [previousEpisode, onPlayItem, flushDebouncedPrefs, sendStopOnce]);

  const hasEpisodes = Boolean(seriesEpisodes.length > 1 && onPlayItem);

  const handleSelectEpisodeFromDrawer = useCallback(
    (episodeId: number) => {
      if (!onPlayItem) return;
      setShowEpisodes(false);
      flushDebouncedPrefs();
      sendStopOnce();
      onPlayItem(episodeId, false);
    },
    [onPlayItem, flushDebouncedPrefs, sendStopOnce],
  );

  const {
    handleVideoPointerDown,
    handleVideoPointerMove,
    handleVideoPointerUpOrCancel,
    handleVideoClick,
  } = usePlayerInput({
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
    subtitleOffsetMs,
    setSubtitleOffsetMs,
    effectiveDurationMs,
    volumeRef,
    mutedRef,
    playbackRateRef,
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

  useMediaSession({
    itemId,
    item,
    artworkUrl: mediaArtworkUrl,
    videoRef,
    latestPosMsRef,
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
      const updated = await api.setWatched(item.id, !item.user_state.watched);
      setItem((prev) =>
        prev ? { ...prev, user_state: { ...prev.user_state, watched: updated.watched } } : prev,
      );
      onStateChanged();
      onNotify(updated.watched ? 'Marked as watched.' : 'Marked as unwatched.');
    } catch {
      onNotify('Unable to update watched status.');
    }
  }, [item, setItem, onStateChanged, onNotify]);

  const handleToggleFavorite = useCallback(async () => {
    if (!item) return;
    try {
      const updated = await api.setFavorite(item.id, !item.user_state.favorite);
      setItem((prev) =>
        prev ? { ...prev, user_state: { ...prev.user_state, favorite: updated.favorite } } : prev,
      );
      onStateChanged();
      onNotify(updated.favorite ? 'Added to favorites.' : 'Removed from favorites.');
    } catch {
      onNotify('Unable to update favorite status.');
    }
  }, [item, setItem, onStateChanged, onNotify]);

  const handleAdjustSubtitleOffsetMs = useCallback((delta: number) => {
    setSubtitleOffsetMs((v) => Math.max(-30_000, Math.min(30_000, v + delta)));
  }, []);

  const handleResetSubtitleOffsetMs = useCallback(() => {
    setSubtitleOffsetMs(0);
  }, []);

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
  const handleScrubTrackPointerLeave = useCallback(() => {
    clearPendingScrubHover();
    if (!scrubTrackerRef.current.isDragging()) {
      setScrubPreview(null);
    }
  }, [clearPendingScrubHover, scrubTrackerRef]);
  const handleScrubPointerDown = useCallback(
    (currentMs: number) => {
      ensureBifLoaded();
      scrubTrackerRef.current.beginPointerDrag(currentMs);
      setScrubbingMs(currentMs);
    },
    [ensureBifLoaded, scrubTrackerRef],
  );
  const handleScrubPointerEnd = useCallback(() => {
    commitActiveScrub();
    setScrubPreview(null);
  }, [commitActiveScrub]);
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

  const activeBitrateBps = useMemo(
    () =>
      activeHlsLevelIdx >= 0
        ? hlsLevels.find((l) => l.index === activeHlsLevelIdx)?.bitrate
        : undefined,
    [activeHlsLevelIdx, hlsLevels],
  );

  return (
    <div
      className={`player-shell ${isChromeHidden ? 'player-shell--idle' : ''}`}
      ref={stageRef}
      style={playerStageStyle}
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
          onPlay={(e) => {
            setPaused(false);
            setEnded(false);
            e.currentTarget.playbackRate = playbackRateRef.current;
          }}
          onWaiting={scheduleBuffering}
          onPlaying={clearBuffering}
          onCanPlay={clearBuffering}
          onPause={() => {
            clearBuffering();
            setPaused(true);
            if (session) {
              void api
                .reportProgress({
                  item_id: session.item_id,
                  asset_id: session.asset_id,
                  tier: session.tier,
                  position_ms: latestPosMsRef.current,
                  paused: true,
                })
                .catch(() => undefined);
            }
          }}
          onError={(e) => {
            clearBuffering();
            if (!session) return;
            const el = e.currentTarget;
            if (!el.getAttribute('src') && !el.srcObject) return;
            setError(formatVideoMediaError(el.error));
          }}
          onLoadedData={() => {
            scheduleBifPrefetch();
          }}
          onTimeUpdate={(e) => {
            const ms = secondsToMs(e.currentTarget.currentTime);
            if (!scrubTrackerRef.current.isDragging()) {
              latestPosMsRef.current = ms;
              playbackClock.emit(ms);
            }
          }}
          onDurationChange={(e) => {
            if (Number.isFinite(e.currentTarget.duration) && e.currentTarget.duration > 0) {
              const dur = secondsToMs(e.currentTarget.duration);
              latestDurMsRef.current = dur;
              setDurationMs(dur);
            }
          }}
          onResize={(e) => {
            if (e.currentTarget.videoHeight > 0) {
              setVideoHeightPx(e.currentTarget.videoHeight);
            }
          }}
          onSeeked={(e) => {
            clearBuffering();
            const ms = secondsToMs(e.currentTarget.currentTime);
            latestPosMsRef.current = ms;
            playbackClock.emit(ms);
            if (!e.currentTarget.ended) {
              setEnded(false);
            }
            if (session) {
              const targetSession = session;
              const isPaused = e.currentTarget.paused;
              if (seekedProgressTimerRef.current !== null) {
                window.clearTimeout(seekedProgressTimerRef.current);
              }
              seekedProgressTimerRef.current = window.setTimeout(() => {
                seekedProgressTimerRef.current = null;
                void api
                  .reportProgress({
                    item_id: targetSession.item_id,
                    asset_id: targetSession.asset_id,
                    tier: targetSession.tier,
                    position_ms: latestPosMsRef.current,
                    paused: videoRef.current?.paused ?? isPaused,
                  })
                  .catch(() => undefined);
              }, 350);
            }
          }}
          onEnded={() => {
            clearBuffering();
            setPaused(true);
            setEnded(true);
            latestPosMsRef.current = latestDurMsRef.current;
            playbackClock.emit(latestDurMsRef.current);
            sendStopOnce();
          }}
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

        <div ref={assContainerRef} style={{ display: 'contents' }} aria-hidden="true" />
        <canvas
          ref={pgsCanvasRef}
          className="player-ass-canvas"
          data-subtitle-layer="bitmap"
          aria-hidden="true"
        />
        <SecondarySubtitleOverlay
          session={session}
          secondarySubIdx={secondarySubIdx}
          playbackClock={playbackClock}
          subtitleOffsetMs={subtitleOffsetMs}
        />

        <PlayerOverlays
          hudFeedback={hudFeedback}
          loading={loading}
          buffering={buffering}
          error={error}
          onRetry={handleSubtitleFallbackRenegotiate}
          onExit={handleExit}
          activeMarker={activeMarker}
          onSkipActiveMarker={triggerSkipActiveMarker}
          undoAutoSkip={undoAutoSkip}
          onUndoAutoSkip={handleUndoAutoSkip}
          upNextVisible={upNextVisible}
          nextEpisode={nextEpisode}
          nextEpisodeThumbUrl={nextEpisodeThumbUrl}
          autoPlayNext={autoPlayNext}
          paused={paused}
          ended={ended}
          upNextCountdown={upNextCountdown}
          upNextProgressPct={upNextProgressPct}
          onPlayNextEpisode={handlePlayNextEpisode}
          onDismissUpNext={dismissUpNext}
          onToggleAutoPlayNext={handleToggleAutoPlayNext}
          showShortcuts={showShortcuts}
          onCloseShortcuts={handleCloseShortcuts}
          showMobileSheet={showMobileSheet}
          onCloseMobileSheet={handleCloseMobileSheet}
          session={session}
          qualityOptions={qualityOptions}
          activeQualityOptionId={activeQualityOptionId}
          onQualityChange={handleQualityChange}
          selectedAudioIdx={selectedAudioIdx}
          onAudioChange={handleAudioChange}
          selectedSubIdx={selectedSubIdx}
          onSubtitleChange={handleSubtitleChange}
          secondarySubIdx={secondarySubIdx}
          secondarySubCandidates={secondarySubCandidates}
          onSecondarySubtitleChange={setSecondarySubIdx}
          hasLocalSubtitle={localSubtitle !== null}
          onPickLocalSubtitle={pickLocalSubtitle}
          nightAudioActive={nightAudioMode === 'night'}
          onToggleNightAudio={toggleNightAudio}
          videoFitLabel={formatVideoFitLabel(videoFit)}
          onCycleVideoFit={cycleVideoFit}
          subtitleOffsetMs={subtitleOffsetMs}
          onAdjustSubtitleOffsetMs={handleAdjustSubtitleOffsetMs}
          onResetSubtitleOffsetMs={handleResetSubtitleOffsetMs}
          canUpdatePrefs={Boolean(onUpdatePrefs)}
          subFontScale={subFontScale}
          subBgOpacity={subBgOpacity}
          subBottomOffset={subBottomOffset}
          subBrightness={subBrightness}
          onSubFontScaleChange={handleInlineSubFontScale}
          onSubBgOpacityChange={handleInlineSubBgOpacity}
          onSubBottomOffsetChange={handleInlineSubBottomOffset}
          onSubBrightnessChange={handleInlineSubBrightness}
          playbackRate={playbackRate}
          onPlaybackRateChange={handlePlaybackRateSelect}
          chapters={chapters}
          activeChapter={activeChapter}
          onSelectChapter={seekToMs}
          pipSupported={pipSupported}
          isPip={isPip}
          onTogglePip={togglePip}
        />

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
          currentSeasonNum={item?.group_num}
          episodes={seriesEpisodes}
          onSelectEpisode={handleSelectEpisodeFromDrawer}
          onClose={handleCloseEpisodes}
        />

        <PlayerStatsOverlay
          open={showStats}
          videoRef={videoRef}
          session={session}
          selectedAudioIdx={selectedAudioIdx}
          selectedSubIdx={selectedSubIdx}
          activeBitrateBps={activeBitrateBps}
          onClose={handleCloseStats}
        />
      </div>

      <PlayerTopBar
        itemId={itemId}
        item={item}
        session={session}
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
        onWakeChrome={wakeChrome}
      />

      <PlayerControlsBar
        scrubberTrackRef={scrubberTrackRef}
        subTuneAnchorRef={subTuneAnchorRef}
        videoRef={videoRef}
        playbackClock={playbackClock}
        scrubbingMs={scrubbingMs}
        isChromeHidden={isChromeHidden}
        isFullscreen={isFullscreen}
        durationMs={durationMs}
        effectiveDurationMs={effectiveDurationMs}
        scrubPreview={scrubPreview}
        chapters={chapters}
        activeChapter={activeChapter}
        paused={paused}
        muted={muted}
        volume={volume}
        session={session}
        qualityOptions={qualityOptions}
        activeQualityOptionId={activeQualityOptionId}
        selectedAudioIdx={selectedAudioIdx}
        selectedSubIdx={selectedSubIdx}
        secondarySubIdx={secondarySubIdx}
        secondarySubCandidates={secondarySubCandidates}
        hasLocalSubtitle={localSubtitle !== null}
        showSubTune={showSubTune}
        subtitleOffsetMs={subtitleOffsetMs}
        canUpdatePrefs={Boolean(onUpdatePrefs)}
        subFontScale={subFontScale}
        subBgOpacity={subBgOpacity}
        subBottomOffset={subBottomOffset}
        subBrightness={subBrightness}
        playbackRate={playbackRate}
        showMobileSheet={showMobileSheet}
        pipSupported={pipSupported}
        isPip={isPip}
        onHoverChange={setHoveringControls}
        onFocusChange={setControlsFocused}
        onWakeChrome={wakeChrome}
        onScrubTrackPointerMove={updateScrubPreviewFromClientX}
        onScrubTrackPointerLeave={handleScrubTrackPointerLeave}
        onScrubPointerDown={handleScrubPointerDown}
        onScrubPointerEnd={handleScrubPointerEnd}
        onScrubBlur={commitActiveScrub}
        onScrubChange={handleScrubChange}
        onTogglePlayPause={handleControlPlayPause}
        onSeekByMs={handleControlSeekByMs}
        onToggleMute={handleControlMute}
        onVolumeChange={handleControlVolume}
        onSelectChapter={seekToMs}
        onQualityChange={handleQualityChange}
        onAudioChange={handleAudioChange}
        onSubtitleChange={handleSubtitleChange}
        onSecondarySubtitleChange={setSecondarySubIdx}
        onToggleSubTune={handleToggleSubTune}
        onCloseSubTune={handleCloseSubTune}
        onAdjustSubtitleOffsetMs={handleAdjustSubtitleOffsetMs}
        onResetSubtitleOffsetMs={handleResetSubtitleOffsetMs}
        onSubFontScaleChange={handleInlineSubFontScale}
        onSubBgOpacityChange={handleInlineSubBgOpacity}
        onSubBottomOffsetChange={handleInlineSubBottomOffset}
        onSubBrightnessChange={handleInlineSubBrightness}
        onPlaybackRateChange={handlePlaybackRateSelect}
        onToggleMobileSheet={handleToggleMobileSheet}
        onTogglePip={togglePip}
        onToggleFullscreen={toggleFullscreen}
      />
    </div>
  );
}
