import { useEffect, useRef, useSyncExternalStore, type RefObject } from 'react';
import type { DownloadMeter } from '../../lib/downloadMeter.ts';
import type { UserPlaybackPrefs } from '../../lib/preferences.ts';
import { PlayerController, type PlayerState } from './playerStore.ts';

export interface UsePlaybackEngineOptions {
  itemId: number;
  assetId?: number;
  versionId?: number;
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
  readonly meter: DownloadMeter;
}

export function usePlaybackEngine({
  itemId,
  assetId,
  versionId,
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
  controller.setCallbacks({ onStateChanged, onAssetReset });

  const state = useSyncExternalStore(controller.subscribe, controller.getSnapshot);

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
    controller.loadMedia({ itemId, assetId, versionId, restart });
  }, [controller, itemId, assetId, versionId, restart]);

  return { controller, state, meter: controller.getDownloadMeter() };
}
