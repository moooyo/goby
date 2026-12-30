import { useEffect, useRef, type RefObject } from 'react';
import { useQueryCache } from '@goby/shared/queryCache';
import type { ItemDetail } from '../../lib/api.ts';
import type { DetailPlaybackSelection } from '../../lib/detailPlaybackSelection.ts';
import type { UserPlaybackPrefs } from '../../lib/preferences.ts';
import { PlayerController } from './playerStore.ts';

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
    controllerRef.current = new PlayerController({ prefs, deps: { queryCache } });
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
    window.addEventListener('pageshow', controller.onPageShow);
    return () => {
      window.removeEventListener('pagehide', controller.flushProgressOnUnload);
      window.removeEventListener('beforeunload', controller.flushProgressOnUnload);
      window.removeEventListener('pageshow', controller.onPageShow);
      flushDebouncedPrefsRef.current();
      controller.dispose();
    };
  }, [controller]);

  // Bootstrap item metadata and 1-RTT playback session whenever target changes.
  useEffect(() => {
    const cachedItem = queryCache.getQueryData<ItemDetail>(['item', itemId]);
    const knownEpisode = controller
      .getSnapshot()
      .seriesEpisodes.find((ep) => ep.id === itemId);
    controller.loadMedia({
      itemId,
      assetId,
      versionId,
      initialPlayback,
      seriesId: cachedItem?.series_id ?? knownEpisode?.series_id,
      restart,
    });
  }, [controller, queryCache, itemId, assetId, versionId, initialPlayback, restart]);

  return { controller };
}
