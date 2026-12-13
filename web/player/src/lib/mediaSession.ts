// Pure OS Media Session helpers (metadata building + safe position sync) for PlayerPage.

import type { ItemDetail } from './api.ts';
import { formatEpisodeCode } from './format.ts';

export interface MediaSessionArtworkLike {
  readonly src: string;
  readonly sizes?: string;
  readonly type?: string;
}

export interface MediaSessionMetadataFields {
  readonly title: string;
  readonly artist: string;
  readonly album: string;
  readonly artwork: MediaSessionArtworkLike[];
}

export interface MediaSessionPositionStateLike {
  readonly duration: number;
  readonly playbackRate: number;
  readonly position: number;
}

export interface MediaSessionLike {
  metadata: unknown;
  playbackState?: 'none' | 'paused' | 'playing';
  setPositionState?: (state?: MediaSessionPositionStateLike) => void;
  setActionHandler?: (
    action: string,
    handler: ((details?: { seekOffset?: number; seekTime?: number }) => void) | null,
  ) => void;
}

export interface MediaSessionItemInput {
  readonly id: number;
  readonly kind: ItemDetail['kind'];
  readonly title: string;
  readonly release_year?: number;
  readonly group_num?: number;
  readonly item_num?: number;
}

/**
 * Builds OS media center / lock-screen metadata (title, artist, album, artwork)
 * for a movie or TV episode item.
 */
export function buildMediaSessionMetadata(
  item: MediaSessionItemInput | null,
  fallbackItemId: number,
  artworkUrl: string,
): MediaSessionMetadataFields {
  const artwork: MediaSessionArtworkLike[] = artworkUrl ? [{ src: artworkUrl }] : [];
  if (!item) {
    return {
      title: `Item #${fallbackItemId}`,
      artist: 'Goby',
      album: '',
      artwork,
    };
  }

  const epCode =
    item.kind === 'episode'
      ? formatEpisodeCode(item.group_num, item.item_num)
      : '';
  const title = epCode ? `${epCode} · ${item.title}` : item.title;
  const artist = item.release_year ? `Goby · ${item.release_year}` : 'Goby';
  const album =
    item.kind === 'episode' && item.group_num
      ? `Season ${item.group_num}`
      : '';

  return { title, artist, album, artwork };
}

/**
 * Safely updates `navigator.mediaSession.setPositionState` with clamped,
 * spec-valid duration / position / playbackRate values so browsers never throw
 * TypeError / RangeError during live seek or duration transitions.
 */
export function syncMediaSessionPosition(
  mediaSession: MediaSessionLike | null | undefined,
  durationMs: number,
  positionMs: number,
  playbackRate: number,
): boolean {
  if (!mediaSession || typeof mediaSession.setPositionState !== 'function') {
    return false;
  }
  if (!Number.isFinite(durationMs) || durationMs <= 0) {
    return false;
  }
  const duration = durationMs / 1000;
  const rawPos = Number.isFinite(positionMs) && positionMs > 0 ? positionMs / 1000 : 0;
  const position = Math.min(duration, Math.max(0, rawPos));
  const rate =
    Number.isFinite(playbackRate) && playbackRate > 0 ? playbackRate : 1;

  try {
    mediaSession.setPositionState({
      duration,
      playbackRate: rate,
      position,
    });
    return true;
  } catch {
    return false;
  }
}
