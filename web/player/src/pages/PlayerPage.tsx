import { memo, useCallback, useEffect, useMemo, useRef, useState, type CSSProperties, type RefObject } from 'react';
import { api } from '../lib/api.ts';
import { formatSubtitleLabel, secondsToMs } from '../lib/format.ts';
import { DEFAULT_USER_PREFS, type UserPlaybackPrefs } from '../lib/preferences.ts';
import { formatVideoFitLabel, formatVideoFitShortBadge } from '../lib/videoFit.ts';
import { Icon, type IconName } from '../components/Icons';
import {
  PlayerControllerProvider,
  shallowEqual,
  usePlayerController,
  usePlayerSelector,
} from './player/playerContext.tsx';
import type { PlayerPageProps, ScrubPreviewState } from './player/types.ts';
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

const SecondarySubtitleOverlay = memo(function SecondarySubtitleOverlay() {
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
    playbackClock: controller.playbackClock,
    subtitleOffsetMs: subtitleOffsetMs - (session?.source_start_ms ?? 0),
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
  const scrubberTrackRef = useRef<HTMLDivElement>(null);
  const subTuneAnchorRef = useRef<HTMLDivElement>(null);

  const mediaKey = `${itemId}:${assetId ?? 0}:${versionId ?? 0}:${restart ? 'restart' : 'resume'}`;
  const [trackedMediaKey, setTrackedMediaKey] = useState(mediaKey);

  // Pure UI / modal state local to the page shell.
  const [hoveringControls, setHoveringControls] = useState(false);
  const [controlsFocused, setControlsFocused] = useState(false);
  const [showShortcuts, setShowShortcuts] = useState(false);
  const [showStats, setShowStats] = useState(false);
  const [showEpisodes, setShowEpisodes] = useState(false);
  const [showMobileSheet, setShowMobileSheet] = useState(false);
  const [showSubTune, setShowSubTune] = useState(false);
  const [scrubPreview, setScrubPreview] = useState<ScrubPreviewState | null>(null);
  const [scrubbingMs, setScrubbingMs] = useState<number | null>(null);

  resetScrubRef.current = () => {
    setScrubbingMs(null);
    setScrubPreview(null);
  };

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

  // Reset per-episode modal/UI state synchronously when switching episodes so
  // PlayerPage never needs to remount (preserving active fullscreen across Up Next).
  if (trackedMediaKey !== mediaKey) {
    setTrackedMediaKey(mediaKey);
    setControlsFocused(false);
    setShowShortcuts(false);
    setShowEpisodes(false);
    setLocalSubtitle(null);
    setShowMobileSheet(false);
    setShowSubTune(false);
    setScrubPreview(null);
    setScrubbingMs(null);
  }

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
    bifReadyNonce,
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
      bifReadyNonce: s.bifReadyNonce,
    }),
    shallowEqual,
  );

  const { playbackClock, scrubTracker } = controller;

  const { vttBlobUrl, setVideoFit: setSubtitleVideoFit } = useSubtitleRenderer({
    videoRef,
    assContainerRef,
    pgsCanvasRef,
    session,
    selectedSubIdx,
    localSubtitle,
    subtitleOffsetMs: subtitleOffsetMs + (session?.native_stream?.preroll_ms ?? 0) - (localSubtitle ? session?.part_offset_ms ?? 0 : session?.source_start_ms ?? 0),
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

  const {
    chapters,
    activeChapter,
    updateScrubPreviewFromClientX,
    clearPendingScrubHover,
    commitActiveScrub,
    handleScrubChange,
  } = useScrubPreview({
    controller,
    scrubberTrackRef,
    markers: session?.markers,
    effectiveDurationMs,
    bifReadyNonce,
    setScrubPreview,
    setScrubbingMs,
    seekToMs,
  });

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

  useMediaSession({
    itemId,
    item,
    artworkUrl: mediaArtworkUrl,
    videoRef,
    getLatestPositionMs: controller.getLatestPositionMs,
    prerollMs: (session?.native_stream?.preroll_ms ?? 0) - (session?.part_offset_ms ?? 0),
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
  const handleScrubTrackPointerLeave = useCallback(() => {
    clearPendingScrubHover();
    if (!scrubTracker.isDragging()) {
      setScrubPreview(null);
    }
  }, [clearPendingScrubHover, scrubTracker]);
  const handleScrubPointerDown = useCallback(
    (currentMs: number) => {
      controller.ensureBifLoaded();
      scrubTracker.beginPointerDrag(currentMs);
      setScrubbingMs(currentMs);
    },
    [controller, scrubTracker],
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
            controller.onVideoPlay();
            e.currentTarget.playbackRate = controller.getSnapshot().playbackRate;
          }}
          onWaiting={() => controller.onVideoWaiting()}
          onPlaying={() => controller.onVideoPlaying()}
          onCanPlay={() => controller.onVideoCanPlay()}
          onPause={() => controller.onVideoPause()}
          onError={(e) => {
            const el = e.currentTarget;
            if (!el.getAttribute('src') && !el.srcObject) {
              controller.clearBuffering();
              return;
            }
            controller.handleVideoElementError(controller.getSnapshot().sessionEpoch, el.error);
          }}
          onLoadedData={() => {
            controller.scheduleBifPrefetch();
          }}
          onTimeUpdate={(e) => {
            controller.onVideoTimeUpdate(controller.toPresentationMs(e.currentTarget.currentTime));
          }}
          onDurationChange={(e) => {
            if (Number.isFinite(e.currentTarget.duration) && e.currentTarget.duration > 0) {
              controller.onVideoDurationChange(secondsToMs(e.currentTarget.duration));
            }
          }}
          onResize={(e) => {
            if (e.currentTarget.videoHeight > 0) {
              controller.onVideoResize(e.currentTarget.videoHeight);
            }
          }}
          onSeeked={(e) => {
            const isPaused = e.currentTarget.paused;
            controller.onVideoSeeked(
              controller.toPresentationMs(e.currentTarget.currentTime),
              e.currentTarget.ended,
              isPaused,
              () => videoRef.current?.paused ?? isPaused,
            );
          }}
          onEnded={(e) => controller.onVideoEnded(e.currentTarget.currentTime)}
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
        <SecondarySubtitleOverlay />

        <PlayerOverlays
          hudFeedback={hudFeedback}
          onExit={handleExit}
          activeMarker={activeMarker}
          onSkipActiveMarker={triggerSkipActiveMarker}
          undoAutoSkip={undoAutoSkip}
          onUndoAutoSkip={handleUndoAutoSkip}
          upNextVisible={upNextVisible}
          nextEpisodeThumbUrl={nextEpisodeThumbUrl}
          autoPlayNext={autoPlayNext}
          upNextCountdown={upNextCountdown}
          upNextProgressPct={upNextProgressPct}
          onPlayNextEpisode={handlePlayNextEpisode}
          onDismissUpNext={dismissUpNext}
          onToggleAutoPlayNext={handleToggleAutoPlayNext}
          showShortcuts={showShortcuts}
          onCloseShortcuts={handleCloseShortcuts}
          showMobileSheet={showMobileSheet}
          onCloseMobileSheet={handleCloseMobileSheet}
          qualityOptions={qualityOptions}
          activeQualityOptionId={activeQualityOptionId}
          onQualityChange={handleQualityChange}
          onAudioChange={handleAudioChange}
          onSubtitleChange={handleSubtitleChange}
          secondarySubCandidates={secondarySubCandidates}
          hasLocalSubtitle={localSubtitle !== null}
          onPickLocalSubtitle={pickLocalSubtitle}
          nightAudioActive={nightAudioMode === 'night'}
          onToggleNightAudio={toggleNightAudio}
          videoFitLabel={formatVideoFitLabel(videoFit)}
          onCycleVideoFit={cycleVideoFit}
          canUpdatePrefs={Boolean(onUpdatePrefs)}
          subFontScale={subFontScale}
          subBgOpacity={subBgOpacity}
          subBottomOffset={subBottomOffset}
          subBrightness={subBrightness}
          onSubFontScaleChange={handleInlineSubFontScale}
          onSubBgOpacityChange={handleInlineSubBgOpacity}
          onSubBottomOffsetChange={handleInlineSubBottomOffset}
          onSubBrightnessChange={handleInlineSubBrightness}
          onPlaybackRateChange={handlePlaybackRateSelect}
          chapters={chapters}
          activeChapter={activeChapter}
          onSelectChapter={seekToMs}
          pipSupported={pipSupported}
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
        onWakeChrome={wakeChrome}
      />

      <PlayerControlsBar
        scrubberTrackRef={scrubberTrackRef}
        subTuneAnchorRef={subTuneAnchorRef}
        videoRef={videoRef}
        scrubbingMs={scrubbingMs}
        isChromeHidden={isChromeHidden}
        isFullscreen={isFullscreen}
        effectiveDurationMs={effectiveDurationMs}
        scrubPreview={scrubPreview}
        chapters={chapters}
        activeChapter={activeChapter}
        qualityOptions={qualityOptions}
        activeQualityOptionId={activeQualityOptionId}
        secondarySubCandidates={secondarySubCandidates}
        hasLocalSubtitle={localSubtitle !== null}
        showSubTune={showSubTune}
        canUpdatePrefs={Boolean(onUpdatePrefs)}
        subFontScale={subFontScale}
        subBgOpacity={subBgOpacity}
        subBottomOffset={subBottomOffset}
        subBrightness={subBrightness}
        showMobileSheet={showMobileSheet}
        pipSupported={pipSupported}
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
        onToggleSubTune={handleToggleSubTune}
        onCloseSubTune={handleCloseSubTune}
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
