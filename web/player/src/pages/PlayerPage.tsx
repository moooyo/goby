import {
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
  type CSSProperties,
  type MouseEvent as ReactMouseEvent,
} from 'react';
import {
  api,
  type ItemDetail,
  type ItemSummary,
  type MarkerDTO,
  type PlaybackSessionResponse,
  type RenditionInfo,
  type SubtitleTrackDTO,
} from '../lib/api.ts';
import { buildClientCapability } from '../lib/capabilities.ts';
import {
  BifThumbnailCache,
  extractChapterMarkers,
  findActiveChapter,
  parseBif,
} from '../lib/bif.ts';
import { ScrubCommitTracker } from '../lib/playbackTuning.ts';
import {
  NativeMediaFramePlayer,
  detectNativeMseEngine,
} from '../lib/mediaframe/msePlayer.ts';
import {
  formatEpisodeCode,
  formatSubtitleLabel,
  formatTierLabel,
  formatTimestampMs,
  msToSeconds,
  secondsToMs,
} from '../lib/format.ts';
import {
  buildQualityOptions,
  DEFAULT_RENDITION_LADDER,
  extractSourceVideoMeta,
  resolveSubtitleSwitchAction,
  type HlsLevelSummary,
  type QualityCap,
} from '../lib/quality.ts';
import {
  DEFAULT_UP_NEXT_COUNTDOWN_SEC,
  formatPlaybackSpeedLabel,
  PLAYBACK_SPEED_OPTIONS,
  resolveNextEpisode,
  shouldShowUpNext,
  shouldTickUpNextCountdown,
  stepPlaybackSpeed,
} from '../lib/upNext.ts';
import { loadJassubRuntime, type JassubInstanceLike } from '../lib/subtitles/ass/jassubRuntime.ts';
import { PgsCanvasRenderer } from '../lib/subtitles/pgs/renderer.ts';
import {
  canRenderClientPGS,
  detectSubtitleCapabilities,
  disableClientASS,
  disableClientPGS,
} from '../lib/subtitles/subtitleCapabilities.ts';
import {
  applyVttBottomOffset,
  isAssCodec,
  isPgsCodec,
  isVttOrSrtCodec,
  resolveAssFontUrls,
  shiftVttTimestamps,
  srtToWebVtt,
} from '../lib/subtitles/vtt.ts';
import {
  DEFAULT_USER_PREFS,
  formatSubtitleOffsetMs,
  loadLocalPlaybackPrefs,
  matchPreferredTrackIndex,
  saveLocalPlaybackPrefs,
  type UserPlaybackPrefs,
} from '../lib/preferences.ts';
import {
  digitKeyToSeekMs,
  PLAYER_SHORTCUT_LEGEND,
  shouldIgnorePlayerShortcut,
} from '../lib/playerShortcuts.ts';
import { Icon, type IconName } from '../components/Icons';

const HEARTBEAT_INTERVAL_MS = 8_000;
const CHROME_AUTO_HIDE_MS = 3_000;
const INLINE_PREFS_DEBOUNCE_MS = 300;
const HUD_FEEDBACK_MS = 850;
const DOUBLE_CLICK_DELAY_MS = 210;
const DOUBLE_TAP_WINDOW_MS = 270;

interface PlayerPageProps {
  itemId: number;
  assetId?: number;
  restart?: boolean;
  prefs?: UserPlaybackPrefs;
  onUpdatePrefs?: (patch: Partial<UserPlaybackPrefs>) => Promise<void>;
  onExit: () => void;
  onPlayItem?: (itemId: number, restart?: boolean, assetId?: number) => void;
  onStateChanged: () => void;
  onNotify: (message: string) => void;
}

function isHlsStream(session: PlaybackSessionResponse, resolvedUrl: string): boolean {
  return session.tier !== 'direct_play' || /\.m3u8(?:\?|$)/i.test(resolvedUrl);
}

function resolveStoredQualityCap(
  storedId: string,
  ladder: readonly RenditionInfo[],
): QualityCap | null {
  if (!storedId || storedId === 'auto') return null;
  if (storedId.startsWith('rung:')) {
    const rungName = storedId.slice('rung:'.length);
    const rung = ladder.find((r) => r.name === rungName);
    if (rung) {
      return {
        id: storedId,
        width: rung.width,
        height: rung.height,
        bitrateBps: rung.bitrate_bps,
      };
    }
  }
  return null;
}

