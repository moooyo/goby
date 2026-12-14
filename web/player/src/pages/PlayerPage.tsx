import {
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
  type CSSProperties,
} from 'react';
import { api, type SubtitleTrackDTO } from '../lib/api.ts';
import { extractChapterMarkers, findActiveChapter } from '../lib/bif.ts';
import { formatSubtitleLabel, msToSeconds, secondsToMs } from '../lib/format.ts';
import {
  buildQualityOptions,
  DEFAULT_RENDITION_LADDER,
  extractSourceVideoMeta,
  resolveSubtitleSwitchAction,
  type QualityCap,
} from '../lib/quality.ts';
import { formatPlaybackSpeedLabel } from '../lib/upNext.ts';
import { detectSubtitleCapabilities } from '../lib/subtitles/subtitleCapabilities.ts';
import {
  DEFAULT_USER_PREFS,
  loadLocalPlaybackPrefs,
  saveLocalPlaybackPrefs,
  type UserPlaybackPrefs,
} from '../lib/preferences.ts';
import {
  computeRetryResumeTargetMs,
  formatVideoMediaError,
} from '../lib/playbackHelpers.ts';
import {
  BUFFERING_DEBOUNCE_MS,
  INLINE_PREFS_DEBOUNCE_MS,
  resolveStoredQualityCap,
  type PlayerPageProps,
  type ScrubPreviewState,
} from './player/types.ts';
import { usePlaybackEngine } from './player/usePlaybackEngine.ts';
import { useSubtitleRenderer } from './player/useSubtitleRenderer.ts';
import { useUpNextAndMarkers } from './player/useUpNextAndMarkers.ts';
import { usePlayerChrome } from './player/usePlayerChrome.ts';
import { usePlayerInput } from './player/usePlayerInput.ts';
import { useMediaSession } from './player/useMediaSession.ts';
import { isWasmAudioActiveForSession } from '../lib/playerStats.ts';
import {
  formatVideoFitLabel,
  formatVideoFitShortBadge,
  nextVideoFitMode,
  type VideoFitMode,
} from '../lib/videoFit.ts';
import {
  detectLocalSubtitleExtension,
  parseLocalSubtitleText,
  type LocalSubtitleTrack,
} from '../lib/subtitles/localSubtitle.ts';
import { listSecondarySubtitleCandidates } from '../lib/subtitles/dualSubtitle.ts';
import { VideoAudioEnhancer, type AudioEnhanceMode } from '../lib/audioEnhancer.ts';
import { rememberTrackChoice } from '../lib/trackMemory.ts';
import { togglePlayerFullscreen, type FullscreenVideoLike } from '../lib/fullscreen.ts';
import { useSecondarySubtitle } from './player/useSecondarySubtitle.ts';
import { PlayerEpisodeDrawer } from './player/PlayerEpisodeDrawer.tsx';
import { PlayerStatsOverlay } from './player/PlayerStatsOverlay.tsx';
import { PlayerOverlays } from './player/PlayerOverlays.tsx';
import { PlayerTopBar } from './player/PlayerTopBar.tsx';
import { PlayerControlsBar } from './player/PlayerControlsBar.tsx';
import { Icon } from '../components/Icons';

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
  const videoRef = useRef<HTMLVideoElement>(null);
  const assCanvasRef = useRef<HTMLCanvasElement>(null);
  const pgsCanvasRef = useRef<HTMLCanvasElement>(null);
  const scrubberTrackRef = useRef<HTMLDivElement>(null);
  const subTuneAnchorRef = useRef<HTMLDivElement>(null);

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
  const [positionMs, setPositionMs] = useState(0);
  const [durationMs, setDurationMs] = useState(0);

  // Local immediate subtitle style preview synced from user preferences and debounced on write.
  const [subFontScale, setSubFontScale] = useState<number>(prefs.subtitle_font_scale);
  const [subBgOpacity, setSubBgOpacity] = useState<number>(prefs.subtitle_bg_opacity);
  const [subBottomOffset, setSubBottomOffset] = useState<number>(prefs.subtitle_bottom_offset);
  const [subBrightness, setSubBrightness] = useState<number>(prefs.subtitle_brightness);

  // Overlays and controls hover/focus state.
  const [hoveringControls, setHoveringControls] = useState(false);
  const [controlsFocused, setControlsFocused] = useState(false);
  const [showShortcuts, setShowShortcuts] = useState(false);
  const [showStats, setShowStats] = useState(false);
  const [showEpisodes, setShowEpisodes] = useState(false);
  const [localSubtitle, setLocalSubtitle] = useState<LocalSubtitleTrack | null>(null);
  const [isDraggingSubtitle, setIsDraggingSubtitle] = useState(false);
  const dragDepthRef = useRef(0);
  const localSubInputRef = useRef<HTMLInputElement | null>(null);
  const [videoFit, setVideoFit] = useState<VideoFitMode>('contain');
  const [longPressBoostRate, setLongPressBoostRate] = useState<number | null>(null);
  const [showMobileSheet, setShowMobileSheet] = useState(false);

  const [selectedAudioIdx, setSelectedAudioIdx] = useState<number | undefined>(undefined);
  const [negotiatedAudioIdx, setNegotiatedAudioIdx] = useState<number | undefined>(undefined);
  const [selectedSubIdx, setSelectedSubIdx] = useState<number>(-1);
  const [secondarySubIdx, setSecondarySubIdx] = useState<number>(-1);
  const [nightAudioMode, setNightAudioMode] = useState<AudioEnhanceMode>('off');
  const audioEnhancerRef = useRef<VideoAudioEnhancer | null>(null);
  const [subtitleOffsetMs, setSubtitleOffsetMs] = useState<number>(0);
  const [showSubTune, setShowSubTune] = useState<boolean>(false);
  const [renegotiateNonce, setRenegotiateNonce] = useState(0);

  const [qualityCap, setQualityCap] = useState<QualityCap | null>(initialQualityCap);
  const [selectedQualityId, setSelectedQualityId] = useState<string>(
    initialQualityCap ? initialQualityCap.id : 'auto',
  );
  const [scrubPreview, setScrubPreview] = useState<ScrubPreviewState | null>(null);
  const [scrubbingMs, setScrubbingMs] = useState<number | null>(null);

  // Reset per-episode UI state synchronously when switching episodes so PlayerPage
  // never needs to remount (preserving active fullscreen across Up Next transitions).
  if (trackedMediaKey !== mediaKey) {
    setTrackedMediaKey(mediaKey);
    setPaused(true);
    setBuffering(false);
    setEnded(false);
    setPositionMs(0);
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
  const prefsDebounceTimerRef = useRef<number | null>(null);
  const pendingPrefsPatchRef = useRef<Partial<UserPlaybackPrefs>>({});
  const onUpdatePrefsRef = useRef(onUpdatePrefs);

  volumeRef.current = volume;
  mutedRef.current = muted;
  playbackRateRef.current = playbackRate;
  onUpdatePrefsRef.current = onUpdatePrefs;

  const pipSupported = typeof document !== 'undefined' && Boolean(document.pictureInPictureEnabled);

  // Sync local mirror states whenever persisted user preferences update externally.
  useEffect(() => {
    setSubFontScale(prefs.subtitle_font_scale);
    setSubBgOpacity(prefs.subtitle_bg_opacity);
    setSubBottomOffset(prefs.subtitle_bottom_offset);
    setSubBrightness(prefs.subtitle_brightness);
  }, [
    prefs.subtitle_font_scale,
    prefs.subtitle_bg_opacity,
    prefs.subtitle_bottom_offset,
    prefs.subtitle_brightness,
  ]);

  const flushDebouncedPrefs = useCallback(() => {
    if (prefsDebounceTimerRef.current !== null) {
      window.clearTimeout(prefsDebounceTimerRef.current);
      prefsDebounceTimerRef.current = null;
    }
    const patch = pendingPrefsPatchRef.current;
    if (Object.keys(patch).length === 0) return;
    pendingPrefsPatchRef.current = {};
    if (onUpdatePrefsRef.current) {
      void onUpdatePrefsRef.current(patch).catch(() => undefined);
    }
  }, []);

  const scheduleDebouncedPrefsPatch = useCallback(
    (patch: Partial<UserPlaybackPrefs>) => {
      pendingPrefsPatchRef.current = { ...pendingPrefsPatchRef.current, ...patch };
      if (prefsDebounceTimerRef.current !== null) {
        window.clearTimeout(prefsDebounceTimerRef.current);
      }
      prefsDebounceTimerRef.current = window.setTimeout(() => {
        flushDebouncedPrefs();
      }, INLINE_PREFS_DEBOUNCE_MS);
    },
    [flushDebouncedPrefs],
  );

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
    };
  }, [mediaKey]);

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
    setPositionMs,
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

  const { vttBlobUrl } = useSubtitleRenderer({
    videoRef,
    assCanvasRef,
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
      setPositionMs(safeMs);
      latestPosMsRef.current = safeMs;
    },
    [latestPosMsRef],
  );

  const {
    upNextVisible,
    upNextCountdown,
    upNextProgressPct,
    autoPlayNext,
    nextEpisodeThumbUrl,
    activeMarker,
    dismissUpNext,
    handlePlayNextEpisode,
    handleToggleAutoPlayNext,
  } = useUpNextAndMarkers({
    itemId,
    session,
    nextEpisode,
    loading,
    error,
    positionMs,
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

  const canAutoHide =
    !paused &&
    !loading &&
    !error &&
    scrubbingMs === null &&
    !hoveringControls &&
    !controlsFocused &&
    !showSubTune &&
    !showShortcuts &&
    !showMobileSheet &&
    !upNextVisible;

  const { hudFeedback, flashHud, isChromeHidden, wakeChrome, toggleChromeIdleOnTap } =
    usePlayerChrome(canAutoHide);

  const handleExit = useCallback(() => {
    flushDebouncedPrefs();
    sendStopOnce();
    onExit();
  }, [flushDebouncedPrefs, sendStopOnce, onExit]);

  const togglePlayPause = useCallback(
    (showHud = false) => {
      const video = videoRef.current;
      if (!video) return;
      if (video.paused) {
        if (showHud) flashHud('Play', 'play');
        void video.play().catch(() => undefined);
      } else {
        if (showHud) flashHud('Paused', 'pause');
        video.pause();
      }
    },
    [flashHud],
  );

  const seekByMs = useCallback(
    (deltaMs: number, showHud = false) => {
      const video = videoRef.current;
      if (!video) return;
      const maxSec =
        Number.isFinite(video.duration) && video.duration > 0
          ? video.duration
          : msToSeconds(latestDurMsRef.current);
      const nextSec = Math.max(
        0,
        Math.min(maxSec || Number.MAX_SAFE_INTEGER, video.currentTime + deltaMs / 1000),
      );
      video.currentTime = nextSec;
      const nextMs = secondsToMs(nextSec);
      setPositionMs(nextMs);
      latestPosMsRef.current = nextMs;
      if (showHud) {
        const sec = Math.round(deltaMs / 1000);
        flashHud(sec > 0 ? `+${sec}s` : `${sec}s`, sec > 0 ? 'skipForward' : 'restart');
      }
    },
    [flashHud, latestDurMsRef, latestPosMsRef],
  );

  const updateVolume = useCallback(
    (nextVol: number, showHud = false) => {
      const clamped = Math.round(Math.min(1, Math.max(0, nextVol)) * 100) / 100;
      const nextMuted = clamped === 0;
      setVolume(clamped);
      setMuted(nextMuted);
      saveLocalPlaybackPrefs({ volume: clamped, muted: nextMuted });
      if (videoRef.current) {
        videoRef.current.volume = clamped;
        videoRef.current.muted = nextMuted;
      }
      if (showHud) {
        flashHud(
          nextMuted ? 'Muted' : `Volume ${Math.round(clamped * 100)}%`,
          nextMuted ? 'mute' : 'volume',
        );
      }
    },
    [flashHud],
  );

  const toggleMute = useCallback(
    (showHud = false) => {
      const video = videoRef.current;
      const nextMuted = !(video ? video.muted : mutedRef.current);
      if (video) {
        video.muted = nextMuted;
        if (!nextMuted && video.volume === 0) {
          video.volume = 0.5;
          setVolume(0.5);
          saveLocalPlaybackPrefs({ volume: 0.5, muted: false });
        } else {
          saveLocalPlaybackPrefs({ muted: nextMuted });
        }
      } else {
        saveLocalPlaybackPrefs({ muted: nextMuted });
      }
      setMuted(nextMuted);
      if (showHud) {
        flashHud(nextMuted ? 'Muted' : 'Unmuted', nextMuted ? 'mute' : 'volume');
      }
    },
    [flashHud],
  );

  const updatePlaybackRate = useCallback(
    (nextRate: number, showHud = false) => {
      setPlaybackRate(nextRate);
      saveLocalPlaybackPrefs({ playbackRate: nextRate });
      if (videoRef.current) {
        videoRef.current.playbackRate = nextRate;
      }
      if (showHud) {
        flashHud(`Speed ${formatPlaybackSpeedLabel(nextRate)}`);
      }
    },
    [flashHud],
  );

  const toggleFullscreen = useCallback(() => {
    const outcome = togglePlayerFullscreen(
      typeof document !== 'undefined' ? document : null,
      stageRef.current,
      videoRef.current as (HTMLVideoElement & FullscreenVideoLike) | null,
    );
    if (outcome === 'entered_ios_video' && !vttBlobUrl && (selectedSubIdx >= 0 || localSubtitle)) {
      onNotify('iOS native fullscreen hides custom ASS/bitmap overlays; use a VTT/SRT track if needed.');
    }
  }, [vttBlobUrl, selectedSubIdx, localSubtitle, onNotify]);

  // Keep native WebVTT tracks visible when iOS Safari enters native video fullscreen.
  useEffect(() => {
    const video = videoRef.current;
    if (!video) return;
    const onWebkitBeginFullscreen = () => {
      if (video.textTracks && video.textTracks.length > 0 && vttBlobUrl) {
        for (let i = 0; i < video.textTracks.length; i += 1) {
          const tt = video.textTracks[i];
          if (tt) {
            tt.mode = 'showing';
          }
        }
      }
    };
    video.addEventListener('webkitbeginfullscreen', onWebkitBeginFullscreen);
    return () => {
      video.removeEventListener('webkitbeginfullscreen', onWebkitBeginFullscreen);
    };
  }, [vttBlobUrl]);

  const togglePip = useCallback(() => {
    const video = videoRef.current;
    if (!video || !document.pictureInPictureEnabled) return;
    if (document.pictureInPictureElement) {
      void document.exitPictureInPicture().catch(() => undefined);
    } else if (typeof video.requestPictureInPicture === 'function') {
      void video.requestPictureInPicture().catch(() => undefined);
    }
  }, []);

  const triggerSkipActiveMarker = useCallback(() => {
    if (!activeMarker) return;
    seekToMs(activeMarker.end_ms);
    const label = activeMarker.title || (activeMarker.kind === 'credits' ? 'Credits' : 'Intro');
    flashHud(`Skipped ${label}`, 'skipForward');
  }, [activeMarker, seekToMs, flashHud]);

  const sourceVideoMeta = useMemo(
    () => extractSourceVideoMeta(item, session?.asset_id),
    [item, session?.asset_id],
  );

  const qualityOptions = useMemo(
    () =>
      buildQualityOptions({
        ladder: renditionLadder,
        source: sourceVideoMeta,
        session,
        hlsLevels,
        activeHlsLevelIdx,
        hasManualCap: qualityCap !== null,
      }),
    [renditionLadder, sourceVideoMeta, session, hlsLevels, activeHlsLevelIdx, qualityCap],
  );

  const activeQualityOptionId = useMemo(() => {
    if (qualityOptions.some((o) => o.id === selectedQualityId)) {
      return selectedQualityId;
    }
    return 'auto';
  }, [qualityOptions, selectedQualityId]);

  const activeSubtitleTrack: SubtitleTrackDTO | undefined = useMemo(
    () =>
      selectedSubIdx >= 0
        ? session?.subtitle_tracks.find((t) => t.index === selectedSubIdx)
        : undefined,
    [session, selectedSubIdx],
  );

  const activeHeightBadge = useMemo(() => {
    if (activeHlsLevelIdx >= 0) {
      const lvl = hlsLevels.find((l) => l.index === activeHlsLevelIdx);
      if (lvl?.height && lvl.height > 0) return `${lvl.height}p`;
    }
    if (videoHeightPx > 0) return `${videoHeightPx}p`;
    if (qualityCap?.height && qualityCap.height > 0) return `${qualityCap.height}p`;
    if (sourceVideoMeta?.height && sourceVideoMeta.height > 0) return `${sourceVideoMeta.height}p`;
    return '';
  }, [activeHlsLevelIdx, hlsLevels, videoHeightPx, qualityCap, sourceVideoMeta]);

  const secondarySubCandidates = useMemo(
    () => listSecondarySubtitleCandidates(session?.subtitle_tracks, selectedSubIdx),
    [session?.subtitle_tracks, selectedSubIdx],
  );

  const secondarySubLines = useSecondarySubtitle({
    session,
    secondarySubIdx,
    positionMs,
    subtitleOffsetMs,
  });

  useEffect(() => {
    return () => {
      audioEnhancerRef.current?.destroy();
      audioEnhancerRef.current = null;
    };
  }, []);

  const toggleNightAudio = useCallback(() => {
    setNightAudioMode((prev) => {
      const next: AudioEnhanceMode = prev === 'night' ? 'off' : 'night';
      if (!audioEnhancerRef.current) {
        audioEnhancerRef.current = new VideoAudioEnhancer();
      }
      const ok = audioEnhancerRef.current.apply(videoRef.current, next);
      if (!ok && next === 'night') {
        onNotify('Night Audio is unavailable in this browser.');
        return 'off';
      }
      flashHud(next === 'night' ? 'Night Audio: On' : 'Night Audio: Off', 'audio');
      return next;
    });
  }, [flashHud, onNotify]);

  const handleSubtitleChange = useCallback(
    (nextIdx: number) => {
      subPreferenceTouchedRef.current = true;
      userSubTouchedRef.current = true;
      setLocalSubtitle(null);
      setSelectedSubIdx(nextIdx);
      if (nextIdx < 0) {
        rememberTrackChoice({
          itemId,
          seriesId: item?.series_id,
          subtitle: { off: true },
        });
      } else {
        const chosen = session?.subtitle_tracks.find((t) => t.index === nextIdx);
        if (chosen) {
          rememberTrackChoice({
            itemId,
            seriesId: item?.series_id,
            subtitle: {
              off: false,
              language: chosen.language,
              title: chosen.title,
              is_forced: chosen.is_forced,
              codec: chosen.codec,
            },
          });
        }
      }
      if (nextIdx >= 0 && nextIdx === secondarySubIdx) {
        setSecondarySubIdx(-1);
      }
      if (nextIdx < 0) {
        setShowSubTune(false);
      }
      const subCaps = detectSubtitleCapabilities();
      const decision = resolveSubtitleSwitchAction({
        nextIdx,
        session,
        clientAssEnabled: subCaps.ass,
        clientPgsEnabled: subCaps.pgs,
        clientVobSubEnabled: subCaps.vobsub,
      });
      if (decision.mode === 'renegotiate') {
        resumeTargetMsRef.current = latestPosMsRef.current;
        setRenegotiateNonce((n) => n + 1);
        if (decision.reason === 'server_burn_in' || decision.reason === 'missing_external_url') {
          onNotify('Enabling server-rendered subtitles…');
        } else {
          onNotify('Updating subtitle stream…');
        }
      }
    },
    [itemId, item?.series_id, secondarySubIdx, session, onNotify, resumeTargetMsRef, latestPosMsRef],
  );

  const cycleSubtitles = useCallback(() => {
    const tracks = session?.subtitle_tracks;
    if (!tracks || tracks.length === 0) return;
    if (selectedSubIdx < 0) {
      const first = tracks[0]!;
      handleSubtitleChange(first.index);
      flashHud(`Subtitles: ${formatSubtitleLabel(first)}`, 'subtitles');
      return;
    }
    const curPos = tracks.findIndex((t) => t.index === selectedSubIdx);
    if (curPos < 0 || curPos === tracks.length - 1) {
      handleSubtitleChange(-1);
      flashHud('Subtitles Off', 'subtitles');
      return;
    }
    const next = tracks[curPos + 1]!;
    handleSubtitleChange(next.index);
    const label = formatSubtitleLabel(next);
    flashHud(`Subtitles: ${label}`, 'subtitles');
  }, [session, selectedSubIdx, handleSubtitleChange, flashHud]);

  const handleQualityChange = useCallback(
    (nextId: string) => {
      const opt = qualityOptions.find((o) => o.id === nextId);
      if (!opt) return;

      if (nextId === 'auto') {
        setSelectedQualityId('auto');
        saveLocalPlaybackPrefs({ qualityCap: 'auto' });
        if (qualityCap !== null) {
          resumeTargetMsRef.current = latestPosMsRef.current;
          setQualityCap(null);
          onNotify('Quality: Auto');
          return;
        }
        if (nativePlayerRef.current) {
          nativePlayerRef.current.selectVideoVariant('auto');
        }
        onNotify('Quality: Auto');
        return;
      }

      if (opt.id.startsWith('rung:')) {
        saveLocalPlaybackPrefs({ qualityCap: opt.id });
      }

      if (opt.hlsLevelIndex !== undefined && nativePlayerRef.current) {
        if (nativePlayerRef.current.selectVideoVariant(opt.hlsLevelIndex)) {
          setActiveHlsLevelIdx(opt.hlsLevelIndex);
          setSelectedQualityId(opt.id);
          onNotify(`Quality: ${opt.label}`);
          return;
        }
      }

      resumeTargetMsRef.current = latestPosMsRef.current;
      setSelectedQualityId(opt.id);
      setQualityCap({
        id: opt.id,
        width: opt.width ?? 0,
        height: opt.height ?? 0,
        bitrateBps: opt.bitrateBps ?? 0,
      });
      onNotify(`Switching quality to ${opt.label}…`);
    },
    [
      qualityOptions,
      qualityCap,
      onNotify,
      nativePlayerRef,
      setActiveHlsLevelIdx,
      resumeTargetMsRef,
      latestPosMsRef,
    ],
  );

  const effectiveDurationMs = Math.max(durationMs, session?.duration_ms ?? 0, 1);

  const cycleVideoFit = useCallback(() => {
    setVideoFit((prev) => {
      const next = nextVideoFitMode(prev);
      flashHud(`Zoom: ${formatVideoFitLabel(next)}`, 'fullscreen');
      return next;
    });
  }, [flashHud]);

  const handleTemporarySpeedChange = useCallback((boostRate: number | null) => {
    setLongPressBoostRate(boostRate);
    const v = videoRef.current;
    if (!v) return;
    v.playbackRate = boostRate ?? playbackRateRef.current;
  }, [videoRef, playbackRateRef]);

  const isVideoPaused = useCallback(() => {
    const v = videoRef.current;
    return !v || v.paused;
  }, [videoRef]);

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

  const loadLocalSubtitleFile = useCallback(
    async (file: File) => {
      try {
        const text = await file.text();
        const parsed = parseLocalSubtitleText(file.name, text, file.size);
        setLocalSubtitle(parsed);
        flashHud(`Local Sub: ${parsed.label}`, 'subtitles');
        onNotify(`Loaded local subtitle: ${parsed.filename}`);
      } catch (err) {
        onNotify(err instanceof Error ? err.message : 'Unable to load subtitle file.');
      }
    },
    [flashHud, onNotify],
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
    setSubtitleOffsetMs,
    effectiveDurationMs,
    volumeRef,
    mutedRef,
    playbackRateRef,
    pipSupported,
    activeMarker,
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
    paused,
    positionMs,
    durationMs: effectiveDurationMs,
    playbackRate,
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
    onNextEpisode: handlePlayNextEpisode,
  });

  const wasmAudioActive = useMemo(
    () => isWasmAudioActiveForSession(session, selectedAudioIdx),
    [session, selectedAudioIdx],
  );

  async function handleToggleWatched() {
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
  }

  async function handleToggleFavorite() {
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
  }

  function handleAudioChange(nextIdx: number) {
    userAudioTouchedRef.current = true;
    setSelectedAudioIdx(nextIdx);
    const track = session?.audio_tracks.find((t) => t.index === nextIdx);
    if (track) {
      rememberTrackChoice({
        itemId,
        seriesId: item?.series_id,
        audio: {
          language: track.language,
          title: track.title,
          codec: track.codec,
          channels: track.channels,
        },
      });
    }
    if (nativePlayerRef.current?.selectAudioTrack(nextIdx)) {
      const label = track?.title || track?.language?.toUpperCase() || `Track ${nextIdx}`;
      onNotify(`Audio: ${label}`);
      return;
    }
    resumeTargetMsRef.current = latestPosMsRef.current;
    setNegotiatedAudioIdx(nextIdx);
  }

  const chapters = useMemo(
    () => extractChapterMarkers(session?.markers),
    [session?.markers],
  );

  const activeChapter = useMemo(
    () => findActiveChapter(chapters, positionMs),
    [chapters, positionMs],
  );

  // Refresh active hover thumbnail once a lazy BIF fetch finishes.
  useEffect(() => {
    if (bifReadyNonce === 0) return;
    setScrubPreview((prev) => {
      if (!prev) return prev;
      const thumbUrl = bifCacheRef.current?.getUrlAtMs(prev.ms) ?? null;
      return thumbUrl === prev.thumbUrl ? prev : { ...prev, thumbUrl };
    });
  }, [bifReadyNonce, bifCacheRef]);

  const updateScrubPreviewFromClientX = useCallback(
    (clientX: number) => {
      const track = scrubberTrackRef.current;
      if (!track) return;
      const rect = track.getBoundingClientRect();
      if (rect.width <= 0) return;
      ensureBifLoaded();
      const ratio = Math.max(0, Math.min(1, (clientX - rect.left) / rect.width));
      const hoverMs = Math.round(ratio * effectiveDurationMs);
      const thumbUrl = bifCacheRef.current?.getUrlAtMs(hoverMs) ?? null;
      const hoverChapter = findActiveChapter(chapters, hoverMs);
      setScrubPreview({
        ms: hoverMs,
        ratio,
        thumbUrl,
        chapterTitle: hoverChapter?.title,
      });
    },
    [ensureBifLoaded, effectiveDurationMs, chapters, bifCacheRef],
  );

  const commitActiveScrub = useCallback(() => {
    const targetMs = scrubTrackerRef.current.commitPointerDrag();
    setScrubbingMs(null);
    if (targetMs !== null) {
      seekToMs(targetMs);
    }
  }, [seekToMs, scrubTrackerRef]);

  const handleAdjustSubtitleOffsetMs = useCallback((delta: number) => {
    setSubtitleOffsetMs((v) => Math.max(-30_000, Math.min(30_000, v + delta)));
  }, []);

  const handleResetSubtitleOffsetMs = useCallback(() => {
    setSubtitleOffsetMs(0);
  }, []);

  const handleInlineSubFontScale = (next: number) => {
    setSubFontScale(next);
    scheduleDebouncedPrefsPatch({ subtitle_font_scale: next });
  };

  const handleInlineSubBgOpacity = (next: number) => {
    setSubBgOpacity(next);
    scheduleDebouncedPrefsPatch({ subtitle_bg_opacity: next });
  };

  const handleInlineSubBottomOffset = (next: number) => {
    setSubBottomOffset(next);
    scheduleDebouncedPrefsPatch({ subtitle_bottom_offset: next });
  };

  const handleInlineSubBrightness = (next: number) => {
    setSubBrightness(next);
    scheduleDebouncedPrefsPatch({ subtitle_brightness: next });
  };

  const displayedPositionMs = scrubbingMs ?? positionMs;

  const playerStageStyle = {
    '--goby-sub-scale': String(subFontScale),
    '--goby-sub-bg-alpha': String(subBgOpacity),
    '--goby-sub-bottom': `${subBottomOffset}%`,
    '--goby-sub-brightness': String(subBrightness),
  } as CSSProperties;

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
      onDragEnter={(e) => {
        if (!e.dataTransfer?.types?.includes('Files')) return;
        e.preventDefault();
        dragDepthRef.current += 1;
        setIsDraggingSubtitle(true);
      }}
      onDragOver={(e) => {
        if (!e.dataTransfer?.types?.includes('Files')) return;
        e.preventDefault();
        e.dataTransfer.dropEffect = 'copy';
      }}
      onDragLeave={(e) => {
        if (!e.dataTransfer?.types?.includes('Files')) return;
        e.preventDefault();
        dragDepthRef.current = Math.max(0, dragDepthRef.current - 1);
        if (dragDepthRef.current === 0) {
          setIsDraggingSubtitle(false);
        }
      }}
      onDrop={(e) => {
        if (!e.dataTransfer?.files?.length) return;
        e.preventDefault();
        dragDepthRef.current = 0;
        setIsDraggingSubtitle(false);
        const files = Array.from(e.dataTransfer.files);
        const subFile = files.find((f) => detectLocalSubtitleExtension(f.name) !== null) ?? files[0];
        if (subFile) {
          void loadLocalSubtitleFile(subFile);
        }
      }}
    >
      <input
        ref={localSubInputRef}
        type="file"
        accept=".srt,.vtt,.ass,.ssa"
        style={{ display: 'none' }}
        onChange={(e) => {
          const f = e.target.files?.[0];
          e.target.value = '';
          if (f) {
            void loadLocalSubtitleFile(f);
          }
        }}
      />
      <div className="player-viewport">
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
              setPositionMs(ms);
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
            setPositionMs(ms);
            if (!e.currentTarget.ended) {
              setEnded(false);
            }
            if (session) {
              void api
                .reportProgress({
                  item_id: session.item_id,
                  asset_id: session.asset_id,
                  tier: session.tier,
                  position_ms: ms,
                  paused: e.currentTarget.paused,
                })
                .catch(() => undefined);
            }
          }}
          onEnded={() => {
            clearBuffering();
            setPaused(true);
            setEnded(true);
            latestPosMsRef.current = latestDurMsRef.current;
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

        <canvas ref={assCanvasRef} className="player-ass-canvas" data-subtitle-layer="ass" aria-hidden="true" />
        <canvas ref={pgsCanvasRef} className="player-ass-canvas" data-subtitle-layer="bitmap" aria-hidden="true" />
        {secondarySubLines.length > 0 && (
          <div className="player-secondary-sub" data-testid="player-secondary-sub" aria-live="off">
            {secondarySubLines.map((line, i) => (
              <div key={i} className="player-secondary-sub__line">
                {line}
              </div>
            ))}
          </div>
        )}

        <PlayerOverlays
          hudFeedback={hudFeedback}
          loading={loading}
          buffering={buffering}
          error={error}
          onRetry={handleSubtitleFallbackRenegotiate}
          onExit={handleExit}
          activeMarker={activeMarker}
          onSkipActiveMarker={triggerSkipActiveMarker}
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
          onCloseShortcuts={() => setShowShortcuts(false)}
          showMobileSheet={showMobileSheet}
          onCloseMobileSheet={() => setShowMobileSheet(false)}
          session={session}
          qualityOptions={qualityOptions}
          activeQualityOptionId={activeQualityOptionId}
          onQualityChange={handleQualityChange}
          selectedAudioIdx={selectedAudioIdx}
          onAudioChange={handleAudioChange}
          selectedSubIdx={selectedSubIdx}
          onSubtitleChange={handleSubtitleChange}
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
          onPlaybackRateChange={(rate) => updatePlaybackRate(rate, true)}
          chapters={chapters}
          activeChapter={activeChapter}
          onSelectChapter={seekToMs}
          pipSupported={pipSupported}
          isPip={isPip}
          onTogglePip={togglePip}
        />
        {longPressBoostRate !== null && (
          <div className="player-speed-boost-pill" data-testid="player-speed-boost-pill" aria-live="polite">
            <Icon name="skipForward" size={14} />
            <span>{longPressBoostRate}× Speed</span>
          </div>
        )}

        {isDraggingSubtitle && (
          <div className="player-drop-overlay" data-testid="player-subtitle-drop-overlay">
            <div className="player-drop-overlay__card">
              <Icon name="subtitles" size={28} />
              <strong>Drop subtitle to load</strong>
              <span>Supports .srt, .vtt, .ass, .ssa (local only)</span>
            </div>
          </div>
        )}

        <PlayerEpisodeDrawer
          open={showEpisodes}
          currentItemId={itemId}
          currentSeasonNum={item?.group_num}
          episodes={seriesEpisodes}
          onSelectEpisode={handleSelectEpisodeFromDrawer}
          onClose={() => setShowEpisodes(false)}
        />

        <PlayerStatsOverlay
          open={showStats}
          videoRef={videoRef}
          session={session}
          selectedAudioIdx={selectedAudioIdx}
          selectedSubIdx={selectedSubIdx}
          activeBitrateBps={
            activeHlsLevelIdx >= 0
              ? hlsLevels.find((l) => l.index === activeHlsLevelIdx)?.bitrate
              : undefined
          }
          onClose={() => setShowStats(false)}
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
        onPickLocalSubtitle={() => localSubInputRef.current?.click()}
        onClearLocalSubtitle={() => {
          setLocalSubtitle(null);
          flashHud('Local subtitle cleared', 'subtitles');
        }}
        onToggleEpisodes={() => setShowEpisodes((v) => !v)}
        onToggleStats={() => setShowStats((v) => !v)}
        onToggleShortcuts={() => setShowShortcuts((v) => !v)}
        onToggleWatched={() => {
          void handleToggleWatched();
        }}
        onToggleFavorite={() => {
          void handleToggleFavorite();
        }}
        onHoverChange={setHoveringControls}
        onWakeChrome={wakeChrome}
      />

      <PlayerControlsBar
        scrubberTrackRef={scrubberTrackRef}
        subTuneAnchorRef={subTuneAnchorRef}
        displayedPositionMs={displayedPositionMs}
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
        onScrubTrackPointerLeave={() => {
          if (!scrubTrackerRef.current.isDragging()) {
            setScrubPreview(null);
          }
        }}
        onScrubPointerDown={() => {
          ensureBifLoaded();
          scrubTrackerRef.current.beginPointerDrag(displayedPositionMs);
          setScrubbingMs(displayedPositionMs);
        }}
        onScrubPointerEnd={() => {
          commitActiveScrub();
          setScrubPreview(null);
        }}
        onScrubBlur={commitActiveScrub}
        onScrubChange={(nextMs) => {
          const immediateTarget = scrubTrackerRef.current.handleChange(nextMs);
          if (immediateTarget !== null) {
            seekToMs(immediateTarget);
          } else {
            setScrubbingMs(nextMs);
          }
          const thumbUrl = bifCacheRef.current?.getUrlAtMs(nextMs) ?? null;
          const ch = findActiveChapter(chapters, nextMs);
          if (scrubPreview || scrubTrackerRef.current.isDragging()) {
            setScrubPreview({
              ms: nextMs,
              ratio: Math.max(0, Math.min(1, nextMs / effectiveDurationMs)),
              thumbUrl,
              chapterTitle: ch?.title,
            });
          }
        }}
        onTogglePlayPause={() => togglePlayPause(false)}
        onSeekByMs={(deltaMs) => seekByMs(deltaMs, true)}
        onToggleMute={() => toggleMute(false)}
        onVolumeChange={(nextVol) => updateVolume(nextVol, false)}
        onSelectChapter={seekToMs}
        onQualityChange={handleQualityChange}
        onAudioChange={handleAudioChange}
        onSubtitleChange={handleSubtitleChange}
        onSecondarySubtitleChange={setSecondarySubIdx}
        onToggleSubTune={() => setShowSubTune((v) => !v)}
        onCloseSubTune={() => setShowSubTune(false)}
        onAdjustSubtitleOffsetMs={handleAdjustSubtitleOffsetMs}
        onResetSubtitleOffsetMs={handleResetSubtitleOffsetMs}
        onSubFontScaleChange={handleInlineSubFontScale}
        onSubBgOpacityChange={handleInlineSubBgOpacity}
        onSubBottomOffsetChange={handleInlineSubBottomOffset}
        onSubBrightnessChange={handleInlineSubBrightness}
        onPlaybackRateChange={(rate) => updatePlaybackRate(rate, true)}
        onToggleMobileSheet={() => setShowMobileSheet((v) => !v)}
        onTogglePip={togglePip}
        onToggleFullscreen={toggleFullscreen}
      />
    </div>
  );
}
