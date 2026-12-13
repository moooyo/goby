import { useEffect, useRef } from 'react';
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
  readonly paused: boolean;
  readonly positionMs: number;
  readonly durationMs: number;
  readonly playbackRate: number;
  readonly nextEpisode: ItemSummary | null;
  readonly hasOnPlayItem: boolean;
  readonly onPlay: () => void;
  readonly onPause: () => void;
  readonly onSeekByMs: (deltaMs: number) => void;
  readonly onSeekToMs: (targetMs: number) => void;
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
  paused,
  positionMs,
  durationMs,
  playbackRate,
  nextEpisode,
  hasOnPlayItem,
  onPlay,
  onPause,
  onSeekByMs,
  onSeekToMs,
  onNextEpisode,
}: UseMediaSessionOptions): void {
  const callbacksRef = useRef({
    onPlay,
    onPause,
    onSeekByMs,
    onSeekToMs,
    onNextEpisode,
  });
  callbacksRef.current = {
    onPlay,
    onPause,
    onSeekByMs,
    onSeekToMs,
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

  // Sync playing / paused state.
  useEffect(() => {
    const ms = getNavigatorMediaSession();
    if (!ms) return;
    ms.playbackState = paused ? 'paused' : 'playing';
  }, [paused]);

  // Sync position bar state.
  useEffect(() => {
    const ms = getNavigatorMediaSession();
    if (!ms) return;
    syncMediaSessionPosition(ms, durationMs, positionMs, playbackRate);
  }, [durationMs, positionMs, playbackRate]);

  // Register action handlers & clean up on unmount.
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
    setSafe('nexttrack', canNext ? () => callbacksRef.current.onNextEpisode() : null);

    return () => {
      setSafe('play', null);
      setSafe('pause', null);
      setSafe('seekbackward', null);
      setSafe('seekforward', null);
      setSafe('seekto', null);
      setSafe('nexttrack', null);
      ms.playbackState = 'none';
      ms.metadata = null;
    };
  }, [canNext]);
}
