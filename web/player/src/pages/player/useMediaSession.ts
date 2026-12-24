import { useEffect, useRef, type RefObject } from 'react';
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
  readonly getLatestPositionMs: () => number;
  readonly paused: boolean;
  readonly durationMs: number;
  readonly prerollMs: number;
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
function setSafeMediaSessionAction(
  ms: MediaSessionLike,
  action: string,
  handler: ((details?: { seekOffset?: number; seekTime?: number }) => void) | null,
): void {
  if (typeof ms.setActionHandler !== 'function') return;
  try {
    ms.setActionHandler(action, handler);
  } catch {
    // Ignore unsupported MediaSessionAction names on older browsers.
  }
}

export function useMediaSession({
  itemId,
  item,
  artworkUrl,
  videoRef,
  getLatestPositionMs,
  paused,
  durationMs,
  prerollMs,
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
    syncMediaSessionPosition(ms, durationMs, getLatestPositionMs(), playbackRate);
  }, [itemId, paused, durationMs, playbackRate, getLatestPositionMs]);

  useEffect(() => {
    const video = videoRef.current;
    const ms = getNavigatorMediaSession();
    if (!video || !ms) return;

    const syncFromVideo = () => {
      const posMs = Number.isFinite(video.currentTime)
        ? Math.max(0, Math.round(video.currentTime * 1000) - prerollMs)
        : getLatestPositionMs();
      const durMs = durationMs || Math.max(0, Math.round(video.duration * 1000) - prerollMs);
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
  }, [videoRef, getLatestPositionMs, durationMs, prerollMs, playbackRate]);

  // Register core action handlers once and clear MediaSession state only on unmount.
  useEffect(() => {
    const ms = getNavigatorMediaSession();
    if (!ms) return;

    setSafeMediaSessionAction(ms, 'play', () => callbacksRef.current.onPlay());
    setSafeMediaSessionAction(ms, 'pause', () => callbacksRef.current.onPause());
    setSafeMediaSessionAction(ms, 'seekbackward', (details) => {
      const sec = details?.seekOffset && details.seekOffset > 0 ? details.seekOffset : 10;
      callbacksRef.current.onSeekByMs(-Math.round(sec * 1000));
    });
    setSafeMediaSessionAction(ms, 'seekforward', (details) => {
      const sec = details?.seekOffset && details.seekOffset > 0 ? details.seekOffset : 10;
      callbacksRef.current.onSeekByMs(Math.round(sec * 1000));
    });
    setSafeMediaSessionAction(ms, 'seekto', (details) => {
      if (details && typeof details.seekTime === 'number' && Number.isFinite(details.seekTime)) {
        callbacksRef.current.onSeekToMs(Math.max(0, Math.round(details.seekTime * 1000)));
      }
    });

    return () => {
      setSafeMediaSessionAction(ms, 'play', null);
      setSafeMediaSessionAction(ms, 'pause', null);
      setSafeMediaSessionAction(ms, 'seekbackward', null);
      setSafeMediaSessionAction(ms, 'seekforward', null);
      setSafeMediaSessionAction(ms, 'seekto', null);
      setSafeMediaSessionAction(ms, 'previoustrack', null);
      setSafeMediaSessionAction(ms, 'nexttrack', null);
      ms.playbackState = 'none';
      ms.metadata = null;
    };
  }, []);

  // Update previous/next episode action handlers without wiping OS metadata or playbackState.
  const canPrev = Boolean(previousEpisode && hasOnPlayItem && onPreviousEpisode);
  const canNext = Boolean(nextEpisode && hasOnPlayItem);
  useEffect(() => {
    const ms = getNavigatorMediaSession();
    if (!ms) return;
    setSafeMediaSessionAction(
      ms,
      'previoustrack',
      canPrev ? () => callbacksRef.current.onPreviousEpisode?.() : null,
    );
    setSafeMediaSessionAction(
      ms,
      'nexttrack',
      canNext ? () => callbacksRef.current.onNextEpisode() : null,
    );
  }, [canPrev, canNext]);
}
