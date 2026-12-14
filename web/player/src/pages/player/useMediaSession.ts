import { useEffect, useRef, type MutableRefObject, type RefObject } from 'react';
import type { ItemDetail, ItemSummary } from '../../lib/api.ts';
import {
  buildMediaSessionMetadata,
  syncMediaSessionPosition,
  type MediaSessionLike,
} from '../../lib/mediaSession.ts';

export interface UseMediaSessionOptions {
  readonly itemId: number;
  readonly item: ItemDetail | null;
  readonly artworkUrl: string;
  readonly videoRef: RefObject<HTMLVideoElement | null>;
  readonly latestPosMsRef: MutableRefObject<number>;
  readonly paused: boolean;
  readonly durationMs: number;
  readonly playbackRate: number;
  readonly previousEpisode?: ItemSummary | null;
  readonly nextEpisode: ItemSummary | null;
  readonly hasOnPlayItem: boolean;
  readonly onPlay: () => void;
  readonly onPause: () => void;
  readonly onSeekByMs: (deltaMs: number) => void;
  readonly onSeekToMs: (targetMs: number) => void;
  readonly onPreviousEpisode?: () => void;
  readonly onNextEpisode: () => void;
}

function getNavigatorMediaSession(): MediaSessionLike | null {
  if (typeof navigator === 'undefined') return null;
  const nav = navigator as unknown as { mediaSession?: MediaSessionLike };
  return nav.mediaSession ?? null;
}

/**
 * Integrates Goby's player with OS media controls (macOS Control Center,
 * iOS/Android lock screens, Bluetooth headsets, and keyboard media keys).
 */
export function useMediaSession({
  itemId,
  item,
  artworkUrl,
  videoRef,
  latestPosMsRef,
  paused,
  durationMs,
  playbackRate,
  previousEpisode = null,
  nextEpisode,
  hasOnPlayItem,
  onPlay,
  onPause,
  onSeekByMs,
  onSeekToMs,
  onPreviousEpisode,
  onNextEpisode,
}: UseMediaSessionOptions): void {
  const callbacksRef = useRef({
    onPlay,
    onPause,
    onSeekByMs,
    onSeekToMs,
    onPreviousEpisode,
    onNextEpisode,
  });
  callbacksRef.current = {
    onPlay,
    onPause,
    onSeekByMs,
    onSeekToMs,
    onPreviousEpisode,
    onNextEpisode,
  };

  // Sync metadata (title, episode code, artwork) when item changes.
  useEffect(() => {
    const ms = getNavigatorMediaSession();
    if (!ms) return;
    const fields = buildMediaSessionMetadata(item, itemId, artworkUrl);
    if (typeof MediaMetadata === 'function') {
      try {
        ms.metadata = new MediaMetadata({
          title: fields.title,
          artist: fields.artist,
          album: fields.album,
          artwork: fields.artwork as MediaImage[],
        });
      } catch {
        // Ignore browsers with restricted MediaMetadata constructors.
      }
    }
  }, [itemId, item, artworkUrl]);

  // Sync playing / paused state and position state on playback transitions.
  // OS MediaSession extrapolates position using playbackRate, so syncing on
  // state/seek/rate/duration transitions avoids 4Hz OS IPC on every timeupdate.
  useEffect(() => {
    const ms = getNavigatorMediaSession();
    if (!ms) return;
    ms.playbackState = paused ? 'paused' : 'playing';
    syncMediaSessionPosition(ms, durationMs, latestPosMsRef.current, playbackRate);
  }, [itemId, paused, durationMs, playbackRate, latestPosMsRef]);

  useEffect(() => {
    const video = videoRef.current;
    const ms = getNavigatorMediaSession();
    if (!video || !ms) return;

    const syncFromVideo = () => {
      const posMs = Number.isFinite(video.currentTime)
        ? Math.max(0, Math.round(video.currentTime * 1000))
        : latestPosMsRef.current;
      const durMs =
        Number.isFinite(video.duration) && video.duration > 0
          ? Math.round(video.duration * 1000)
          : durationMs;
      const rate =
        Number.isFinite(video.playbackRate) && video.playbackRate > 0
          ? video.playbackRate
          : playbackRate;
      syncMediaSessionPosition(ms, durMs, posMs, rate);
    };

    video.addEventListener('seeked', syncFromVideo);
    video.addEventListener('play', syncFromVideo);
    video.addEventListener('pause', syncFromVideo);
    video.addEventListener('ratechange', syncFromVideo);
    video.addEventListener('durationchange', syncFromVideo);
    return () => {
      video.removeEventListener('seeked', syncFromVideo);
      video.removeEventListener('play', syncFromVideo);
      video.removeEventListener('pause', syncFromVideo);
      video.removeEventListener('ratechange', syncFromVideo);
      video.removeEventListener('durationchange', syncFromVideo);
    };
  }, [videoRef, latestPosMsRef, durationMs, playbackRate]);

  // Register action handlers & clean up on unmount.
  const canPrev = Boolean(previousEpisode && hasOnPlayItem && onPreviousEpisode);
  const canNext = Boolean(nextEpisode && hasOnPlayItem);
  useEffect(() => {
    const ms = getNavigatorMediaSession();
    if (!ms || typeof ms.setActionHandler !== 'function') return;

    const setSafe = (
      action: string,
      handler: ((details?: { seekOffset?: number; seekTime?: number }) => void) | null,
    ) => {
      try {
        ms.setActionHandler!(action, handler);
      } catch {
        // Ignore unsupported MediaSessionAction names on older browsers.
      }
    };

    setSafe('play', () => callbacksRef.current.onPlay());
    setSafe('pause', () => callbacksRef.current.onPause());
    setSafe('seekbackward', (details) => {
      const sec = details?.seekOffset && details.seekOffset > 0 ? details.seekOffset : 10;
      callbacksRef.current.onSeekByMs(-Math.round(sec * 1000));
    });
    setSafe('seekforward', (details) => {
      const sec = details?.seekOffset && details.seekOffset > 0 ? details.seekOffset : 10;
      callbacksRef.current.onSeekByMs(Math.round(sec * 1000));
    });
    setSafe('seekto', (details) => {
      if (details && typeof details.seekTime === 'number' && Number.isFinite(details.seekTime)) {
        callbacksRef.current.onSeekToMs(Math.max(0, Math.round(details.seekTime * 1000)));
      }
    });
    setSafe(
      'previoustrack',
      canPrev ? () => callbacksRef.current.onPreviousEpisode?.() : null,
    );
    setSafe('nexttrack', canNext ? () => callbacksRef.current.onNextEpisode() : null);

    return () => {
      setSafe('play', null);
      setSafe('pause', null);
      setSafe('seekbackward', null);
      setSafe('seekforward', null);
      setSafe('seekto', null);
      setSafe('previoustrack', null);
      setSafe('nexttrack', null);
      ms.playbackState = 'none';
      ms.metadata = null;
    };
  }, [canPrev, canNext]);
}
