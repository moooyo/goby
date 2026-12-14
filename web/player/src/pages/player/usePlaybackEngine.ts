import {
  useCallback,
  useEffect,
  useRef,
  useState,
  type Dispatch,
  type MutableRefObject,
  type RefObject,
  type SetStateAction,
} from 'react';
import {
  api,
  type ItemDetail,
  type ItemSummary,
  type PlaybackSessionResponse,
  type RenditionInfo,
} from '../../lib/api.ts';
import { buildClientCapability } from '../../lib/capabilities.ts';
import { BifThumbnailCache, parseBif } from '../../lib/bif.ts';
import { ScrubCommitTracker } from '../../lib/playbackTuning.ts';
import {
  NativeMediaFramePlayer,
  detectNativeMseEngine,
} from '../../lib/mediaframe/msePlayer.ts';
import { msToSeconds, secondsToMs } from '../../lib/format.ts';
import {
  DEFAULT_RENDITION_LADDER,
  resolveSubtitleSwitchAction,
  type HlsLevelSummary,
  type QualityCap,
} from '../../lib/quality.ts';
import { resolveNextEpisode, resolvePreviousEpisode } from '../../lib/upNext.ts';
import { matchPreferredTrackIndex, type UserPlaybackPrefs } from '../../lib/preferences.ts';
import {
  loadRememberedTrackChoice,
  matchRememberedAudioTrack,
  matchRememberedSubtitleTrack,
} from '../../lib/trackMemory.ts';
import {
  resolveInitialSubtitlePreference,
  resolveNativeFallbackAction,
  resolveRequestedSubIdx,
  shouldRefreshExpiredPlaybackSession,
} from '../../lib/playbackHelpers.ts';
import { detectSubtitleCapabilities } from '../../lib/subtitles/subtitleCapabilities.ts';
import { HEARTBEAT_INTERVAL_MS, isHlsStream } from './types.ts';

export interface UsePlaybackEngineOptions {
  itemId: number;
  assetId?: number;
  restart: boolean;
  prefs: UserPlaybackPrefs;
  videoRef: RefObject<HTMLVideoElement | null>;
  qualityCap: QualityCap | null;
  volumeRef: MutableRefObject<number>;
  mutedRef: MutableRefObject<boolean>;
  playbackRate: number;
  playbackRateRef: MutableRefObject<number>;
  pipSupported: boolean;
  selectedAudioIdx: number | undefined;
  setSelectedAudioIdx: Dispatch<SetStateAction<number | undefined>>;
  negotiatedAudioIdx: number | undefined;
  setNegotiatedAudioIdx: Dispatch<SetStateAction<number | undefined>>;
  selectedSubIdx: number;
  setSelectedSubIdx: Dispatch<SetStateAction<number>>;
  subPreferenceTouchedRef: MutableRefObject<boolean>;
  userAudioTouchedRef: MutableRefObject<boolean>;
  userSubTouchedRef: MutableRefObject<boolean>;
  renegotiateNonce: number;
  setRenegotiateNonce: Dispatch<SetStateAction<number>>;
  onPositionMs: (ms: number) => void;
  setDurationMs: Dispatch<SetStateAction<number>>;
  setEnded: Dispatch<SetStateAction<boolean>>;
  setIsPip: Dispatch<SetStateAction<boolean>>;
  flushDebouncedPrefs: () => void;
  onStateChanged: () => void;
  onAssetReset: () => void;
}

