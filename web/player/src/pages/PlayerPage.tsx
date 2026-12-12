import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import Hls from 'hls.js';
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
import {
  buildLowLatencyHlsConfig,
  ScrubCommitTracker,
} from '../lib/playbackTuning.ts';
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
} from '../lib/upNext.ts';
import { loadJassubRuntime, type JassubInstanceLike } from '../lib/subtitles/ass/jassubRuntime.ts';
import {
  detectSubtitleCapabilities,
  disableClientASS,
} from '../lib/subtitles/subtitleCapabilities.ts';
import { isAssCodec, isVttOrSrtCodec, resolveAssFontUrls, srtToWebVtt } from '../lib/subtitles/vtt.ts';
import { Icon } from '../components/Icons';

const HEARTBEAT_INTERVAL_MS = 8_000;

interface PlayerPageProps {
  itemId: number;
  assetId?: number;
  restart?: boolean;
  onExit: () => void;
  onPlayItem?: (itemId: number, restart?: boolean, assetId?: number) => void;
  onStateChanged: () => void;
  onNotify: (message: string) => void;
}

function isHlsStream(session: PlaybackSessionResponse, resolvedUrl: string): boolean {
  return session.tier !== 'direct_play' || /\.m3u8(?:\?|$)/i.test(resolvedUrl);
}

