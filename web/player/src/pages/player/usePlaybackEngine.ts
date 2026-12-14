import { useEffect, useRef, useSyncExternalStore, type RefObject } from 'react';
import { api } from '../../lib/api.ts';
import { msToSeconds } from '../../lib/format.ts';
import {
  NativeMediaFramePlayer,
  detectNativeMseEngine,
} from '../../lib/mediaframe/msePlayer.ts';
import type { UserPlaybackPrefs } from '../../lib/preferences.ts';
import { PlayerController, type PlayerState } from './playerStore.ts';
import { isHlsStream } from './types.ts';

export interface UsePlaybackEngineOptions {
  itemId: number;
  assetId?: number;
  restart: boolean;
  prefs: UserPlaybackPrefs;
  videoRef: RefObject<HTMLVideoElement | null>;
  pipSupported: boolean;
  flushDebouncedPrefs: () => void;
  onStateChanged: () => void;
  onAssetReset: () => void;
}

export interface UsePlaybackEngineResult {
  readonly controller: PlayerController;
  readonly state: PlayerState;
}

export function usePlaybackEngine({
  itemId,
  assetId,
  restart,
  prefs,
  videoRef,
  pipSupported,
  flushDebouncedPrefs,
  onStateChanged,
  onAssetReset,
}: UsePlaybackEngineOptions): UsePlaybackEngineResult {
  const controllerRef = useRef<PlayerController | null>(null);
  if (!controllerRef.current) {
    controllerRef.current = new PlayerController({ prefs });
  }
  const controller = controllerRef.current;

  const flushDebouncedPrefsRef = useRef(flushDebouncedPrefs);
  flushDebouncedPrefsRef.current = flushDebouncedPrefs;

  controller.setPrefs(prefs);
  controller.setCallbacks({
    onStateChanged,
    onAssetReset,
    getSupportsNativeHls: () =>
      Boolean(videoRef.current?.canPlayType('application/vnd.apple.mpegurl')),
    isVideoPlaying: () => {
      const video = videoRef.current;
      return Boolean(video && !video.paused);
    },
  });

  const state = useSyncExternalStore(controller.subscribe, controller.getSnapshot);

  // Fetch canonical rendition ladder once, wire tab-unload keepalive flush,
  // and cleanly dispose the controller on unmount.
  useEffect(() => {
    controller.loadCapabilities();
    window.addEventListener('pagehide', controller.flushProgressOnUnload);
    window.addEventListener('beforeunload', controller.flushProgressOnUnload);
    return () => {
      window.removeEventListener('pagehide', controller.flushProgressOnUnload);
      window.removeEventListener('beforeunload', controller.flushProgressOnUnload);
      flushDebouncedPrefsRef.current();
      controller.dispose();
    };
  }, [controller]);

  // Bootstrap item metadata and 1-RTT playback session whenever target changes.
  useEffect(() => {
    controller.loadMedia({ itemId, assetId, restart });
  }, [controller, itemId, assetId, restart]);

  // Attach Direct Play, native mediaframe.v1 MSE/ManagedMediaSource, or native Safari HLS to <video>.
  const { session, sessionAttachedEpoch } = state;
  useEffect(() => {
    const video = videoRef.current;
    if (!video || !session || sessionAttachedEpoch !== controller.getSnapshot().sessionEpoch) {
      return;
    }

    const attachEpoch = sessionAttachedEpoch;
    let nativePlayer: NativeMediaFramePlayer | null = null;
    const startSec = msToSeconds(session.position_ms);

    // Restore persisted audio/rate preferences on element attach.
    const snap = controller.getSnapshot();
    video.volume = snap.volume;
    video.muted = snap.muted;
    video.playbackRate = snap.playbackRate;

    let resolvedUrl: string;
    try {
      resolvedUrl = api.resolveMediaUrl(session.stream_url);
    } catch (err) {
      controller.setError(err instanceof Error ? err.message : 'Untrusted stream URL.');
      return;
    }

    let frame: number | undefined;
    const confirm = () => controller.confirmPresentation(attachEpoch);
    const onPlaying = () => {
      if (!video.videoWidth || typeof video.requestVideoFrameCallback !== 'function') {
        confirm();
      } else {
        frame = video.requestVideoFrameCallback(confirm);
      }
    };
    video.addEventListener('playing', onPlaying, { once: true });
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
      controller.handleNativeVideoLoadedMetadata(attachEpoch, video.duration, video.videoHeight);
      const current = controller.getSnapshot();
      video.volume = current.volume;
      video.muted = current.muted;
      video.playbackRate = current.playbackRate;
    };

    const attachNativeVideoOrSafariHls = () => {
      nativeOwnsInitialSeek = false;
      if (useHls && !video.canPlayType('application/vnd.apple.mpegurl')) {
        controller.setError(
          'This browser does not support native MSE/ManagedMediaSource or HLS playback.',
        );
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
      const initialAudioTrackIdx = controller.consumePendingInitialAudioTrackIdx(attachEpoch);
      nativePlayer = new NativeMediaFramePlayer(
        {
          video,
          manifest: session.native_stream,
          resolveUrl: (raw) => api.resolveMediaUrl(raw),
          startSec,
          parallelDownloads: prefs.parallel_downloads,
          initialAudioTrackIdx,
          onReady: () => {
            controller.handleAttachReady(attachEpoch, nativePlayer?.getVideoVariants());
            void video.play().catch(() => undefined);
          },
          onVideoVariantChanged: (variant, index) => {
            controller.handleVideoVariantChanged(attachEpoch, variant, index);
          },
          onFallback: (reason, detail) => {
            if (nativePlayer) {
              controller.unregisterNativePlayer(nativePlayer);
            }
            nativePlayer = null;
            const outcome = controller.handleNativeFallback(
              attachEpoch,
              reason,
              detail,
              video.canPlayType('application/vnd.apple.mpegurl') !== '',
            );
            if (outcome === 'safari_hls') {
              attachNativeVideoOrSafariHls();
            }
          },
          onError: (msg, detail) => {
            if (nativePlayer) {
              controller.unregisterNativePlayer(nativePlayer);
            }
            nativePlayer = null;
            controller.handleNativeError(attachEpoch, msg, detail);
          },
        },
        nativeEngine,
      );
      controller.registerNativePlayer(attachEpoch, nativePlayer);
      nativePlayer.attach();
    } else {
      attachNativeVideoOrSafariHls();
    }

    return () => {
      video.removeEventListener('playing', onPlaying);
      if (frame !== undefined) video.cancelVideoFrameCallback(frame);
      video.removeEventListener('loadedmetadata', onLoadedMetadata);
      if (nativePlayer) {
        controller.unregisterNativePlayer(nativePlayer);
        nativePlayer.destroy();
        nativePlayer = null;
      }
      video.pause();
      video.removeAttribute('src');
      video.load();
    };
  }, [controller, videoRef, session, sessionAttachedEpoch]);

  // Keep HTMLVideoElement playbackRate synced with selected playback speed.
  useEffect(() => {
    const video = videoRef.current;
    if (video) {
      video.playbackRate = state.playbackRate;
    }
  }, [state.playbackRate, state.session, videoRef]);

  // Track Picture-in-Picture state transitions.
  useEffect(() => {
    const video = videoRef.current;
    if (!video || !pipSupported) return;
    const onEnterPip = () => controller.setPip(true);
    const onLeavePip = () => controller.setPip(false);
    video.addEventListener('enterpictureinpicture', onEnterPip);
    video.addEventListener('leavepictureinpicture', onLeavePip);
    return () => {
      video.removeEventListener('enterpictureinpicture', onEnterPip);
      video.removeEventListener('leavepictureinpicture', onLeavePip);
    };
  }, [pipSupported, videoRef, controller]);

  return { controller, state };
}