function blurOnPointerClick(event: ReactMouseEvent<HTMLButtonElement>): void {
  if (event.detail > 0) {
    event.currentTarget.blur();
  }
}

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

  const [item, setItem] = useState<ItemDetail | null>(null);
  const [session, setSession] = useState<PlaybackSessionResponse | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');

  const [paused, setPaused] = useState(true);
  const [muted, setMuted] = useState(initialLocalPrefs.muted);
  const [volume, setVolume] = useState(initialLocalPrefs.volume);
  const [playbackRate, setPlaybackRate] = useState<number>(initialLocalPrefs.playbackRate);
  const [isPip, setIsPip] = useState(false);
  const [ended, setEnded] = useState(false);
  const [nextEpisode, setNextEpisode] = useState<ItemSummary | null>(null);
  const [upNextDismissed, setUpNextDismissed] = useState(false);
  const [upNextCountdown, setUpNextCountdown] = useState<number>(DEFAULT_UP_NEXT_COUNTDOWN_SEC);
  const [autoPlayNext, setAutoPlayNext] = useState<boolean>(prefs.auto_play_next);
  const [positionMs, setPositionMs] = useState(0);
  const [durationMs, setDurationMs] = useState(0);

  // Local immediate subtitle style preview synced from user preferences and debounced on write.
  const [subFontScale, setSubFontScale] = useState<number>(prefs.subtitle_font_scale);
  const [subBgOpacity, setSubBgOpacity] = useState<number>(prefs.subtitle_bg_opacity);
  const [subBottomOffset, setSubBottomOffset] = useState<number>(prefs.subtitle_bottom_offset);

  // Auto-hide chrome, overlays, and center HUD feedback.
  const [chromeIdle, setChromeIdle] = useState(false);
  const [hoveringControls, setHoveringControls] = useState(false);
  const [showShortcuts, setShowShortcuts] = useState(false);
  const [showMobileSheet, setShowMobileSheet] = useState(false);
  const [hudFeedback, setHudFeedback] = useState<{
    id: number;
    label: string;
    icon?: IconName;
  } | null>(null);

  const [selectedAudioIdx, setSelectedAudioIdx] = useState<number | undefined>(undefined);
  const [negotiatedAudioIdx, setNegotiatedAudioIdx] = useState<number | undefined>(undefined);
  const [selectedSubIdx, setSelectedSubIdx] = useState<number>(-1);
  const [vttBlobUrl, setVttBlobUrl] = useState<string>('');
  const [subtitleOffsetMs, setSubtitleOffsetMs] = useState<number>(0);
  const [showSubTune, setShowSubTune] = useState<boolean>(false);
  const [renegotiateNonce, setRenegotiateNonce] = useState(0);

  const subtitleOffsetMsRef = useRef<number>(0);
  subtitleOffsetMsRef.current = subtitleOffsetMs;
  const subBottomOffsetRef = useRef<number>(subBottomOffset);
  subBottomOffsetRef.current = subBottomOffset;
  const rawVttRef = useRef<string>('');
  const vttBlobUrlRef = useRef<string>('');
  const jassubRef = useRef<JassubInstanceLike | null>(null);
  const pgsRendererRef = useRef<PgsCanvasRenderer | null>(null);
  const prefTracksAppliedRef = useRef<boolean>(false);
  const autoSkippedMarkersRef = useRef<Set<string>>(new Set());

  const [renditionLadder, setRenditionLadder] = useState<readonly RenditionInfo[]>(
    DEFAULT_RENDITION_LADDER,
  );
  const [qualityCap, setQualityCap] = useState<QualityCap | null>(initialQualityCap);
  const [selectedQualityId, setSelectedQualityId] = useState<string>(
    initialQualityCap ? initialQualityCap.id : 'auto',
  );
  const [hlsLevels, setHlsLevels] = useState<HlsLevelSummary[]>([]);
  const [activeHlsLevelIdx, setActiveHlsLevelIdx] = useState<number>(-1);
  const [videoHeightPx, setVideoHeightPx] = useState<number>(0);
  const [scrubPreview, setScrubPreview] = useState<{
    ms: number;
    ratio: number;
    thumbUrl: string | null;
    chapterTitle?: string;
  } | null>(null);
  const [scrubbingMs, setScrubbingMs] = useState<number | null>(null);
  const [bifReadyNonce, setBifReadyNonce] = useState(0);

  const nativePlayerRef = useRef<NativeMediaFramePlayer | null>(null);
  const scrubTrackerRef = useRef<ScrubCommitTracker>(new ScrubCommitTracker());
  const bifCacheRef = useRef<BifThumbnailCache | null>(null);
  const bifFetchKeyRef = useRef<string>('');
  const bifAbortRef = useRef<AbortController | null>(null);
  const bifPrefetchTimerRef = useRef<number | null>(null);
  const qualityCapRef = useRef<QualityCap | null>(qualityCap);
  const volumeRef = useRef<number>(volume);
  const mutedRef = useRef<boolean>(muted);
  const playbackRateRef = useRef<number>(playbackRate);
  const subPreferenceTouchedRef = useRef(false);
  const latestPosMsRef = useRef(0);
  const latestDurMsRef = useRef(0);
  const resumeTargetMsRef = useRef<number | undefined>(restart ? 0 : undefined);
  const activeSessionRef = useRef<PlaybackSessionResponse | null>(null);
  const stoppedRef = useRef(false);
  const unloadFlushedRef = useRef(false);

  const idleTimerRef = useRef<number | null>(null);
  const hudTimerRef = useRef<number | null>(null);
  const hudSeqRef = useRef<number>(0);
  const clickTimerRef = useRef<number | null>(null);
  const lastPointerTypeRef = useRef<string>('mouse');
  const lastTapRef = useRef<{ time: number; zone: 'left' | 'center' | 'right' } | null>(null);
  const tapTimerRef = useRef<number | null>(null);
  const prefsDebounceTimerRef = useRef<number | null>(null);
  const pendingPrefsPatchRef = useRef<Partial<UserPlaybackPrefs>>({});
  const onUpdatePrefsRef = useRef(onUpdatePrefs);

  qualityCapRef.current = qualityCap;
  volumeRef.current = volume;
  mutedRef.current = muted;
  playbackRateRef.current = playbackRate;
  onUpdatePrefsRef.current = onUpdatePrefs;

  const pipSupported = typeof document !== 'undefined' && Boolean(document.pictureInPictureEnabled);

  // Sync local mirror states whenever persisted user preferences update externally.
  useEffect(() => {
    setAutoPlayNext(prefs.auto_play_next);
    setSubFontScale(prefs.subtitle_font_scale);
    setSubBgOpacity(prefs.subtitle_bg_opacity);
    setSubBottomOffset(prefs.subtitle_bottom_offset);
  }, [
    prefs.auto_play_next,
    prefs.subtitle_font_scale,
    prefs.subtitle_bg_opacity,
    prefs.subtitle_bottom_offset,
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

  const flashHud = useCallback((label: string, icon?: IconName) => {
    hudSeqRef.current += 1;
    setHudFeedback({ id: hudSeqRef.current, label, icon });
    if (hudTimerRef.current !== null) {
      window.clearTimeout(hudTimerRef.current);
    }
    hudTimerRef.current = window.setTimeout(() => {
      hudTimerRef.current = null;
      setHudFeedback(null);
    }, HUD_FEEDBACK_MS);
  }, []);

  // Fetch canonical rendition ladder once for quality switching.
  useEffect(() => {
    const controller = new AbortController();
    api
      .getPlaybackCapabilities(controller.signal)
      .then((caps) => {
        if (caps.rendition_ladder && caps.rendition_ladder.length > 0) {
          setRenditionLadder(caps.rendition_ladder);
        }
      })
      .catch(() => undefined);
    return () => controller.abort();
  }, []);

  // Load item metadata for title + watched/favorite header buttons + source dimensions.
  useEffect(() => {
    const controller = new AbortController();
    setNextEpisode(null);
    setUpNextDismissed(false);
    setEnded(false);
    api
      .getItem(itemId, controller.signal)
      .then((detail) => setItem(detail))
      .catch(() => undefined);
    return () => controller.abort();
  }, [itemId]);

  // Resolve the next episode in the season/series when watching a TV episode.
  useEffect(() => {
    if (!item || item.kind !== 'episode' || !item.series_id) {
      setNextEpisode(null);
      return;
    }
    const controller = new AbortController();
    api
      .getSeriesEpisodes(item.series_id, undefined, controller.signal)
      .then((resp) => {
        if (!controller.signal.aborted) {
          setNextEpisode(resolveNextEpisode(item, resp.items ?? []));
        }
      })
      .catch(() => undefined);
    return () => controller.abort();
  }, [item]);

  // 1-RTT playback session bootstrap via POST /api/v1/playback/sessions.
  useEffect(() => {
    const controller = new AbortController();
    setLoading(true);
    setError('');
    setEnded(false);
    stoppedRef.current = false;
    unloadFlushedRef.current = false;

    const capability = buildClientCapability({
      supportsMseHls:
        typeof window !== 'undefined' &&
        (typeof window.ManagedMediaSource === 'function' ||
          typeof window.MediaSource === 'function'),
      supportsNativeHls: Boolean(videoRef.current?.canPlayType('application/vnd.apple.mpegurl')),
      maxWidth: qualityCap?.width,
      maxHeight: qualityCap?.height,
      maxBitrateBps: qualityCap?.bitrateBps,
    });

    const preferredSubIdx =
      selectedSubIdx >= 0 ? selectedSubIdx : subPreferenceTouchedRef.current ? -1 : undefined;

    api
      .startPlaybackSession(
        {
          item_id: itemId,
          asset_id: assetId,
          preferred_audio_idx: negotiatedAudioIdx,
          preferred_sub_idx: preferredSubIdx,
          start_position_ms: resumeTargetMsRef.current,
          client: capability,
        },
        controller.signal,
      )
      .then((resp) => {
        activeSessionRef.current = resp;
        setSession(resp);
        setPositionMs(resp.position_ms);
        setDurationMs(resp.duration_ms);
        latestPosMsRef.current = resp.position_ms;
        latestDurMsRef.current = resp.duration_ms;
        if (selectedAudioIdx === undefined && resp.selected_audio_idx >= 0) {
          setSelectedAudioIdx(resp.selected_audio_idx);
        }
        if (!prefTracksAppliedRef.current) {
          prefTracksAppliedRef.current = true;
          const prefAudio = matchPreferredTrackIndex(resp.audio_tracks, prefs.preferred_audio_lang);
          if (prefAudio !== undefined && prefAudio !== resp.selected_audio_idx) {
            setSelectedAudioIdx(prefAudio);
            resumeTargetMsRef.current = resp.position_ms;
            setNegotiatedAudioIdx(prefAudio);
          }
          if (!subPreferenceTouchedRef.current) {
            if (prefs.preferred_sub_lang === 'off') {
              subPreferenceTouchedRef.current = true;
              setSelectedSubIdx(-1);
            } else {
              const prefSub = matchPreferredTrackIndex(
                resp.subtitle_tracks,
                prefs.preferred_sub_lang,
              );
              if (prefSub !== undefined) {
                subPreferenceTouchedRef.current = true;
                setSelectedSubIdx(prefSub);
              } else if (resp.selected_sub_idx >= 0 && selectedSubIdx < 0) {
                setSelectedSubIdx(resp.selected_sub_idx);
              }
            }
          }
        } else if (
          !subPreferenceTouchedRef.current &&
          resp.selected_sub_idx >= 0 &&
          selectedSubIdx < 0
        ) {
          setSelectedSubIdx(resp.selected_sub_idx);
        }
      })
      .catch((err) => {
        if (!controller.signal.aborted) {
          setError(err instanceof Error ? err.message : 'Unable to start playback session.');
        }
      })
      .finally(() => {
        if (!controller.signal.aborted) {
          setLoading(false);
        }
      });

    return () => controller.abort();
    // Only re-negotiate when itemId, assetId, negotiated audio track, quality cap, or explicit renegotiation changes.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [itemId, assetId, negotiatedAudioIdx, qualityCap, renegotiateNonce]);

  const sendStopOnce = useCallback(() => {
    if (stoppedRef.current) return;
    const active = activeSessionRef.current;
    if (!active) return;
    stoppedRef.current = true;
    const finalPos = latestPosMsRef.current;
    const finalDur = latestDurMsRef.current || active.duration_ms;
    void api
      .reportStop({
        item_id: active.item_id,
        position_ms: finalPos,
        duration_ms: finalDur,
      })
      .then(() => onStateChanged())
      .catch(() => undefined);
  }, [onStateChanged]);

  // Flush playback position via keepalive fetch when closing/reloading the browser tab.
  useEffect(() => {
    const flushOnUnload = () => {
      if (unloadFlushedRef.current || stoppedRef.current) return;
      const active = activeSessionRef.current;
      if (!active) return;
      unloadFlushedRef.current = true;
      api.reportProgressKeepalive({
        item_id: active.item_id,
        asset_id: active.asset_id,
        tier: active.tier,
        position_ms: latestPosMsRef.current,
        paused: true,
      });
    };
    window.addEventListener('pagehide', flushOnUnload);
    window.addEventListener('beforeunload', flushOnUnload);
    return () => {
      window.removeEventListener('pagehide', flushOnUnload);
      window.removeEventListener('beforeunload', flushOnUnload);
    };
  }, []);

  // Ensure stop is reported, timers cleared, pending prefs flushed, and BIF blob URLs revoked on unmount.
  useEffect(() => {
    return () => {
      flushDebouncedPrefs();
      sendStopOnce();
      if (bifPrefetchTimerRef.current !== null) {
        window.clearTimeout(bifPrefetchTimerRef.current);
        bifPrefetchTimerRef.current = null;
      }
      if (idleTimerRef.current !== null) {
        window.clearTimeout(idleTimerRef.current);
        idleTimerRef.current = null;
      }
      if (hudTimerRef.current !== null) {
        window.clearTimeout(hudTimerRef.current);
        hudTimerRef.current = null;
      }
      if (clickTimerRef.current !== null) {
        window.clearTimeout(clickTimerRef.current);
        clickTimerRef.current = null;
      }
      if (tapTimerRef.current !== null) {
        window.clearTimeout(tapTimerRef.current);
        tapTimerRef.current = null;
      }
      bifAbortRef.current?.abort();
      bifCacheRef.current?.dispose();
      bifCacheRef.current = null;
      scrubTrackerRef.current.reset();
    };
  }, [sendStopOnce, flushDebouncedPrefs]);

  // Dispose cached BIF thumbnails whenever the active asset changes.
  useEffect(() => {
    const key = session ? `${session.asset_id}:${session.media_revision}` : '';
    if (bifFetchKeyRef.current !== key) {
      if (bifPrefetchTimerRef.current !== null) {
        window.clearTimeout(bifPrefetchTimerRef.current);
        bifPrefetchTimerRef.current = null;
      }
      bifAbortRef.current?.abort();
      bifAbortRef.current = null;
      bifCacheRef.current?.dispose();
      bifCacheRef.current = null;
      bifFetchKeyRef.current = '';
      scrubTrackerRef.current.reset();
      setScrubbingMs(null);
      setScrubPreview(null);
    }
  }, [session?.asset_id, session?.media_revision]);

  const ensureBifLoaded = useCallback(() => {
    if (!session || !session.asset_id || !session.ticket) return;
    const key = `${session.asset_id}:${session.media_revision}`;
    if (bifFetchKeyRef.current === key) return;
    bifFetchKeyRef.current = key;

    let bifUrl: string;
    try {
      bifUrl = api.getTrickplayBifUrl(session.asset_id, session.ticket);
    } catch {
      return;
    }

    const controller = new AbortController();
    bifAbortRef.current = controller;

    void (async () => {
      try {
        const resp = await fetch(bifUrl, { signal: controller.signal, credentials: 'omit' });
        if (!resp.ok) return; // 404 when trickplay.bif is not yet generated is expected.
        const buf = await resp.arrayBuffer();
        if (controller.signal.aborted) return;
        const archive = parseBif(buf);
        if (archive.frames.length === 0) return;
        bifCacheRef.current?.dispose();
        bifCacheRef.current = new BifThumbnailCache(archive);
        setBifReadyNonce((n) => n + 1);
      } catch {
        // Ignore network/abort/parse errors; scrubbing still works without thumbnails.
      }
    })();
  }, [session]);

  // Attach Direct Play, native mediaframe.v1 MSE/ManagedMediaSource, or native Safari HLS to <video>.
  useEffect(() => {
    const video = videoRef.current;
    if (!video || !session) return;

    let nativePlayer: NativeMediaFramePlayer | null = null;
    const startSec = msToSeconds(session.position_ms);

    setHlsLevels([]);
    setActiveHlsLevelIdx(-1);
    setVideoHeightPx(0);

    // Restore persisted audio/rate preferences on element attach.
    video.volume = volumeRef.current;
    video.muted = mutedRef.current;
    video.playbackRate = playbackRateRef.current;

    let resolvedUrl: string;
    try {
      resolvedUrl = api.resolveMediaUrl(session.stream_url);
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Untrusted stream URL.');
      return;
    }

    const useHls = isHlsStream(session, resolvedUrl);

    const onLoadedMetadata = () => {
      if (startSec > 0 && Number.isFinite(video.duration) && startSec < video.duration - 1) {
        video.currentTime = startSec;
      }
      if (Number.isFinite(video.duration) && video.duration > 0) {
        const dur = secondsToMs(video.duration);
        setDurationMs(dur);
        latestDurMsRef.current = dur;
      }
      if (video.videoHeight > 0) {
        setVideoHeightPx(video.videoHeight);
      }
      video.volume = volumeRef.current;
      video.muted = mutedRef.current;
      video.playbackRate = playbackRateRef.current;
    };

    const attachNativeVideoOrSafariHls = () => {
      if (useHls && !video.canPlayType('application/vnd.apple.mpegurl')) {
        setError('This browser does not support native MSE/ManagedMediaSource or HLS playback.');
        return;
      }
      video.addEventListener('loadedmetadata', onLoadedMetadata, { once: true });
      video.src = resolvedUrl;
      void video.play().catch(() => undefined);
    };

    const nativeEngine = useHls ? detectNativeMseEngine(session.native_stream) : null;
    if (nativeEngine && session.native_stream) {
      video.addEventListener('loadedmetadata', onLoadedMetadata, { once: true });
      nativePlayer = new NativeMediaFramePlayer(
        {
          video,
          manifest: session.native_stream,
          resolveUrl: (raw) => api.resolveMediaUrl(raw),
          startSec,
          onReady: () => {
            const variants = nativePlayer?.getVideoVariants() ?? [];
            if (variants.length > 0) {
              setHlsLevels(
                variants.map((v, index) => ({
                  index,
                  width: v.width,
                  height: v.height,
                  bitrate: v.bitrate_bps,
                })),
              );
              setActiveHlsLevelIdx(0);
              if (variants[0]!.height > 0) {
                setVideoHeightPx(variants[0]!.height);
              }
            }
            void video.play().catch(() => undefined);
          },
          onVideoVariantChanged: (variant, index) => {
            setActiveHlsLevelIdx(index);
            if (variant.height > 0) {
              setVideoHeightPx(variant.height);
            }
          },
          onFallback: () => {
            if (nativePlayerRef.current === nativePlayer) {
              nativePlayerRef.current = null;
            }
            nativePlayer = null;
            attachNativeVideoOrSafariHls();
          },
          onError: (msg) => {
            setError(`Playback error (${msg}).`);
          },
        },
        nativeEngine,
      );
      nativePlayerRef.current = nativePlayer;
      nativePlayer.attach();
    } else {
      attachNativeVideoOrSafariHls();
    }

    return () => {
      video.removeEventListener('loadedmetadata', onLoadedMetadata);
      if (nativePlayer) {
        nativePlayer.destroy();
        if (nativePlayerRef.current === nativePlayer) {
          nativePlayerRef.current = null;
        }
        nativePlayer = null;
      }
      setHlsLevels([]);
      setActiveHlsLevelIdx(-1);
      video.pause();
      video.removeAttribute('src');
      video.load();
    };
  }, [session]);

  const buildProcessedVtt = useCallback((rawVtt: string, offsetMs: number, bottomOffset: number) => {
    const shifted = shiftVttTimestamps(rawVtt, offsetMs);
    return applyVttBottomOffset(shifted, bottomOffset);
  }, []);

  // External subtitles: ASS via bundled jassub WASM canvas, PGS via Canvas bitmap renderer, OR VTT/SRT via <track>.
  useEffect(() => {
    const video = videoRef.current;
    const canvas = assCanvasRef.current;
    const pgsCanvas = pgsCanvasRef.current;
    if (!video || !session) return;

    const track: SubtitleTrackDTO | undefined =
      selectedSubIdx >= 0
        ? session.subtitle_tracks.find((t) => t.index === selectedSubIdx)
        : undefined;

    if (!track || !track.url || session.subtitle_delivery === 'burn_in') {
      rawVttRef.current = '';
      if (vttBlobUrlRef.current) {
        URL.revokeObjectURL(vttBlobUrlRef.current);
        vttBlobUrlRef.current = '';
      }
      setVttBlobUrl('');
      return;
    }

    let resolvedSubUrl: string;
    try {
      resolvedSubUrl = api.resolveMediaUrl(track.url);
    } catch {
      rawVttRef.current = '';
      setVttBlobUrl('');
      return;
    }

    const controller = new AbortController();
    let jassubInstance: JassubInstanceLike | null = null;
    let pgsRenderer: PgsCanvasRenderer | null = null;

    if (isAssCodec(track.codec)) {
      rawVttRef.current = '';
      setVttBlobUrl('');
      void (async () => {
        try {
          const resp = await fetch(resolvedSubUrl, {
            signal: controller.signal,
            credentials: 'omit',
          });
          if (!resp.ok) throw new Error(`HTTP ${resp.status}`);
          const scriptText = await resp.text();
          if (controller.signal.aborted) return;

          const bundle = await loadJassubRuntime();
          if (controller.signal.aborted) return;

          const embeddedFontUrls = resolveAssFontUrls(session.font_urls, (rawUrl) =>
            api.resolveMediaUrl(rawUrl),
          );

          jassubInstance = bundle.createInstance({
            video,
            canvas: canvas ?? undefined,
            subContent: scriptText,
            timeOffset: -(subtitleOffsetMsRef.current / 1000),
            workerUrl: bundle.assets.workerUrl,
            wasmUrl: bundle.assets.wasmUrl,
            modernWasmUrl: bundle.assets.modernWasmUrl,
            wasmWorkerUrl: bundle.assets.wasmWorkerUrl,
            modernWasmWorkerUrl: bundle.assets.modernWasmWorkerUrl,
            ...(embeddedFontUrls.length > 0 ? { fonts: embeddedFontUrls } : {}),
            availableFonts: { 'liberation sans': bundle.assets.defaultFontUrl },
            defaultFont: 'liberation sans',
            queryFonts: false,
            libassMemoryLimit: 64,
            libassGlyphLimit: 2048,
          });
          jassubRef.current = jassubInstance;
          await jassubInstance.ready;
        } catch (err) {
          if (controller.signal.aborted) return;
          disableClientASS();
          onNotify(
            err instanceof Error
              ? `Client ASS subtitle fallback: ${err.message}`
              : 'Client ASS subtitle failed; switching to server fallback.',
          );
          resumeTargetMsRef.current = latestPosMsRef.current;
          setRenegotiateNonce((n) => n + 1);
        }
      })();
    } else if (isPgsCodec(track.codec)) {
      rawVttRef.current = '';
      setVttBlobUrl('');
      if (pgsCanvas && canRenderClientPGS()) {
        const renderer = new PgsCanvasRenderer({
          video,
          canvas: pgsCanvas,
          url: resolvedSubUrl,
          timeOffsetMs: subtitleOffsetMsRef.current,
        });
        pgsRenderer = renderer;
        pgsRendererRef.current = renderer;
        void renderer.load().catch((err) => {
          if (controller.signal.aborted) return;
          disableClientPGS();
          onNotify(
            err instanceof Error
              ? `Client PGS subtitle fallback: ${err.message}`
              : 'Client PGS subtitle failed; switching to server fallback.',
          );
          resumeTargetMsRef.current = latestPosMsRef.current;
          setRenegotiateNonce((n) => n + 1);
        });
      }
    } else if (isVttOrSrtCodec(track.codec)) {
      void (async () => {
        try {
          const resp = await fetch(resolvedSubUrl, {
            signal: controller.signal,
            credentials: 'omit',
          });
          if (!resp.ok) throw new Error(`HTTP ${resp.status}`);
          const raw = await resp.text();
          if (controller.signal.aborted) return;
          const vtt = srtToWebVtt(raw);
          rawVttRef.current = vtt;
          const processed = buildProcessedVtt(
            vtt,
            subtitleOffsetMsRef.current,
            subBottomOffsetRef.current,
          );
          const nextUrl = URL.createObjectURL(new Blob([processed], { type: 'text/vtt' }));
          if (vttBlobUrlRef.current) {
            URL.revokeObjectURL(vttBlobUrlRef.current);
          }
          vttBlobUrlRef.current = nextUrl;
          setVttBlobUrl(nextUrl);
        } catch {
          if (!controller.signal.aborted) {
            rawVttRef.current = '';
            setVttBlobUrl('');
          }
        }
      })();
    } else {
      rawVttRef.current = '';
      setVttBlobUrl('');
    }

    return () => {
      controller.abort();
      if (jassubInstance) {
        if (jassubRef.current === jassubInstance) {
          jassubRef.current = null;
        }
        void jassubInstance.destroy().catch(() => undefined);
      }
      if (pgsRenderer) {
        if (pgsRendererRef.current === pgsRenderer) {
          pgsRendererRef.current = null;
        }
        pgsRenderer.dispose();
      }
      if (vttBlobUrlRef.current) {
        URL.revokeObjectURL(vttBlobUrlRef.current);
        vttBlobUrlRef.current = '';
      }
      rawVttRef.current = '';
    };
  }, [session, selectedSubIdx, onNotify, buildProcessedVtt]);

  // Apply live subtitle timing offset and vertical bottom offset without network re-fetch.
  useEffect(() => {
    if (jassubRef.current) {
      jassubRef.current.timeOffset = -(subtitleOffsetMs / 1000);
      void jassubRef.current.resize(true).catch(() => undefined);
    }
    if (pgsRendererRef.current) {
      pgsRendererRef.current.setTimeOffsetMs(subtitleOffsetMs);
    }
    if (rawVttRef.current) {
      const processed = buildProcessedVtt(rawVttRef.current, subtitleOffsetMs, subBottomOffset);
      const nextUrl = URL.createObjectURL(new Blob([processed], { type: 'text/vtt' }));
      if (vttBlobUrlRef.current) {
        URL.revokeObjectURL(vttBlobUrlRef.current);
      }
      vttBlobUrlRef.current = nextUrl;
      setVttBlobUrl(nextUrl);
    }
  }, [subtitleOffsetMs, subBottomOffset, buildProcessedVtt]);

  // Synchronize HTMLMediaElement.textTracks mode so dynamically mounted/removed WebVTT
  // <track> elements immediately display cues or turn completely off in Chromium/WebKit.
  useEffect(() => {
    const video = videoRef.current;
    if (!video) return;

    const syncTracks = () => {
      const tracks = video.textTracks;
      if (!tracks) return;
      if (!vttBlobUrl) {
        for (let i = 0; i < tracks.length; i += 1) {
          tracks[i]!.mode = 'disabled';
        }
        return;
      }
      for (let i = 0; i < tracks.length; i += 1) {
        tracks[i]!.mode = i === tracks.length - 1 ? 'showing' : 'disabled';
      }
    };

    syncTracks();
    const list = video.textTracks;
    list?.addEventListener?.('addtrack', syncTracks);
    return () => {
      list?.removeEventListener?.('addtrack', syncTracks);
    };
  }, [vttBlobUrl, selectedSubIdx, session]);

  // Keep HTMLVideoElement playbackRate synced with selected playback speed.
  useEffect(() => {
    const video = videoRef.current;
    if (video) {
      video.playbackRate = playbackRate;
    }
  }, [playbackRate, session]);

  // Track Picture-in-Picture state transitions.
  useEffect(() => {
    const video = videoRef.current;
    if (!video || !pipSupported) return;
    const onEnterPip = () => setIsPip(true);
    const onLeavePip = () => setIsPip(false);
    video.addEventListener('enterpictureinpicture', onEnterPip);
    video.addEventListener('leavepictureinpicture', onLeavePip);
    return () => {
      video.removeEventListener('enterpictureinpicture', onEnterPip);
      video.removeEventListener('leavepictureinpicture', onLeavePip);
    };
  }, [pipSupported]);

  // Write-through progress heartbeat via POST /api/v1/playback/progress.
  useEffect(() => {
    if (!session) return;

    const sendHeartbeat = (isPaused: boolean) => {
      void api
        .reportProgress({
          item_id: session.item_id,
          asset_id: session.asset_id,
          tier: session.tier,
          position_ms: latestPosMsRef.current,
          paused: isPaused,
        })
        .catch(() => undefined);
    };

    const timer = setInterval(() => {
      const video = videoRef.current;
      if (video && !video.paused) {
        sendHeartbeat(false);
      }
    }, HEARTBEAT_INTERVAL_MS);

    return () => clearInterval(timer);
  }, [session]);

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
    [flashHud],
  );

  const seekToMs = useCallback((targetMs: number) => {
    const video = videoRef.current;
    if (!video) return;
    const safeMs = Math.max(0, targetMs);
    video.currentTime = msToSeconds(safeMs);
    setPositionMs(safeMs);
    latestPosMsRef.current = safeMs;
  }, []);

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
    const el = stageRef.current;
    if (!el) return;
    if (document.fullscreenElement) {
      void document.exitFullscreen().catch(() => undefined);
    } else {
      void el.requestFullscreen?.().catch(() => undefined);
    }
  }, []);

  const togglePip = useCallback(() => {
    const video = videoRef.current;
    if (!video || !document.pictureInPictureEnabled) return;
    if (document.pictureInPictureElement) {
      void document.exitPictureInPicture().catch(() => undefined);
    } else if (typeof video.requestPictureInPicture === 'function') {
      void video.requestPictureInPicture().catch(() => undefined);
    }
  }, []);

  const handlePlayNextEpisode = useCallback(() => {
    if (!nextEpisode || !onPlayItem) return;
    flushDebouncedPrefs();
    sendStopOnce();
    onPlayItem(nextEpisode.id, false);
  }, [nextEpisode, onPlayItem, flushDebouncedPrefs, sendStopOnce]);

  const creditsMarker = session?.markers.find((m) => m.kind === 'credits');
  const upNextVisible = Boolean(
    nextEpisode &&
      onPlayItem &&
      !upNextDismissed &&
      !loading &&
      !error &&
      shouldShowUpNext({
        positionMs,
        durationMs: durationMs || session?.duration_ms || 0,
        ended,
        creditsStartMs: creditsMarker?.start_ms,
      }),
  );

  // Reset Up Next countdown only when card hides or auto-play is disabled.
  useEffect(() => {
    if (!upNextVisible || !autoPlayNext) {
      setUpNextCountdown(DEFAULT_UP_NEXT_COUNTDOWN_SEC);
    }
  }, [upNextVisible, autoPlayNext]);

  // Tick Up Next countdown only while playing (or after video ended); pause cleanly when user pauses!
  const upNextShouldTick = shouldTickUpNextCountdown({
    visible: upNextVisible,
    autoPlayNext,
    paused,
    ended,
  });

  useEffect(() => {
    if (!upNextShouldTick) return undefined;
    const timer = window.setInterval(() => {
      setUpNextCountdown((prev) => (prev > 0 ? prev - 1 : 0));
    }, 1000);
    return () => window.clearInterval(timer);
  }, [upNextShouldTick]);

  useEffect(() => {
    if (upNextShouldTick && upNextCountdown === 0) {
      handlePlayNextEpisode();
    }
  }, [upNextShouldTick, upNextCountdown, handlePlayNextEpisode]);

  const canAutoHide =
    !paused &&
    !loading &&
    !error &&
    scrubbingMs === null &&
    !hoveringControls &&
    !showSubTune &&
    !showShortcuts &&
    !showMobileSheet &&
    !upNextVisible;

  const canAutoHideRef = useRef(canAutoHide);
  canAutoHideRef.current = canAutoHide;

  const wakeChrome = useCallback(() => {
    setChromeIdle(false);
    if (idleTimerRef.current !== null) {
      window.clearTimeout(idleTimerRef.current);
      idleTimerRef.current = null;
    }
    if (canAutoHideRef.current) {
      idleTimerRef.current = window.setTimeout(() => {
        idleTimerRef.current = null;
        if (canAutoHideRef.current) {
          setChromeIdle(true);
        }
      }, CHROME_AUTO_HIDE_MS);
    }
  }, []);

  useEffect(() => {
    if (!canAutoHide) {
      setChromeIdle(false);
      if (idleTimerRef.current !== null) {
        window.clearTimeout(idleTimerRef.current);
        idleTimerRef.current = null;
      }
      return;
    }
    if (idleTimerRef.current !== null) {
      window.clearTimeout(idleTimerRef.current);
    }
    idleTimerRef.current = window.setTimeout(() => {
      idleTimerRef.current = null;
      if (canAutoHideRef.current) {
        setChromeIdle(true);
      }
    }, CHROME_AUTO_HIDE_MS);
    return () => {
      if (idleTimerRef.current !== null) {
        window.clearTimeout(idleTimerRef.current);
        idleTimerRef.current = null;
      }
    };
  }, [canAutoHide]);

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

  const handleSubtitleChange = useCallback(
    (nextIdx: number) => {
      subPreferenceTouchedRef.current = true;
      setSelectedSubIdx(nextIdx);
      if (nextIdx < 0) {
        setShowSubTune(false);
      }
      const subCaps = detectSubtitleCapabilities();
      const decision = resolveSubtitleSwitchAction({
        nextIdx,
        session,
        clientAssEnabled: subCaps.ass,
        clientPgsEnabled: subCaps.pgs,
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
    [session, onNotify],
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
      onNotify('Subtitles Off');
      flashHud('Subtitles Off', 'subtitles');
      return;
    }
    const next = tracks[curPos + 1]!;
    handleSubtitleChange(next.index);
    const label = formatSubtitleLabel(next);
    onNotify(`Subtitles: ${label}`);
    flashHud(`Subtitles: ${label}`, 'subtitles');
  }, [session, selectedSubIdx, handleSubtitleChange, onNotify, flashHud]);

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
    [qualityOptions, qualityCap, onNotify],
  );

  const activeMarker: MarkerDTO | undefined = session?.markers.find(
    (m) =>
      (m.kind === 'intro' || m.kind === 'recap' || m.kind === 'credits') &&
      positionMs >= m.start_ms &&
      positionMs < m.end_ms - 1000,
  );

  const triggerSkipActiveMarker = useCallback(() => {
    if (!activeMarker) return;
    seekToMs(activeMarker.end_ms);
    const label = activeMarker.title || (activeMarker.kind === 'credits' ? 'Credits' : 'Intro');
    flashHud(`Skipped ${label}`, 'skipForward');
  }, [activeMarker, seekToMs, flashHud]);

  // Honor user auto-skip Intro / Credits preferences at most once per marker interval.
  useEffect(() => {
    if (!activeMarker || loading || error) return;
    const shouldSkipIntro = activeMarker.kind === 'intro' && prefs.auto_skip_intro;
    const shouldSkipCredits =
      activeMarker.kind === 'credits' && prefs.auto_skip_credits && !upNextVisible;
    if (!shouldSkipIntro && !shouldSkipCredits) return;
    const key = `${activeMarker.kind}:${activeMarker.start_ms}:${activeMarker.end_ms}`;
    if (autoSkippedMarkersRef.current.has(key)) return;
    autoSkippedMarkersRef.current.add(key);
    seekToMs(activeMarker.end_ms);
    onNotify(
      `Auto-skipped ${activeMarker.title || (activeMarker.kind === 'credits' ? 'Credits' : 'Intro')}`,
    );
  }, [
    activeMarker,
    loading,
    error,
    prefs.auto_skip_intro,
    prefs.auto_skip_credits,
    upNextVisible,
    seekToMs,
    onNotify,
  ]);

  const effectiveDurationMs = Math.max(durationMs, session?.duration_ms ?? 0, 1);

  // Keyboard shortcuts while player is mounted.
  useEffect(() => {
    const onKeyDown = (event: KeyboardEvent) => {
      if (
        shouldIgnorePlayerShortcut({
          key: event.key,
          metaKey: event.metaKey,
          ctrlKey: event.ctrlKey,
          altKey: event.altKey,
          target: event.target as HTMLElement | null,
        })
      ) {
        return;
      }

      if (event.key === 'Escape') {
        event.preventDefault();
        if (showShortcuts) {
          setShowShortcuts(false);
          return;
        }
        if (showSubTune) {
          setShowSubTune(false);
          return;
        }
        if (showMobileSheet) {
          setShowMobileSheet(false);
          return;
        }
        handleExit();
        return;
      }

      wakeChrome();

      const digitTarget = digitKeyToSeekMs(event.key, effectiveDurationMs);
      if (digitTarget !== null) {
        event.preventDefault();
        seekToMs(digitTarget);
        flashHud(`${Number.parseInt(event.key, 10) * 10}% · ${formatTimestampMs(digitTarget)}`);
        return;
      }

      switch (event.key) {
        case ' ':
        case 'k':
        case 'K':
          event.preventDefault();
          togglePlayPause(true);
          break;
        case '[':
          event.preventDefault();
          setSubtitleOffsetMs((prev) => {
            const next = Math.max(-30_000, prev - 100);
            const label = formatSubtitleOffsetMs(next);
            onNotify(`Subtitle timing: ${label}`);
            flashHud(`Subtitles ${label}`, 'subtitles');
            return next;
          });
          break;
        case ']':
          event.preventDefault();
          setSubtitleOffsetMs((prev) => {
            const next = Math.min(30_000, prev + 100);
            const label = formatSubtitleOffsetMs(next);
            onNotify(`Subtitle timing: ${label}`);
            flashHud(`Subtitles ${label}`, 'subtitles');
            return next;
          });
          break;
        case 'ArrowLeft':
        case 'j':
        case 'J':
          event.preventDefault();
          seekByMs(-10_000, true);
          break;
        case 'ArrowRight':
        case 'l':
        case 'L':
          event.preventDefault();
          seekByMs(10_000, true);
          break;
        case 'ArrowUp':
          event.preventDefault();
          updateVolume((mutedRef.current ? 0 : volumeRef.current) + 0.05, true);
          break;
        case 'ArrowDown':
          event.preventDefault();
          updateVolume((mutedRef.current ? 0 : volumeRef.current) - 0.05, true);
          break;
        case '<':
          event.preventDefault();
          updatePlaybackRate(stepPlaybackSpeed(playbackRateRef.current, -1), true);
          break;
        case '>':
          event.preventDefault();
          updatePlaybackRate(stepPlaybackSpeed(playbackRateRef.current, 1), true);
          break;
        case 'm':
        case 'M':
          event.preventDefault();
          toggleMute(true);
          break;
        case 'c':
        case 'C':
          event.preventDefault();
          cycleSubtitles();
          break;
        case 'f':
        case 'F':
          event.preventDefault();
          toggleFullscreen();
          break;
        case 'p':
        case 'P':
          if (pipSupported) {
            event.preventDefault();
            togglePip();
          }
          break;
        case 's':
        case 'S':
          if (activeMarker) {
            event.preventDefault();
            triggerSkipActiveMarker();
          }
          break;
        case 'n':
        case 'N':
          if (nextEpisode && onPlayItem) {
            event.preventDefault();
            handlePlayNextEpisode();
          }
          break;
        case '?':
          event.preventDefault();
          setShowShortcuts((v) => !v);
          break;
      }
    };
    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  }, [
    showShortcuts,
    showSubTune,
    showMobileSheet,
    handleExit,
    wakeChrome,
    effectiveDurationMs,
    seekToMs,
    flashHud,
    togglePlayPause,
    onNotify,
    seekByMs,
    updateVolume,
    updatePlaybackRate,
    toggleMute,
    cycleSubtitles,
    toggleFullscreen,
    pipSupported,
    togglePip,
    activeMarker,
    triggerSkipActiveMarker,
    nextEpisode,
    onPlayItem,
    handlePlayNextEpisode,
  ]);

  // Close the Subtitle Sync popover when clicking elsewhere in the topbar or control bar
  // (while keeping it open when clicking the video viewport so users can pause/resume while syncing).
  useEffect(() => {
    if (!showSubTune) return;
    const onPointerDown = (event: PointerEvent) => {
      const target = event.target as HTMLElement | null;
      if (!target) return;
      if (subTuneAnchorRef.current?.contains(target)) return;
      if (target.closest('.player-topbar, .player-controls')) {
        setShowSubTune(false);
      }
    };
    document.addEventListener('pointerdown', onPointerDown);
    return () => document.removeEventListener('pointerdown', onPointerDown);
  }, [showSubTune]);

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
    setSelectedAudioIdx(nextIdx);
    if (nativePlayerRef.current?.selectAudioTrack(nextIdx)) {
      const track = session?.audio_tracks.find((t) => t.index === nextIdx);
      const label = track?.title || track?.language?.toUpperCase() || `Track ${nextIdx}`;
      onNotify(`Audio: ${label}`);
      return;
    }
    resumeTargetMsRef.current = latestPosMsRef.current;
    setNegotiatedAudioIdx(nextIdx);
  }

  const handleVideoClick = useCallback(
    (event: ReactMouseEvent<HTMLVideoElement>) => {
      const pointerType = lastPointerTypeRef.current;

      if (pointerType === 'touch') {
        const rect = event.currentTarget.getBoundingClientRect();
        const ratio = rect.width > 0 ? (event.clientX - rect.left) / rect.width : 0.5;
        const zone: 'left' | 'center' | 'right' =
          ratio < 0.33 ? 'left' : ratio > 0.67 ? 'right' : 'center';
        const now = Date.now();
        const prev = lastTapRef.current;

        if (prev && now - prev.time <= DOUBLE_TAP_WINDOW_MS && prev.zone === zone) {
          lastTapRef.current = null;
          if (tapTimerRef.current !== null) {
            window.clearTimeout(tapTimerRef.current);
            tapTimerRef.current = null;
          }
          if (zone === 'left') {
            seekByMs(-10_000, true);
          } else if (zone === 'right') {
            seekByMs(10_000, true);
          } else {
            togglePlayPause(true);
          }
          return;
        }

        lastTapRef.current = { time: now, zone };
        if (tapTimerRef.current !== null) {
          window.clearTimeout(tapTimerRef.current);
        }
        tapTimerRef.current = window.setTimeout(() => {
          tapTimerRef.current = null;
          lastTapRef.current = null;
          setChromeIdle((idle) => {
            const nextIdle = !idle;
            if (!nextIdle && canAutoHideRef.current) {
              if (idleTimerRef.current !== null) {
                window.clearTimeout(idleTimerRef.current);
              }
              idleTimerRef.current = window.setTimeout(() => {
                idleTimerRef.current = null;
                if (canAutoHideRef.current) {
                  setChromeIdle(true);
                }
              }, CHROME_AUTO_HIDE_MS);
            }
            return nextIdle;
          });
        }, DOUBLE_TAP_WINDOW_MS);
        return;
      }

      // Mouse / pen: single click toggles play/pause; double-click toggles fullscreen cleanly.
      wakeChrome();
      if (event.detail >= 2) {
        if (clickTimerRef.current !== null) {
          window.clearTimeout(clickTimerRef.current);
          clickTimerRef.current = null;
        }
        toggleFullscreen();
        return;
      }

      if (clickTimerRef.current !== null) {
        window.clearTimeout(clickTimerRef.current);
      }
      clickTimerRef.current = window.setTimeout(() => {
        clickTimerRef.current = null;
        togglePlayPause(true);
      }, DOUBLE_CLICK_DELAY_MS);
    },
    [seekByMs, togglePlayPause, toggleFullscreen, wakeChrome],
  );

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
  }, [bifReadyNonce]);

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
    [ensureBifLoaded, effectiveDurationMs, chapters],
  );

  const scheduleBifPrefetch = useCallback(() => {
    if (!session || bifFetchKeyRef.current !== '') return;
    if (bifPrefetchTimerRef.current !== null) return;
    bifPrefetchTimerRef.current = window.setTimeout(() => {
      bifPrefetchTimerRef.current = null;
      ensureBifLoaded();
    }, 250);
  }, [session, ensureBifLoaded]);

  const commitActiveScrub = useCallback(() => {
    const targetMs = scrubTrackerRef.current.commitPointerDrag();
    setScrubbingMs(null);
    if (targetMs !== null) {
      seekToMs(targetMs);
    }
  }, [seekToMs]);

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

  const handleToggleAutoPlayNext = (next: boolean) => {
    setAutoPlayNext(next);
    if (onUpdatePrefs) {
      void onUpdatePrefs({ auto_play_next: next }).catch(() => undefined);
    }
  };

  const displayedPositionMs = scrubbingMs ?? positionMs;

  const playerStageStyle = {
    '--goby-sub-scale': String(subFontScale),
    '--goby-sub-bg-alpha': String(subBgOpacity),
    '--goby-sub-bottom': `${subBottomOffset}%`,
  } as CSSProperties;

  const nextEpisodeThumbUrl = useMemo(() => {
    const raw = nextEpisode?.backdrop_url || nextEpisode?.poster_url || '';
    if (!raw) return '';
    try {
      return api.resolveMediaUrl(raw);
    } catch {
      return '';
    }
  }, [nextEpisode?.backdrop_url, nextEpisode?.poster_url]);

  const isChromeHidden = canAutoHide && chromeIdle;
  const upNextProgressPct = Math.max(
    0,
    Math.min(100, (upNextCountdown / DEFAULT_UP_NEXT_COUNTDOWN_SEC) * 100),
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
    >
      <div className="player-viewport">
        <video
          ref={videoRef}
          className="player-video"
          playsInline
          onPointerDown={(e) => {
            lastPointerTypeRef.current = e.pointerType || 'mouse';
          }}
          onClick={handleVideoClick}
          onPlay={(e) => {
            setPaused(false);
            setEnded(false);
            e.currentTarget.playbackRate = playbackRateRef.current;
          }}
          onPause={() => {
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

        <canvas ref={assCanvasRef} className="player-ass-canvas" aria-hidden="true" />
        <canvas ref={pgsCanvasRef} className="player-ass-canvas" aria-hidden="true" />

        {hudFeedback && (
          <div
            key={hudFeedback.id}
            className="player-hud-feedback"
            role="status"
            aria-live="polite"
          >
            {hudFeedback.icon && <Icon name={hudFeedback.icon} size={20} />}
            <span>{hudFeedback.label}</span>
          </div>
        )}

        {loading && (
          <div className="player-overlay">
            <div className="spinner" aria-label="Loading stream" />
            <p>Preparing stream…</p>
          </div>
        )}

        {error && (
          <div className="player-overlay">
            <p className="alert alert--error" role="alert">
              {error}
            </p>
            <div className="player-overlay__actions">
              <button
                type="button"
                className="btn btn--primary"
                onClick={() => {
                  resumeTargetMsRef.current = latestPosMsRef.current;
                  setRenegotiateNonce((n) => n + 1);
                }}
              >
                Retry
              </button>
              <button type="button" className="btn btn--ghost" onClick={handleExit}>
                Back
              </button>
            </div>
          </div>
        )}

        {activeMarker && !(upNextVisible && activeMarker.kind === 'credits') && (
          <button
            type="button"
            className="skip-marker-btn"
            onClick={(e) => {
              blurOnPointerClick(e);
              triggerSkipActiveMarker();
            }}
          >
            <Icon name="skipForward" size={16} />
            <span>
              Skip {activeMarker.title || (activeMarker.kind === 'credits' ? 'Credits' : 'Intro')}
            </span>
          </button>
        )}

        {upNextVisible && nextEpisode && (
          <aside className="up-next-card" aria-label="Up Next">
            {nextEpisodeThumbUrl && (
              <div className="up-next-card__thumb">
                <img src={nextEpisodeThumbUrl} alt="" />
              </div>
            )}
            <div className="up-next-card__body">
              <div className="up-next-card__kicker">
                {autoPlayNext
                  ? paused && !ended
                    ? `Up Next · Paused (${upNextCountdown}s)`
                    : `Up Next · Playing in ${upNextCountdown}s`
                  : 'Up Next'}
              </div>
              <div className="up-next-card__title">
                {formatEpisodeCode(nextEpisode.group_num, nextEpisode.item_num) ? (
                  <span className="up-next-card__code">
                    {formatEpisodeCode(nextEpisode.group_num, nextEpisode.item_num)}
                  </span>
                ) : null}
                <strong>{nextEpisode.title}</strong>
              </div>
              {autoPlayNext && (
                <div className="up-next-card__bar" aria-hidden="true">
                  <span style={{ width: `${upNextProgressPct}%` }} />
                </div>
              )}
              <div className="up-next-card__actions">
                <button
                  type="button"
                  className="btn btn--primary"
                  onClick={handlePlayNextEpisode}
                >
                  <Icon name="play" size={16} />
                  <span>Play Next</span>
                </button>
                <button
                  type="button"
                  className="btn btn--ghost"
                  onClick={() => setUpNextDismissed(true)}
                >
                  Cancel
                </button>
              </div>
              <label className="up-next-card__toggle">
                <input
                  type="checkbox"
                  checked={autoPlayNext}
                  onChange={(e) => handleToggleAutoPlayNext(e.target.checked)}
                />
                <span>Auto-play next</span>
              </label>
            </div>
          </aside>
        )}

        {showShortcuts && (
          <div
            className="player-modal-backdrop"
            role="presentation"
            onClick={(e) => {
              if (e.target === e.currentTarget) {
                setShowShortcuts(false);
              }
            }}
          >
            <div
              className="shortcuts-modal"
              role="dialog"
              aria-modal="true"
              aria-label="Keyboard shortcuts"
            >
              <div className="shortcuts-modal__header">
                <strong>Keyboard Shortcuts</strong>
                <button
                  type="button"
                  className="btn btn--ghost btn--icon"
                  aria-label="Close keyboard shortcuts"
                  onClick={() => setShowShortcuts(false)}
                >
                  <Icon name="close" size={16} />
                </button>
              </div>
              <ul className="shortcuts-modal__list">
                {PLAYER_SHORTCUT_LEGEND.map((entry) => (
                  <li key={entry.description} className="shortcuts-modal__row">
                    <span>{entry.description}</span>
                    <span className="shortcuts-modal__keys">
                      {entry.keys.map((k) => (
                        <kbd key={k}>{k}</kbd>
                      ))}
                    </span>
                  </li>
                ))}
              </ul>
            </div>
          </div>
        )}

        {showMobileSheet && (
          <div
            className="player-modal-backdrop player-modal-backdrop--sheet"
            role="presentation"
            onClick={(e) => {
              if (e.target === e.currentTarget) {
                setShowMobileSheet(false);
              }
            }}
          >
            <div
              className="player-mobile-sheet"
              role="dialog"
              aria-modal="true"
              aria-label="Playback settings and tracks"
            >
              <div className="player-mobile-sheet__header">
                <strong>Tracks &amp; Settings</strong>
                <button
                  type="button"
                  className="btn btn--ghost btn--icon"
                  aria-label="Close playback settings"
                  onClick={() => setShowMobileSheet(false)}
                >
                  <Icon name="close" size={16} />
                </button>
              </div>

              <div className="player-mobile-sheet__body">
                {session && qualityOptions.length > 1 && (
                  <label className="player-mobile-sheet__field">
                    <span>Quality</span>
                    <select
                      value={activeQualityOptionId}
                      onChange={(e) => handleQualityChange(e.target.value)}
                    >
                      {qualityOptions.map((opt) => (
                        <option key={opt.id} value={opt.id}>
                          {opt.label}
                        </option>
                      ))}
                    </select>
                  </label>
                )}

                {session && session.audio_tracks.length > 0 && (
                  <label className="player-mobile-sheet__field">
                    <span>Audio</span>
                    <select
                      value={selectedAudioIdx ?? session.selected_audio_idx}
                      onChange={(e) => handleAudioChange(Number(e.target.value))}
                    >
                      {session.audio_tracks.map((track) => (
                        <option key={track.index} value={track.index}>
                          {[
                            track.title || track.language?.toUpperCase() || `Track ${track.index}`,
                            track.codec.toUpperCase(),
                            track.channels ? `${track.channels}ch` : '',
                          ]
                            .filter(Boolean)
                            .join(' · ')}
                        </option>
                      ))}
                    </select>
                  </label>
                )}

                {session && session.subtitle_tracks.length > 0 && (
                  <label className="player-mobile-sheet__field">
                    <span>Subtitles</span>
                    <select
                      value={selectedSubIdx}
                      onChange={(e) => handleSubtitleChange(Number(e.target.value))}
                    >
                      <option value={-1}>Subtitles Off</option>
                      {session.subtitle_tracks.map((track) => (
                        <option key={track.index} value={track.index}>
                          {formatSubtitleLabel(track)}
                        </option>
                      ))}
                    </select>
                  </label>
                )}

                {session &&
                  selectedSubIdx >= 0 &&
                  session.subtitle_delivery !== 'burn_in' && (
                    <div className="player-mobile-sheet__subtune">
                      <div className="subtitle-tune-popover__header">
                        <span>Subtitle Sync</span>
                        <span className="subtitle-tune-popover__value">
                          {formatSubtitleOffsetMs(subtitleOffsetMs)}
                        </span>
                      </div>
                      <div className="subtitle-tune-popover__offsets">
                        <button
                          type="button"
                          className="btn btn--ghost"
                          onClick={() => setSubtitleOffsetMs((v) => Math.max(-30_000, v - 500))}
                        >
                          -500ms
                        </button>
                        <button
                          type="button"
                          className="btn btn--ghost"
                          onClick={() => setSubtitleOffsetMs((v) => Math.max(-30_000, v - 100))}
                        >
                          -100ms
                        </button>
                        <button
                          type="button"
                          className="btn btn--ghost"
                          onClick={() => setSubtitleOffsetMs(0)}
                        >
                          0ms
                        </button>
                        <button
                          type="button"
                          className="btn btn--ghost"
                          onClick={() => setSubtitleOffsetMs((v) => Math.min(30_000, v + 100))}
                        >
                          +100ms
                        </button>
                        <button
                          type="button"
                          className="btn btn--ghost"
                          onClick={() => setSubtitleOffsetMs((v) => Math.min(30_000, v + 500))}
                        >
                          +500ms
                        </button>
                      </div>
                      {onUpdatePrefs && (
                        <div className="subtitle-tune-popover__styles">
                          <label className="subtitle-tune-popover__slider">
                            <span>Size ({Math.round(subFontScale * 100)}%)</span>
                            <input
                              type="range"
                              min={0.75}
                              max={1.75}
                              step={0.05}
                              value={subFontScale}
                              onChange={(e) => handleInlineSubFontScale(Number(e.target.value))}
                            />
                          </label>
                          <label className="subtitle-tune-popover__slider">
                            <span>Background ({Math.round(subBgOpacity * 100)}%)</span>
                            <input
                              type="range"
                              min={0}
                              max={1}
                              step={0.05}
                              value={subBgOpacity}
                              onChange={(e) => handleInlineSubBgOpacity(Number(e.target.value))}
                            />
                          </label>
                          <label className="subtitle-tune-popover__slider">
                            <span>Bottom Offset ({subBottomOffset}%)</span>
                            <input
                              type="range"
                              min={0}
                              max={16}
                              step={1}
                              value={subBottomOffset}
                              onChange={(e) => handleInlineSubBottomOffset(Number(e.target.value))}
                            />
                          </label>
                        </div>
                      )}
                    </div>
                  )}

                <label className="player-mobile-sheet__field">
                  <span>Playback Speed</span>
                  <select
                    value={playbackRate}
                    onChange={(e) => updatePlaybackRate(Number(e.target.value), true)}
                  >
                    {PLAYBACK_SPEED_OPTIONS.map((rate) => (
                      <option key={rate} value={rate}>
                        {formatPlaybackSpeedLabel(rate)}
                      </option>
                    ))}
                  </select>
                </label>

                {chapters.length > 0 && (
                  <label className="player-mobile-sheet__field">
                    <span>Chapters</span>
                    <select
                      value={activeChapter ? activeChapter.start_ms : chapters[0]!.start_ms}
                      onChange={(e) => {
                        seekToMs(Number(e.target.value));
                        setShowMobileSheet(false);
                      }}
                    >
                      {chapters.map((ch, idx) => (
                        <option key={`${ch.start_ms}-${idx}`} value={ch.start_ms}>
                          {`${formatTimestampMs(ch.start_ms)} · ${ch.title || `Chapter ${idx + 1}`}`}
                        </option>
                      ))}
                    </select>
                  </label>
                )}
              </div>
            </div>
          </div>
        )}
      </div>

      <header
        className="player-topbar"
        onPointerEnter={() => setHoveringControls(true)}
        onPointerLeave={() => setHoveringControls(false)}
        onFocus={wakeChrome}
      >
        <div className="player-topbar__left">
          <button
            type="button"
            className="btn btn--ghost"
            onClick={(e) => {
              blurOnPointerClick(e);
              handleExit();
            }}
          >
            <Icon name="back" size={18} />
            <span>Back</span>
          </button>
          <div className="player-title">
            <strong>{item?.title ?? `Item #${itemId}`}</strong>
            {session && <span className="tier-pill">{formatTierLabel(session.tier)}</span>}
            {session && activeHeightBadge && (
              <span className="tier-pill tier-pill--muted" data-testid="active-quality-badge">
                {activeHeightBadge}
              </span>
            )}
            {session?.subtitle_delivery === 'burn_in' && (
              <span className="tier-pill tier-pill--muted">Sub Burn-in</span>
            )}
          </div>
        </div>

        <div className="player-topbar__right">
          <button
            type="button"
            className={`btn btn--ghost btn--icon player-shortcuts-btn ${
              showShortcuts ? 'is-active' : ''
            }`}
            title="Keyboard shortcuts (?)"
            aria-label="Keyboard shortcuts"
            aria-expanded={showShortcuts}
            onClick={(e) => {
              blurOnPointerClick(e);
              setShowShortcuts((v) => !v);
            }}
          >
            <Icon name="keyboard" size={18} />
          </button>
          {item && (
            <>
              <button
                type="button"
                className={`btn btn--ghost btn--icon ${item.user_state.watched ? 'is-active' : ''}`}
                title={item.user_state.watched ? 'Watched' : 'Mark watched'}
                aria-label="Toggle watched"
                onClick={(e) => {
                  blurOnPointerClick(e);
                  void handleToggleWatched();
                }}
              >
                <Icon name="check" size={18} />
              </button>
              <button
                type="button"
                className={`btn btn--ghost btn--icon ${
                  item.user_state.favorite ? 'is-active' : ''
                }`}
                title={item.user_state.favorite ? 'Favorited' : 'Favorite'}
                aria-label="Toggle favorite"
                onClick={(e) => {
                  blurOnPointerClick(e);
                  void handleToggleFavorite();
                }}
              >
                <Icon name={item.user_state.favorite ? 'heartFilled' : 'heart'} size={18} />
              </button>
            </>
          )}
        </div>
      </header>

      <footer
        className="player-controls"
        onPointerEnter={() => setHoveringControls(true)}
        onPointerLeave={() => setHoveringControls(false)}
        onFocus={wakeChrome}
      >
        <div className="player-scrubber">
          <span className="player-time">{formatTimestampMs(displayedPositionMs)}</span>
          <div
            className="player-scrubber__track"
            ref={scrubberTrackRef}
            onPointerEnter={(e) => updateScrubPreviewFromClientX(e.clientX)}
            onPointerMove={(e) => updateScrubPreviewFromClientX(e.clientX)}
            onPointerLeave={() => {
              if (!scrubTrackerRef.current.isDragging()) {
                setScrubPreview(null);
              }
            }}
          >
            {scrubPreview && (
              <div
                className="scrub-preview"
                data-testid="scrub-preview"
                style={{ left: `${Math.max(8, Math.min(92, scrubPreview.ratio * 100))}%` }}
              >
                {scrubPreview.thumbUrl && (
                  <img
                    src={scrubPreview.thumbUrl}
                    alt=""
                    className="scrub-preview__img"
                    draggable={false}
                  />
                )}
                <div className="scrub-preview__meta">
                  <span className="scrub-preview__time">
                    {formatTimestampMs(scrubPreview.ms)}
                  </span>
                  {scrubPreview.chapterTitle && (
                    <span className="scrub-preview__chapter">{scrubPreview.chapterTitle}</span>
                  )}
                </div>
              </div>
            )}

            {chapters.length > 0 && (
              <div className="player-scrubber__ticks" aria-hidden="true">
                {chapters.map((ch, idx) => {
                  if (ch.start_ms <= 0 || ch.start_ms >= effectiveDurationMs) return null;
                  const pct = (ch.start_ms / effectiveDurationMs) * 100;
                  return (
                    <span
                      key={`${ch.start_ms}-${idx}`}
                      className="player-scrubber__tick"
                      style={{ left: `${pct}%` }}
                      title={ch.title || `Chapter ${idx + 1}`}
                    />
                  );
                })}
              </div>
            )}

            <input
              type="range"
              min={0}
              max={effectiveDurationMs}
              step={1000}
              value={Math.min(displayedPositionMs, effectiveDurationMs)}
              aria-label="Seek position"
              onPointerDown={() => {
                ensureBifLoaded();
                scrubTrackerRef.current.beginPointerDrag(displayedPositionMs);
                setScrubbingMs(displayedPositionMs);
              }}
              onPointerUp={() => {
                commitActiveScrub();
                setScrubPreview(null);
              }}
              onPointerCancel={() => {
                commitActiveScrub();
                setScrubPreview(null);
              }}
              onBlur={() => {
                commitActiveScrub();
              }}
              onChange={(e) => {
                const nextMs = Number(e.target.value);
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
            />
          </div>
          <span className="player-time">
            {formatTimestampMs(durationMs || session?.duration_ms)}
          </span>
        </div>

        <div className="player-bar">
          <div className="player-bar__group">
            <button
              type="button"
              className="btn btn--primary btn--icon"
              aria-label={paused ? 'Play' : 'Pause'}
              onClick={(e) => {
                blurOnPointerClick(e);
                togglePlayPause(false);
              }}
            >
              <Icon name={paused ? 'play' : 'pause'} size={18} />
            </button>

            <button
              type="button"
              className="btn btn--ghost"
              onClick={(e) => {
                blurOnPointerClick(e);
                seekByMs(-10_000, true);
              }}
            >
              -10s
            </button>
            <button
              type="button"
              className="btn btn--ghost"
              onClick={(e) => {
                blurOnPointerClick(e);
                seekByMs(10_000, true);
              }}
            >
              +10s
            </button>

            <button
              type="button"
              className="btn btn--ghost btn--icon"
              aria-label={muted ? 'Unmute' : 'Mute'}
              onClick={(e) => {
                blurOnPointerClick(e);
                toggleMute(false);
              }}
            >
              <Icon name={muted || volume === 0 ? 'mute' : 'volume'} size={18} />
            </button>

            <input
              type="range"
              className="volume-slider"
              min={0}
              max={1}
              step={0.05}
              value={muted ? 0 : volume}
              aria-label="Volume"
              onChange={(e) => updateVolume(Number(e.target.value), false)}
            />
          </div>

          <div className="player-bar__group">
            <div className="player-bar__secondary">
              {chapters.length > 0 && (
                <label className="track-picker" data-testid="chapter-picker">
                  <Icon name="collections" size={16} />
                  <select
                    aria-label="Chapters"
                    value={activeChapter ? activeChapter.start_ms : chapters[0]!.start_ms}
                    onChange={(e) => seekToMs(Number(e.target.value))}
                  >
                    {chapters.map((ch, idx) => (
                      <option key={`${ch.start_ms}-${idx}`} value={ch.start_ms}>
                        {`${formatTimestampMs(ch.start_ms)} · ${ch.title || `Chapter ${idx + 1}`}`}
                      </option>
                    ))}
                  </select>
                </label>
              )}

              {session && qualityOptions.length > 1 && (
                <label className="track-picker">
                  <Icon name="quality" size={16} />
                  <select
                    aria-label="Video quality"
                    value={activeQualityOptionId}
                    onChange={(e) => handleQualityChange(e.target.value)}
                  >
                    {qualityOptions.map((opt) => (
                      <option key={opt.id} value={opt.id}>
                        {opt.label}
                      </option>
                    ))}
                  </select>
                </label>
              )}

              {session && session.audio_tracks.length > 0 && (
                <label className="track-picker">
                  <Icon name="audio" size={16} />
                  <select
                    aria-label="Audio track"
                    value={selectedAudioIdx ?? session.selected_audio_idx}
                    onChange={(e) => handleAudioChange(Number(e.target.value))}
                  >
                    {session.audio_tracks.map((track) => (
                      <option key={track.index} value={track.index}>
                        {[
                          track.title || track.language?.toUpperCase() || `Track ${track.index}`,
                          track.codec.toUpperCase(),
                          track.channels ? `${track.channels}ch` : '',
                        ]
                          .filter(Boolean)
                          .join(' · ')}
                      </option>
                    ))}
                  </select>
                </label>
              )}

              {session && session.subtitle_tracks.length > 0 && (
                <>
                  <label className="track-picker">
                    <Icon name="subtitles" size={16} />
                    <select
                      aria-label="Subtitle track"
                      value={selectedSubIdx}
                      onChange={(e) => handleSubtitleChange(Number(e.target.value))}
                    >
                      <option value={-1}>Subtitles Off</option>
                      {session.subtitle_tracks.map((track) => (
                        <option key={track.index} value={track.index}>
                          {formatSubtitleLabel(track)}
                        </option>
                      ))}
                    </select>
                  </label>

                  {selectedSubIdx >= 0 && session.subtitle_delivery !== 'burn_in' && (
                    <div className="subtitle-tune-anchor" ref={subTuneAnchorRef}>
                      <button
                        type="button"
                        className={`btn btn--ghost subtitle-tune-trigger ${
                          showSubTune || subtitleOffsetMs !== 0 ? 'is-active' : ''
                        }`}
                        aria-label="Subtitle timing and style"
                        aria-expanded={showSubTune}
                        title="Subtitle timing offset ([ / ]) and style"
                        onClick={(e) => {
                          blurOnPointerClick(e);
                          setShowSubTune((v) => !v);
                        }}
                      >
                        <span>
                          {subtitleOffsetMs === 0
                            ? 'Sync'
                            : formatSubtitleOffsetMs(subtitleOffsetMs)}
                        </span>
                      </button>

                      {showSubTune && (
                        <div
                          className="subtitle-tune-popover"
                          role="dialog"
                          aria-label="Subtitle timing and style controls"
                        >
                          <div className="subtitle-tune-popover__header">
                            <strong>Subtitle Sync</strong>
                            <div className="subtitle-tune-popover__header-right">
                              <span className="subtitle-tune-popover__value">
                                {formatSubtitleOffsetMs(subtitleOffsetMs)}
                              </span>
                              <button
                                type="button"
                                className="btn btn--ghost subtitle-tune-popover__close"
                                aria-label="Close subtitle controls"
                                onClick={() => setShowSubTune(false)}
                              >
                                <Icon name="close" size={14} />
                              </button>
                            </div>
                          </div>
                          <div className="subtitle-tune-popover__offsets">
                            <button
                              type="button"
                              className="btn btn--ghost"
                              onClick={() =>
                                setSubtitleOffsetMs((v) => Math.max(-30_000, v - 500))
                              }
                            >
                              -500ms
                            </button>
                            <button
                              type="button"
                              className="btn btn--ghost"
                              onClick={() =>
                                setSubtitleOffsetMs((v) => Math.max(-30_000, v - 100))
                              }
                            >
                              -100ms
                            </button>
                            <button
                              type="button"
                              className="btn btn--ghost"
                              onClick={() => setSubtitleOffsetMs(0)}
                            >
                              0ms
                            </button>
                            <button
                              type="button"
                              className="btn btn--ghost"
                              onClick={() =>
                                setSubtitleOffsetMs((v) => Math.min(30_000, v + 100))
                              }
                            >
                              +100ms
                            </button>
                            <button
                              type="button"
                              className="btn btn--ghost"
                              onClick={() =>
                                setSubtitleOffsetMs((v) => Math.min(30_000, v + 500))
                              }
                            >
                              +500ms
                            </button>
                          </div>

                          {onUpdatePrefs && (
                            <div className="subtitle-tune-popover__styles">
                              <label className="subtitle-tune-popover__slider">
                                <span>Size ({Math.round(subFontScale * 100)}%)</span>
                                <input
                                  type="range"
                                  aria-label="Inline subtitle font size"
                                  min={0.75}
                                  max={1.75}
                                  step={0.05}
                                  value={subFontScale}
                                  onChange={(e) =>
                                    handleInlineSubFontScale(Number(e.target.value))
                                  }
                                />
                              </label>
                              <label className="subtitle-tune-popover__slider">
                                <span>Background ({Math.round(subBgOpacity * 100)}%)</span>
                                <input
                                  type="range"
                                  aria-label="Inline subtitle background opacity"
                                  min={0}
                                  max={1}
                                  step={0.05}
                                  value={subBgOpacity}
                                  onChange={(e) =>
                                    handleInlineSubBgOpacity(Number(e.target.value))
                                  }
                                />
                              </label>
                              <label className="subtitle-tune-popover__slider">
                                <span>Bottom Offset ({subBottomOffset}%)</span>
                                <input
                                  type="range"
                                  aria-label="Inline subtitle bottom offset"
                                  min={0}
                                  max={16}
                                  step={1}
                                  value={subBottomOffset}
                                  onChange={(e) =>
                                    handleInlineSubBottomOffset(Number(e.target.value))
                                  }
                                />
                              </label>
                            </div>
                          )}
                        </div>
                      )}
                    </div>
                  )}
                </>
              )}

              <label className="track-picker">
                <select
                  aria-label="Playback speed"
                  value={playbackRate}
                  onChange={(e) => updatePlaybackRate(Number(e.target.value), true)}
                >
                  {PLAYBACK_SPEED_OPTIONS.map((rate) => (
                    <option key={rate} value={rate}>
                      {formatPlaybackSpeedLabel(rate)}
                    </option>
                  ))}
                </select>
              </label>
            </div>

            <button
              type="button"
              className={`btn btn--ghost btn--icon player-mobile-sheet-btn ${
                showMobileSheet ? 'is-active' : ''
              }`}
              aria-label="Playback settings and tracks"
              aria-expanded={showMobileSheet}
              title="Tracks & Settings"
              onClick={(e) => {
                blurOnPointerClick(e);
                setShowMobileSheet((v) => !v);
              }}
            >
              <Icon name="settings" size={18} />
            </button>

            {pipSupported && (
              <button
                type="button"
                className={`btn btn--ghost btn--icon ${isPip ? 'is-active' : ''}`}
                aria-label={isPip ? 'Exit picture-in-picture' : 'Picture-in-picture'}
                title="Picture-in-Picture (P)"
                onClick={(e) => {
                  blurOnPointerClick(e);
                  togglePip();
                }}
              >
                <Icon name="pip" size={18} />
              </button>
            )}

            <button
              type="button"
              className="btn btn--ghost btn--icon"
              aria-label="Toggle fullscreen"
              title="Fullscreen (F)"
              onClick={(e) => {
                blurOnPointerClick(e);
                toggleFullscreen();
              }}
            >
              <Icon name="fullscreen" size={18} />
            </button>
          </div>
        </div>
      </footer>
    </div>
  );
}
