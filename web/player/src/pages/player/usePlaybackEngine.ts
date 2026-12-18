import { useEffect, useRef, type RefObject } from 'react';
import { useQueryCache } from '@goby/shared/queryCache';
import type { ItemDetail } from '../../lib/api.ts';
import type { DetailPlaybackSelection } from '../../lib/detailPlaybackSelection.ts';
import type { UserPlaybackPrefs } from '../../lib/preferences.ts';
import { PlayerController } from './playerStore.ts';

export interface CachedItemDetailContainer {
  readonly item: ItemDetail;
}

/**
 * Extracts an `ItemDetail` from the `['item', itemId]` QueryCache entry, which
 * `DetailPage` stores as a `DetailBundle` (`{ item, seasons, ... }`) while
 * other callers may store a raw `ItemDetail`.
 */
export function extractCachedItemDetail(
  cached: ItemDetail | CachedItemDetailContainer | null | undefined,
): ItemDetail | null {
  if (!cached || typeof cached !== 'object') {
    return null;
  }
  if ('item' in cached && cached.item && typeof cached.item === 'object') {
    return cached.item;
  }
  if ('id' in cached && typeof cached.id === 'number') {
    return cached;
  }
  return null;
}

export interface UsePlaybackEngineOptions {
  itemId: number;
  assetId?: number;
  versionId?: number;
  initialPlayback?: DetailPlaybackSelection;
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
}

export function usePlaybackEngine({
  itemId,
  assetId,
  versionId,
  initialPlayback,
  restart,
  prefs,
  videoRef,
  pipSupported,
  flushDebouncedPrefs,
  onStateChanged,
  onAssetReset,
}: UsePlaybackEngineOptions): UsePlaybackEngineResult {
  const queryCache = useQueryCache();
  const controllerRef = useRef<PlayerController | null>(null);
  if (!controllerRef.current) {
    controllerRef.current = new PlayerController({ prefs });
  }
  const controller = controllerRef.current;

  const flushDebouncedPrefsRef = useRef(flushDebouncedPrefs);
  flushDebouncedPrefsRef.current = flushDebouncedPrefs;

  controller.setPrefs(prefs);
  controller.setCallbacks({ onStateChanged, onAssetReset });

  // Mount/unmount the <video> element directly on the controller so adapter
  // lifecycle runs without a React render round-trip.
  useEffect(() => {
    controller.mountVideo(videoRef.current, { pipSupported });
    return () => {
      controller.mountVideo(null);
    };
  }, [controller, videoRef, pipSupported]);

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
    const cachedItem = extractCachedItemDetail(
      queryCache.getQueryData<ItemDetail | CachedItemDetailContainer>(['item', itemId]),
    );
    controller.loadMedia({
      itemId,
      assetId,
      versionId,
      initialPlayback,
      seriesId: cachedItem?.series_id,
      restart,
    });
  }, [controller, queryCache, itemId, assetId, versionId, initialPlayback, restart]);

  return { controller };
}
