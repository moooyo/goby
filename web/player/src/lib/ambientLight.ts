const AMBIENT_LIGHT_STORAGE_KEY = 'goby.player.ambientLight.v1';

type StorageLike = Pick<globalThis.Storage, 'getItem' | 'setItem'>;

/**
 * Local-only preference for filling video letterbox/pillarbox bars with
 * softly blurred ambient color sampled from the video frame. Defaults to true.
 */
export function loadAmbientLightEnabled(storage?: StorageLike): boolean {
  try {
    return (storage ?? globalThis.localStorage)?.getItem(AMBIENT_LIGHT_STORAGE_KEY) !== '0';
  } catch {
    return true;
  }
}

export function saveAmbientLightEnabled(enabled: boolean, storage?: StorageLike): void {
  try {
    (storage ?? globalThis.localStorage)?.setItem(AMBIENT_LIGHT_STORAGE_KEY, enabled ? '1' : '0');
  } catch {
    // Ignore storage write errors in restricted browsing contexts.
  }
}
