import { useSyncExternalStore } from 'react';

const STORAGE_KEY = 'goby.player.background-motion.v1';
const CHANGE_EVENT = 'goby:background-motion';
let enabledInMemory: boolean | undefined;

function readBackgroundMotion(): boolean {
  if (enabledInMemory !== undefined) return enabledInMemory;
  try {
    const stored = window.localStorage.getItem(STORAGE_KEY);
    if (stored === 'false' || stored === 'true') return stored === 'true';
  } catch {
    // The preference still works until reload when browser storage is disabled.
  }
  return true;
}

export function setBackgroundMotion(enabled: boolean): void {
  enabledInMemory = enabled;
  try {
    window.localStorage.setItem(STORAGE_KEY, String(enabled));
  } catch {
    // Ignore storage errors and still update this tab.
  }
  window.dispatchEvent(new Event(CHANGE_EVENT));
}

function subscribe(update: () => void): () => void {
  function onStorage(event: StorageEvent) {
    if (event.key === null || event.key === STORAGE_KEY) {
      enabledInMemory = undefined;
      update();
    }
  }
  window.addEventListener(CHANGE_EVENT, update);
  window.addEventListener('storage', onStorage);
  return () => {
    window.removeEventListener(CHANGE_EVENT, update);
    window.removeEventListener('storage', onStorage);
  };
}

export function useBackgroundMotion(): boolean {
  return useSyncExternalStore(subscribe, readBackgroundMotion, () => true);
}