export function usePlaybackEngine({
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
  onPositionMs,
  setDurationMs,
  setEnded,
  setIsPip,
  flushDebouncedPrefs,
  onStateChanged,
  onAssetReset,
}: UsePlaybackEngineOptions) {
  const [item, setItem] = useState<ItemDetail | null>(null);
  const [session, setSession] = useState<PlaybackSessionResponse | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');
  const [previousEpisode, setPreviousEpisode] = useState<ItemSummary | null>(null);
  const [nextEpisode, setNextEpisode] = useState<ItemSummary | null>(null);
  const [seriesEpisodes, setSeriesEpisodes] = useState<ItemSummary[]>([]);
  const [renditionLadder, setRenditionLadder] = useState<readonly RenditionInfo[]>(
    DEFAULT_RENDITION_LADDER,
  );
  const [hlsLevels, setHlsLevels] = useState<HlsLevelSummary[]>([]);
  const [activeHlsLevelIdx, setActiveHlsLevelIdx] = useState<number>(-1);
  const [videoHeightPx, setVideoHeightPx] = useState<number>(0);
  const [bifReadyNonce, setBifReadyNonce] = useState(0);
  const currentAssetKey = `${itemId}:${assetId ?? 0}`;
  const mediaTargetKey = `${itemId}:${assetId ?? 0}:${restart ? '1' : '0'}`;
  const [forceTranscodeKey, setForceTranscodeKey] = useState<string>('');
  const forceTranscode = forceTranscodeKey === currentAssetKey;

  const sessionMediaKeyRef = useRef<string>(mediaTargetKey);
  const prefTracksAppliedRef = useRef<boolean>(false);
  const seriesMemoryAppliedRef = useRef<boolean>(false);
  const itemSeriesIdRef = useRef<number | undefined>(undefined);
  const initialAudioTrackIdxRef = useRef<number | undefined>(undefined);
  const nativePlayerRef = useRef<NativeMediaFramePlayer | null>(null);
  const scrubTrackerRef = useRef<ScrubCommitTracker>(new ScrubCommitTracker());
  const bifCacheRef = useRef<BifThumbnailCache | null>(null);
  const bifFetchKeyRef = useRef<string>('');
  const bifAbortRef = useRef<AbortController | null>(null);
  const bifPrefetchTimerRef = useRef<number | null>(null);
  const latestPosMsRef = useRef(0);
  const latestDurMsRef = useRef(0);
  const resumeTargetMsRef = useRef<number | undefined>(restart ? 0 : undefined);
  const activeSessionRef = useRef<PlaybackSessionResponse | null>(null);
  const ticketRefreshedSessionIdRef = useRef<number | null>(null);
  const stoppedRef = useRef(false);
  const unloadFlushedRef = useRef(false);
  const onAssetResetRef = useRef(onAssetReset);
  onAssetResetRef.current = onAssetReset;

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
    itemSeriesIdRef.current = undefined;
    setItem(null);
    setPreviousEpisode(null);
    setNextEpisode(null);
    setSeriesEpisodes([]);
    setEnded(false);
    api
      .getItem(itemId, controller.signal)
      .then((detail) => {
        itemSeriesIdRef.current = detail.series_id;
        setItem(detail);
      })
      .catch(() => undefined);
    return () => controller.abort();
  }, [itemId, setEnded]);

  // Resolve the next episode in the season/series when watching a TV episode.
  useEffect(() => {
    if (!item || item.kind !== 'episode' || !item.series_id) {
      setPreviousEpisode(null);
      setNextEpisode(null);
      setSeriesEpisodes([]);
      return;
    }
    const controller = new AbortController();
    api
      .getSeriesEpisodes(item.series_id, undefined, controller.signal)
      .then((resp) => {
        if (!controller.signal.aborted) {
          const eps = resp.items ?? [];
          setSeriesEpisodes(eps);
          setPreviousEpisode(resolvePreviousEpisode(item, eps));
          setNextEpisode(resolveNextEpisode(item, eps));
        }
      })
      .catch(() => undefined);
    return () => controller.abort();
  }, [item]);

  // 1-RTT playback session bootstrap via POST /api/v1/playback/sessions.
  useEffect(() => {
    const controller = new AbortController();
    const isMediaChange = sessionMediaKeyRef.current !== mediaTargetKey;
    if (isMediaChange) {
      sendStopOnce();
      sessionMediaKeyRef.current = mediaTargetKey;
      prefTracksAppliedRef.current = false;
      seriesMemoryAppliedRef.current = false;
      subPreferenceTouchedRef.current = false;
      userAudioTouchedRef.current = false;
      userSubTouchedRef.current = false;
      resumeTargetMsRef.current = restart ? 0 : undefined;
      initialAudioTrackIdxRef.current = undefined;
      latestPosMsRef.current = 0;
      latestDurMsRef.current = 0;
      activeSessionRef.current = null;
      setSession(null);
      onPositionMs(0);
      setDurationMs(0);
      setHlsLevels([]);
      setActiveHlsLevelIdx(-1);
      setVideoHeightPx(0);
    }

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

    const effectiveSelectedSubIdx = isMediaChange ? -1 : selectedSubIdx;
    const effectiveNegotiatedAudioIdx = isMediaChange ? undefined : negotiatedAudioIdx;
    const preferredSubIdx = resolveRequestedSubIdx({
      selectedSubIdx: effectiveSelectedSubIdx,
      subPreferenceTouched: subPreferenceTouchedRef.current,
      preferredSubLang: prefs.preferred_sub_lang,
    });

    api
      .startPlaybackSession(
        {
          item_id: itemId,
          asset_id: assetId,
          preferred_audio_idx: effectiveNegotiatedAudioIdx,
          preferred_sub_idx: preferredSubIdx,
          start_position_ms: resumeTargetMsRef.current,
          force_transcode: forceTranscode || undefined,
          client: capability,
        },
        controller.signal,
      )
      .then((resp) => {
        if (controller.signal.aborted) return;
        activeSessionRef.current = resp;
        let preferredHotAudioIdx: number | undefined;
        let prefAudioNeedsRenegotiation = false;
        let resolvedInitialAudioIdx =
          (isMediaChange || selectedAudioIdx === undefined) && resp.selected_audio_idx >= 0
            ? resp.selected_audio_idx
            : undefined;

        if (!prefTracksAppliedRef.current) {
          prefTracksAppliedRef.current = true;
          const knownSeriesId = itemSeriesIdRef.current;
          if (knownSeriesId) {
            seriesMemoryAppliedRef.current = true;
          }
          const remembered = loadRememberedTrackChoice(itemId, knownSeriesId);
          const prefAudio =
            matchRememberedAudioTrack(resp.audio_tracks, remembered?.audio) ??
            matchPreferredTrackIndex(resp.audio_tracks, prefs.preferred_audio_lang);
          if (prefAudio !== undefined && prefAudio !== resp.selected_audio_idx) {
            resolvedInitialAudioIdx = prefAudio;
            // If the preferred audio track is already exposed as a hot-switchable
            // MSE track in native_stream, start directly on it instead of paying a
            // second POST /api/v1/playback/sessions renegotiation RTT.
            const mseEngine = detectNativeMseEngine(resp.native_stream);
            const hotAudio = mseEngine
              ? resp.native_stream?.audio_tracks?.find(
                  (a) =>
                    a.index === prefAudio &&
                    mseEngine.ctor.isTypeSupported(`audio/mp4; codecs="${a.codec}"`),
                )
              : undefined;
            if (hotAudio) {
              preferredHotAudioIdx = prefAudio;
            } else {
              prefAudioNeedsRenegotiation = true;
            }
          }
          if (!subPreferenceTouchedRef.current) {
            const subCaps = detectSubtitleCapabilities();
            const rememberedSub = matchRememberedSubtitleTrack(
              resp.subtitle_tracks,
              remembered?.subtitle,
            );
            if (rememberedSub !== undefined) {
              subPreferenceTouchedRef.current = true;
              if (rememberedSub !== effectiveSelectedSubIdx) {
                setSelectedSubIdx(rememberedSub);
              }
              const switchDecision = resolveSubtitleSwitchAction({
                nextIdx: rememberedSub,
                session: resp,
                clientAssEnabled: subCaps.ass,
                clientPgsEnabled: subCaps.pgs,
                clientVobSubEnabled: subCaps.vobsub,
              });
              if (switchDecision.mode === 'renegotiate') {
                resumeTargetMsRef.current = resp.position_ms;
                if (!prefAudioNeedsRenegotiation) {
                  setRenegotiateNonce((n) => n + 1);
                }
              }
            } else {
              const subDecision = resolveInitialSubtitlePreference({
                session: resp,
                preferredSubLang: prefs.preferred_sub_lang,
                currentSelectedSubIdx: effectiveSelectedSubIdx,
                clientAssEnabled: subCaps.ass,
                clientPgsEnabled: subCaps.pgs,
                clientVobSubEnabled: subCaps.vobsub,
              });
              if (subDecision.markTouched) {
                subPreferenceTouchedRef.current = true;
              }
              if (subDecision.nextSubIdx !== effectiveSelectedSubIdx) {
                setSelectedSubIdx(subDecision.nextSubIdx);
              }
              if (subDecision.shouldRenegotiate) {
                resumeTargetMsRef.current = resp.position_ms;
                if (!prefAudioNeedsRenegotiation) {
                  setRenegotiateNonce((n) => n + 1);
                }
              }
            }
          }
        } else if (
          !subPreferenceTouchedRef.current &&
          resp.selected_sub_idx >= 0 &&
          effectiveSelectedSubIdx < 0
        ) {
          setSelectedSubIdx(resp.selected_sub_idx);
        }

        initialAudioTrackIdxRef.current = preferredHotAudioIdx;
        setSession(resp);
        onPositionMs(resp.position_ms);
        setDurationMs(resp.duration_ms);
        latestPosMsRef.current = resp.position_ms;
        latestDurMsRef.current = resp.duration_ms;
        if (resolvedInitialAudioIdx !== undefined) {
          setSelectedAudioIdx(resolvedInitialAudioIdx);
        }
        if (prefAudioNeedsRenegotiation && resolvedInitialAudioIdx !== undefined) {
          resumeTargetMsRef.current = resp.position_ms;
          setNegotiatedAudioIdx(resolvedInitialAudioIdx);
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
    // Only re-negotiate when itemId, assetId, restart, negotiated audio track, quality cap, forceTranscode fallback, or explicit renegotiation changes.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [itemId, assetId, restart, negotiatedAudioIdx, qualityCap, forceTranscode, renegotiateNonce]);

  // Apply series-level track memory if item detail (carrying series_id) resolves after playback bootstrap.
  useEffect(() => {
    const seriesId = item?.series_id;
    if (!seriesId || !session || session.item_id !== itemId || seriesMemoryAppliedRef.current) {
      return;
    }
    seriesMemoryAppliedRef.current = true;
    const remembered = loadRememberedTrackChoice(itemId, seriesId);
    if (!remembered) return;

    let audioRenegotiated = false;
    if (!userAudioTouchedRef.current && remembered.audio) {
      const memAudio = matchRememberedAudioTrack(session.audio_tracks, remembered.audio);
      const currentAudio = selectedAudioIdx ?? session.selected_audio_idx;
      if (memAudio !== undefined && memAudio !== currentAudio) {
        setSelectedAudioIdx(memAudio);
        if (!nativePlayerRef.current?.selectAudioTrack(memAudio)) {
          audioRenegotiated = true;
          resumeTargetMsRef.current = latestPosMsRef.current;
          setNegotiatedAudioIdx(memAudio);
        }
      }
    }

    if (!userSubTouchedRef.current && remembered.subtitle) {
      const memSub = matchRememberedSubtitleTrack(session.subtitle_tracks, remembered.subtitle);
      if (memSub !== undefined && memSub !== selectedSubIdx) {
        subPreferenceTouchedRef.current = true;
        setSelectedSubIdx(memSub);
        const subCaps = detectSubtitleCapabilities();
        const switchDecision = resolveSubtitleSwitchAction({
          nextIdx: memSub,
          session,
          clientAssEnabled: subCaps.ass,
          clientPgsEnabled: subCaps.pgs,
          clientVobSubEnabled: subCaps.vobsub,
        });
        if (switchDecision.mode === 'renegotiate' && !audioRenegotiated) {
          resumeTargetMsRef.current = latestPosMsRef.current;
          setRenegotiateNonce((n) => n + 1);
        }
      }
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [item?.series_id, session, itemId]);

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

  // Ensure stop is reported, pending prefs flushed, and BIF blob URLs revoked on unmount.
  useEffect(() => {
    return () => {
      flushDebouncedPrefs();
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
      onAssetResetRef.current();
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

  const scheduleBifPrefetch = useCallback(() => {
    if (!session || bifFetchKeyRef.current !== '') return;
    if (bifPrefetchTimerRef.current !== null) return;
    bifPrefetchTimerRef.current = window.setTimeout(() => {
      bifPrefetchTimerRef.current = null;
      ensureBifLoaded();
    }, 250);
  }, [session, ensureBifLoaded]);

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
    let nativeOwnsInitialSeek = false;

    const onLoadedMetadata = () => {
      // NativeMediaFramePlayer owns initial seeking in handleSourceOpen(); setting
      // video.currentTime a second time here can restart MSE pipelines on non-zero PTS.
      if (
        !nativeOwnsInitialSeek &&
        startSec > 0 &&
        Number.isFinite(video.duration) &&
        startSec < video.duration - 1
      ) {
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
      nativeOwnsInitialSeek = false;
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
      nativeOwnsInitialSeek = true;
      video.addEventListener('loadedmetadata', onLoadedMetadata, { once: true });
      const initialAudioTrackIdx = initialAudioTrackIdxRef.current;
      initialAudioTrackIdxRef.current = undefined;
      nativePlayer = new NativeMediaFramePlayer(
        {
          video,
          manifest: session.native_stream,
          resolveUrl: (raw) => api.resolveMediaUrl(raw),
          startSec,
          initialAudioTrackIdx,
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
          onFallback: (reason, detail) => {
            if (nativePlayerRef.current === nativePlayer) {
              nativePlayerRef.current = null;
            }
            nativePlayer = null;
            if (
              shouldRefreshExpiredPlaybackSession({
                httpStatus: detail?.httpStatus,
                expiresAtUnixMs: session.expires_at_unix_ms,
                alreadyRefreshed: ticketRefreshedSessionIdRef.current === session.session_id,
              })
            ) {
              ticketRefreshedSessionIdRef.current = session.session_id;
              resumeTargetMsRef.current =
                latestPosMsRef.current > 0 ? latestPosMsRef.current : session.position_ms;
              setRenegotiateNonce((n) => n + 1);
              return;
            }
            // Unindexable Tier 1/2 assets (e.g., cue-less MKVs) return HTTP 422 on
            // /remux/.../init.mp4; transparently renegotiate once onto Tier 3 transcode.
            // Only fall back to native HLS when the browser actually supports it;
            // otherwise surface the real failure reason truthfully.
            const action = resolveNativeFallbackAction({
              reason,
              httpStatus: detail?.httpStatus,
              tier: session.tier,
              forceTranscode,
              supportsNativeHls: video.canPlayType('application/vnd.apple.mpegurl') !== '',
            });
            if (action.kind === 'force_transcode') {
              resumeTargetMsRef.current =
                latestPosMsRef.current > 0 ? latestPosMsRef.current : session.position_ms;
              setForceTranscodeKey(currentAssetKey);
              return;
            }
            if (action.kind === 'safari_hls') {
              attachNativeVideoOrSafariHls();
              return;
            }
            setError(action.message);
          },
          onError: (msg, detail) => {
            if (nativePlayerRef.current === nativePlayer) {
              nativePlayerRef.current = null;
            }
            nativePlayer = null;
            if (
              shouldRefreshExpiredPlaybackSession({
                httpStatus: detail?.httpStatus,
                expiresAtUnixMs: session.expires_at_unix_ms,
                alreadyRefreshed: ticketRefreshedSessionIdRef.current === session.session_id,
              })
            ) {
              ticketRefreshedSessionIdRef.current = session.session_id;
              resumeTargetMsRef.current =
                latestPosMsRef.current > 0 ? latestPosMsRef.current : session.position_ms;
              setRenegotiateNonce((n) => n + 1);
              return;
            }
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
  }, [session, videoRef, volumeRef, mutedRef, playbackRateRef, setDurationMs]);

  // Keep HTMLVideoElement playbackRate synced with selected playback speed.
  useEffect(() => {
    const video = videoRef.current;
    if (video) {
      video.playbackRate = playbackRate;
    }
  }, [playbackRate, session, videoRef]);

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
  }, [pipSupported, videoRef, setIsPip]);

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
  }, [session, videoRef]);

  return {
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
  };
}
