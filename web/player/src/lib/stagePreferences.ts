import { useSyncExternalStore } from 'react';

function browserPreference<T extends string | boolean>(suffix: string, initial: T, parse: (raw: string | null) => T) {
  const key = `goby.player.${suffix}.v1`;
  const change = `goby:preference:${suffix}`;
  let memory: T | undefined;
  function read() {
    if (memory !== undefined) return memory;
    try { return parse(window.localStorage.getItem(key)); } catch { return initial; }
  }
  function subscribe(update: () => void) {
    function onStorage(event: StorageEvent) {
      if (event.key === null || event.key === key) { memory = undefined; update(); }
    }
    window.addEventListener(change, update);
    window.addEventListener('storage', onStorage);
    return () => { window.removeEventListener(change, update); window.removeEventListener('storage', onStorage); };
  }
  return {
    useValue: () => useSyncExternalStore(subscribe, read, () => initial),
    setValue(value: T) {
      memory = value;
      try { window.localStorage.setItem(key, String(value)); } catch { /* Keep this tab usable. */ }
      window.dispatchEvent(new Event(change));
    },
  };
}

export const heroRotation = browserPreference<boolean>('hero-rotation', true, (value) => value !== 'false');
export const backgroundSource = browserPreference<'backdrop' | 'poster'>('background-source', 'backdrop', (value) => value === 'poster' ? 'poster' : 'backdrop');