export function PlayerPage({
  itemId,
  assetId,
  restart = false,
  onExit,
  onPlayItem,
  onStateChanged,
  onNotify,
}: PlayerPageProps) {
  const stageRef = useRef<HTMLDivElement>(null);
  const videoRef = useRef<HTMLVideoElement>(null);
  const assCanvasRef = useRef<HTMLCanvasElement>(null);
  const scrubberTrackRef = useRef<HTMLDivElement>(null);

  const [item, setItem] = useState<ItemDetail | null>(null);
  const [session, setSession] = useState<PlaybackSessionResponse | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');

  const [paused, setPaused] = useState(true);
  const [muted, setMuted] = useState(false);
  const [volume, setVolume] = useState(1);
  const [playbackRate, setPlaybackRate] = useState<number>(1);
  const [isPip, setIsPip] = useState(false);
  const [ended, setEnded] = useState(false);
  const [nextEpisode, setNextEpisode] = useState<ItemSummary | null>(null);
  const [upNextDismissed, setUpNextDismissed] = useState(false);
  const [upNextCountdown, setUpNextCountdown] = useState<number>(DEFAULT_UP_NEXT_COUNTDOWN_SEC);
  const [positionMs, setPositionMs] = useState(0);
  const [durationMs, setDurationMs] = useState(0);

  const [selectedAudioIdx, setSelectedAudioIdx] = useState<number | undefined>(undefined);
  const [negotiatedAudioIdx, setNegotiatedAudioIdx] = useState<number | undefined>(undefined);
  const [selectedSubIdx, setSelectedSubIdx] = useState<number>(-1);
  const [vttBlobUrl, setVttBlobUrl] = useState<string>('');
  const [renegotiateNonce, setRenegotiateNonce] = useState(0);

  const [renditionLadder, setRenditionLadder] = useState<readonly RenditionInfo[]>(DEFAULT_RENDITION_LADDER);
  const [qualityCap, setQualityCap] = useState<QualityCap | null>(null);
  const [selectedQualityId, setSelectedQualityId] = useState<string>('auto');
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

  const hlsRef = useRef<Hls | null>(null);
  const nativePlayerRef = useRef<NativeMediaFramePlayer | null>(null);
  const scrubTrackerRef = useRef<ScrubCommitTracker>(new ScrubCommitTracker());
  const bifCacheRef = useRef<BifThumbnailCache | null>(null);
  const bifFetchKeyRef = useRef<string>('');
  const bifAbortRef = useRef<AbortController | null>(null);
  const bifPrefetchTimerRef = useRef<number | null>(null);
  const qualityCapRef = useRef<QualityCap | null>(null);
  const playbackRateRef = useRef<number>(1);
  const subPreferenceTouchedRef = useRef(false);
  const latestPosMsRef = useRef(0);
  const latestDurMsRef = useRef(0);
  const resumeTargetMsRef = useRef<number | undefined>(restart ? 0 : undefined);
  const activeSessionRef = useRef<PlaybackSessionResponse | null>(null);
  const stoppedRef = useRef(false);

  qualityCapRef.current = qualityCap;
  playbackRateRef.current = playbackRate;
  const pipSupported = typeof document !== 'undefined' && Boolean(document.pictureInPictureEnabled);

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

    const capability = buildClientCapability({
      supportsMseHls: Hls.isSupported(),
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
        if (!subPreferenceTouchedRef.current && resp.selected_sub_idx >= 0 && selectedSubIdx < 0) {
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

  // Ensure stop is reported and BIF blob URLs are revoked if the player unmounts.
  useEffect(() => {
    return () => {
      sendStopOnce();
      if (bifPrefetchTimerRef.current !== null) {
        window.clearTimeout(bifPrefetchTimerRef.current);
        bifPrefetchTimerRef.current = null;
      }
      bifAbortRef.current?.abort();
      bifCacheRef.current?.dispose();
      bifCacheRef.current = null;
      scrubTrackerRef.current.reset();
    };
  }, [sendStopOnce]);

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

  // Attach Direct Play, native mediaframe.v1 MSE/ManagedMediaSource, or hls.js CMAF stream to <video>.
  useEffect(() => {
    const video = videoRef.current;
    if (!video || !session) return;

    let hls: Hls | null = null;
    let nativePlayer: NativeMediaFramePlayer | null = null;
    let mediaRecoveryCount = 0;
    const startSec = msToSeconds(session.position_ms);

    setHlsLevels([]);
    setActiveHlsLevelIdx(-1);
    setVideoHeightPx(0);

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
      video.playbackRate = playbackRateRef.current;
    };

    const attachLegacyHlsOrDirect = () => {
      if (useHls && Hls.isSupported()) {
        hls = new Hls(buildLowLatencyHlsConfig(startSec, Hls.DefaultConfig.streamController));
        hlsRef.current = hls;
        // hls.js v1.7 parses av1C into bare 4CC "av01" on muxed fMP4 tracks, which
        // Chromium MSE rejects unless qualified with the manifest's RFC 6381 codec.
        const hlsInstance = hls;
        const origTrigger = hlsInstance.trigger.bind(hlsInstance);
        hlsInstance.trigger = ((event: string, data: unknown) => {
          if (event === Hls.Events.BUFFER_CODECS && data && typeof data === 'object') {
            const tracks = data as Record<string, { codec?: string; levelCodec?: string } | undefined>;
            const av = tracks.audiovideo;
            if (av) {
              const lvl = hlsInstance.levels[hlsInstance.currentLevel >= 0 ? hlsInstance.currentLevel : 0];
              const qualified = lvl?.videoCodec && lvl.videoCodec.startsWith('av01.') ? lvl.videoCodec : 'av01.0.04M.08';
              if (av.codec && /(?:^|,)av01(?:,|$)/.test(av.codec)) {
                av.codec = av.codec.replace(/(^|,)av01(?=,|$)/, `$1${qualified}`);
              }
              if (av.levelCodec && /(?:^|,)av01(?:,|$)/.test(av.levelCodec)) {
                av.levelCodec = av.levelCodec.replace(/(^|,)av01(?=,|$)/, `$1${qualified}`);
              }
            }
          }
          return origTrigger(event as never, data as never);
        }) as typeof hlsInstance.trigger;
        hls.loadSource(resolvedUrl);
        hls.attachMedia(video);
        hls.on(Hls.Events.MANIFEST_PARSED, () => {
          const parsedLevels: HlsLevelSummary[] = hlsInstance.levels.map((lvl, index) => ({
            index,
            width: lvl.width || 0,
            height: lvl.height || 0,
            bitrate: lvl.bitrate || 0,
          }));
          setHlsLevels(parsedLevels);
          if (qualityCapRef.current && parsedLevels.length > 0) {
            // Top variant in a capped Tier 3 master.m3u8 matches the requested cap.
            hlsInstance.currentLevel = 0;
            setActiveHlsLevelIdx(0);
          } else if (hlsInstance.currentLevel >= 0) {
            setActiveHlsLevelIdx(hlsInstance.currentLevel);
          } else if (parsedLevels.length > 0) {
            setActiveHlsLevelIdx(0);
          }
          void video.play().catch(() => undefined);
        });
        hls.on(Hls.Events.LEVEL_SWITCHED, (_event, data) => {
          setActiveHlsLevelIdx(data.level);
          const lvl = hlsInstance.levels[data.level];
          if (lvl?.height && lvl.height > 0) {
            setVideoHeightPx(lvl.height);
          }
        });
        hls.on(Hls.Events.ERROR, (_event, data) => {
          if (!data.fatal) return;
          if (data.type === Hls.ErrorTypes.MEDIA_ERROR && mediaRecoveryCount < 1) {
            mediaRecoveryCount += 1;
            hls?.recoverMediaError();
            return;
          }
          setError(`Playback error (${data.details}).`);
        });
      } else if (useHls && video.canPlayType('application/vnd.apple.mpegurl')) {
        video.addEventListener('loadedmetadata', onLoadedMetadata, { once: true });
        video.src = resolvedUrl;
        void video.play().catch(() => undefined);
      } else {
        video.addEventListener('loadedmetadata', onLoadedMetadata, { once: true });
        video.src = resolvedUrl;
        void video.play().catch(() => undefined);
      }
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
            attachLegacyHlsOrDirect();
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
      attachLegacyHlsOrDirect();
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
      if (hls) {
        hls.destroy();
      }
      if (hlsRef.current === hls) {
        hlsRef.current = null;
      }
      setHlsLevels([]);
      setActiveHlsLevelIdx(-1);
      video.pause();
      video.removeAttribute('src');
      video.load();
    };
  }, [session]);

  // External subtitles: ASS via bundled jassub WASM canvas OR VTT/SRT via <track>.
  useEffect(() => {
    const video = videoRef.current;
    const canvas = assCanvasRef.current;
    if (!video || !session) return;

    const track: SubtitleTrackDTO | undefined =
      selectedSubIdx >= 0
        ? session.subtitle_tracks.find((t) => t.index === selectedSubIdx)
        : undefined;

    if (!track || !track.url || session.subtitle_delivery === 'burn_in') {
      setVttBlobUrl('');
      return;
    }

    let resolvedSubUrl: string;
    try {
      resolvedSubUrl = api.resolveMediaUrl(track.url);
    } catch {
      setVttBlobUrl('');
      return;
    }

    const controller = new AbortController();
    let jassubInstance: JassubInstanceLike | null = null;
    let createdBlobUrl = '';

    if (isAssCodec(track.codec)) {
      setVttBlobUrl('');
      void (async () => {
        try {
          const resp = await fetch(resolvedSubUrl, { signal: controller.signal, credentials: 'omit' });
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
    } else if (isVttOrSrtCodec(track.codec)) {
      void (async () => {
        try {
          const resp = await fetch(resolvedSubUrl, { signal: controller.signal, credentials: 'omit' });
          if (!resp.ok) throw new Error(`HTTP ${resp.status}`);
          const raw = await resp.text();
          if (controller.signal.aborted) return;
          const vtt = srtToWebVtt(raw);
          createdBlobUrl = URL.createObjectURL(new Blob([vtt], { type: 'text/vtt' }));
          setVttBlobUrl(createdBlobUrl);
        } catch {
          if (!controller.signal.aborted) {
            setVttBlobUrl('');
          }
        }
      })();
    } else {
      setVttBlobUrl('');
    }

    return () => {
      controller.abort();
      if (jassubInstance) {
        void jassubInstance.destroy().catch(() => undefined);
      }
      if (createdBlobUrl) {
        URL.revokeObjectURL(createdBlobUrl);
      }
    };
  }, [session, selectedSubIdx, onNotify]);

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
      // Show the most recently attached subtitle track and disable stale ones.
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
    sendStopOnce();
    onExit();
  }, [sendStopOnce, onExit]);

  const togglePlayPause = useCallback(() => {
    const video = videoRef.current;
    if (!video) return;
    if (video.paused) {
      void video.play().catch(() => undefined);
    } else {
      video.pause();
    }
  }, []);

  const seekByMs = useCallback((deltaMs: number) => {
    const video = videoRef.current;
    if (!video) return;
    const maxSec = Number.isFinite(video.duration) && video.duration > 0 ? video.duration : msToSeconds(latestDurMsRef.current);
    const nextSec = Math.max(0, Math.min(maxSec || Number.MAX_SAFE_INTEGER, video.currentTime + deltaMs / 1000));
    video.currentTime = nextSec;
    const nextMs = secondsToMs(nextSec);
    setPositionMs(nextMs);
    latestPosMsRef.current = nextMs;
  }, []);

  const seekToMs = useCallback((targetMs: number) => {
    const video = videoRef.current;
    if (!video) return;
    const safeMs = Math.max(0, targetMs);
    video.currentTime = msToSeconds(safeMs);
    setPositionMs(safeMs);
    latestPosMsRef.current = safeMs;
  }, []);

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
    sendStopOnce();
    onPlayItem(nextEpisode.id, false);
  }, [nextEpisode, onPlayItem, sendStopOnce]);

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

  // Countdown timer for auto-playing the next episode once Up Next is visible.
  useEffect(() => {
    if (!upNextVisible) {
      setUpNextCountdown(DEFAULT_UP_NEXT_COUNTDOWN_SEC);
      return undefined;
    }
    const timer = window.setInterval(() => {
      setUpNextCountdown((prev) => (prev > 0 ? prev - 1 : 0));
    }, 1000);
    return () => window.clearInterval(timer);
  }, [upNextVisible]);

  useEffect(() => {
    if (upNextVisible && upNextCountdown === 0) {
      handlePlayNextEpisode();
    }
  }, [upNextVisible, upNextCountdown, handlePlayNextEpisode]);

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
      const clientAssEnabled = detectSubtitleCapabilities().ass;
      const decision = resolveSubtitleSwitchAction({
        nextIdx,
        session,
        clientAssEnabled,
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
      handleSubtitleChange(tracks[0]!.index);
      return;
    }
    const curPos = tracks.findIndex((t) => t.index === selectedSubIdx);
    if (curPos < 0 || curPos === tracks.length - 1) {
      handleSubtitleChange(-1);
      onNotify('Subtitles Off');
      return;
    }
    const next = tracks[curPos + 1]!;
    handleSubtitleChange(next.index);
    onNotify(`Subtitles: ${formatSubtitleLabel(next)}`);
  }, [session, selectedSubIdx, handleSubtitleChange, onNotify]);

  const handleQualityChange = useCallback(
    (nextId: string) => {
      const opt = qualityOptions.find((o) => o.id === nextId);
      if (!opt) return;

      if (nextId === 'auto') {
        setSelectedQualityId('auto');
        if (qualityCap !== null) {
          resumeTargetMsRef.current = latestPosMsRef.current;
          setQualityCap(null);
          onNotify('Quality: Auto');
          return;
        }
        if (nativePlayerRef.current) {
          nativePlayerRef.current.selectVideoVariant('auto');
        } else if (hlsRef.current) {
          hlsRef.current.currentLevel = -1;
        }
        onNotify('Quality: Auto');
        return;
      }

      if (opt.hlsLevelIndex !== undefined && nativePlayerRef.current) {
        if (nativePlayerRef.current.selectVideoVariant(opt.hlsLevelIndex)) {
          setActiveHlsLevelIdx(opt.hlsLevelIndex);
          setSelectedQualityId(opt.id);
          onNotify(`Quality: ${opt.label}`);
          return;
        }
      }

      if (opt.hlsLevelIndex !== undefined && hlsRef.current) {
        hlsRef.current.currentLevel = opt.hlsLevelIndex;
        setActiveHlsLevelIdx(opt.hlsLevelIndex);
        setSelectedQualityId(opt.id);
        onNotify(`Quality: ${opt.label}`);
        return;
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

  // Keyboard shortcuts while player is mounted.
  useEffect(() => {
    const onKeyDown = (event: KeyboardEvent) => {
      if ((event.target as HTMLElement | null)?.closest('select,input,button')) return;
      switch (event.key) {
        case ' ':
        case 'k':
        case 'K':
          event.preventDefault();
          togglePlayPause();
          break;
        case 'ArrowLeft':
          event.preventDefault();
          seekByMs(-10_000);
          break;
        case 'ArrowRight':
          event.preventDefault();
          seekByMs(10_000);
          break;
        case 'm':
        case 'M':
          if (videoRef.current) {
            videoRef.current.muted = !videoRef.current.muted;
            setMuted(videoRef.current.muted);
          }
          break;
        case 'c':
        case 'C':
          event.preventDefault();
          cycleSubtitles();
          break;
        case 'f':
        case 'F':
          toggleFullscreen();
          break;
        case 'Escape':
          handleExit();
          break;
      }
    };
    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  }, [togglePlayPause, seekByMs, cycleSubtitles, toggleFullscreen, handleExit]);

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

  const activeMarker: MarkerDTO | undefined = session?.markers.find(
    (m) =>
      (m.kind === 'intro' || m.kind === 'recap' || m.kind === 'credits') &&
      positionMs >= m.start_ms &&
      positionMs < m.end_ms - 1000,
  );

  const chapters = useMemo(
    () => extractChapterMarkers(session?.markers),
    [session?.markers],
  );

  const activeChapter = useMemo(
    () => findActiveChapter(chapters, positionMs),
    [chapters, positionMs],
  );

  const effectiveDurationMs = Math.max(durationMs, session?.duration_ms ?? 0, 1);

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
    // Defer slightly past initial frame decode so BIF never competes with init.mp4 + first chunk.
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

  const displayedPositionMs = scrubbingMs ?? positionMs;

  return (
    <div className="player-shell" ref={stageRef}>
      <header className="player-topbar">
        <div className="player-topbar__left">
          <button type="button" className="btn btn--ghost" onClick={handleExit}>
            <Icon name="back" size={18} />
            <span>Back</span>
          </button>
          <div className="player-title">
            <strong>{item?.title ?? `Item #${itemId}`}</strong>
            {session && (
              <span className="tier-pill">{formatTierLabel(session.tier)}</span>
            )}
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
          {item && (
            <>
              <button
                type="button"
                className={`btn btn--ghost btn--icon ${item.user_state.watched ? 'is-active' : ''}`}
                title={item.user_state.watched ? 'Watched' : 'Mark watched'}
                aria-label="Toggle watched"
                onClick={handleToggleWatched}
              >
                <Icon name="check" size={18} />
              </button>
              <button
                type="button"
                className={`btn btn--ghost btn--icon ${item.user_state.favorite ? 'is-active' : ''}`}
                title={item.user_state.favorite ? 'Favorited' : 'Favorite'}
                aria-label="Toggle favorite"
                onClick={handleToggleFavorite}
              >
                <Icon name={item.user_state.favorite ? 'heartFilled' : 'heart'} size={18} />
              </button>
            </>
          )}
        </div>
      </header>

      <div className="player-viewport">
        <video
          ref={videoRef}
          className="player-video"
          playsInline
          onClick={togglePlayPause}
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
            onClick={() => seekToMs(activeMarker.end_ms)}
          >
            <Icon name="skipForward" size={16} />
            <span>
              Skip {activeMarker.title || (activeMarker.kind === 'credits' ? 'Credits' : 'Intro')}
            </span>
          </button>
        )}

        {upNextVisible && nextEpisode && (
          <aside className="up-next-card" aria-label="Up Next">
            <div className="up-next-card__kicker">
              Up Next · Playing in {upNextCountdown}s
            </div>
            <div className="up-next-card__title">
              {formatEpisodeCode(nextEpisode.group_num, nextEpisode.item_num) ? (
                <span className="up-next-card__code">
                  {formatEpisodeCode(nextEpisode.group_num, nextEpisode.item_num)}
                </span>
              ) : null}
              <strong>{nextEpisode.title}</strong>
            </div>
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
          </aside>
        )}
      </div>

      <footer className="player-controls">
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
                    <span className="scrub-preview__chapter">
                      {scrubPreview.chapterTitle}
                    </span>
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
          <span className="player-time">{formatTimestampMs(durationMs || session?.duration_ms)}</span>
        </div>

        <div className="player-bar">
          <div className="player-bar__group">
            <button
              type="button"
              className="btn btn--primary btn--icon"
              aria-label={paused ? 'Play' : 'Pause'}
              onClick={togglePlayPause}
            >
              <Icon name={paused ? 'play' : 'pause'} size={18} />
            </button>

            <button
              type="button"
              className="btn btn--ghost"
              onClick={() => seekByMs(-10_000)}
            >
              -10s
            </button>
            <button
              type="button"
              className="btn btn--ghost"
              onClick={() => seekByMs(10_000)}
            >
              +10s
            </button>

            <button
              type="button"
              className="btn btn--ghost btn--icon"
              aria-label={muted ? 'Unmute' : 'Mute'}
              onClick={() => {
                if (!videoRef.current) return;
                videoRef.current.muted = !videoRef.current.muted;
                setMuted(videoRef.current.muted);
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
              onChange={(e) => {
                const next = Number(e.target.value);
                setVolume(next);
                if (videoRef.current) {
                  videoRef.current.volume = next;
                  videoRef.current.muted = next === 0;
                  setMuted(next === 0);
                }
              }}
            />
          </div>

          <div className="player-bar__group">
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
            )}

            <label className="track-picker">
              <select
                aria-label="Playback speed"
                value={playbackRate}
                onChange={(e) => {
                  const nextRate = Number(e.target.value);
                  setPlaybackRate(nextRate);
                  if (videoRef.current) {
                    videoRef.current.playbackRate = nextRate;
                  }
                }}
              >
                {PLAYBACK_SPEED_OPTIONS.map((rate) => (
                  <option key={rate} value={rate}>
                    {formatPlaybackSpeedLabel(rate)}
                  </option>
                ))}
              </select>
            </label>

            {pipSupported && (
              <button
                type="button"
                className={`btn btn--ghost btn--icon ${isPip ? 'is-active' : ''}`}
                aria-label={isPip ? 'Exit picture-in-picture' : 'Picture-in-picture'}
                title="Picture-in-Picture"
                onClick={togglePip}
              >
                <Icon name="pip" size={18} />
              </button>
            )}

            <button
              type="button"
              className="btn btn--ghost btn--icon"
              aria-label="Toggle fullscreen"
              onClick={toggleFullscreen}
            >
              <Icon name="fullscreen" size={18} />
            </button>
          </div>
        </div>
      </footer>
    </div>
  );
}
