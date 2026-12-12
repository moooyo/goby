import type { ItemSummary } from './api.ts';

export type RepeatMode = 'off' | 'all' | 'one';

export interface AudioQueueState {
  readonly items: readonly ItemSummary[];
  readonly currentIndex: number; // -1 when empty
  readonly repeat: RepeatMode;
  readonly shuffle: boolean;
}

export const EMPTY_AUDIO_QUEUE: AudioQueueState = {
  items: [],
  currentIndex: -1,
  repeat: 'off',
  shuffle: false,
};

export function currentQueueTrack(state: AudioQueueState): ItemSummary | null {
  if (state.currentIndex < 0 || state.currentIndex >= state.items.length) {
    return null;
  }
  return state.items[state.currentIndex] ?? null;
}

export function setQueueAndPlay(
  state: AudioQueueState,
  tracks: readonly ItemSummary[],
  startIndex = 0,
): AudioQueueState {
  if (tracks.length === 0) {
    return { ...state, items: [], currentIndex: -1 };
  }
  const idx = Math.max(0, Math.min(tracks.length - 1, Math.trunc(startIndex)));
  return {
    ...state,
    items: [...tracks],
    currentIndex: idx,
  };
}

export function appendToQueue(
  state: AudioQueueState,
  tracks: readonly ItemSummary[],
): AudioQueueState {
  if (tracks.length === 0) return state;
  const nextItems = [...state.items, ...tracks];
  const nextIndex = state.currentIndex < 0 ? 0 : state.currentIndex;
  return { ...state, items: nextItems, currentIndex: nextIndex };
}

export function enqueuePlayNext(
  state: AudioQueueState,
  track: ItemSummary,
): AudioQueueState {
  if (state.items.length === 0 || state.currentIndex < 0) {
    return { ...state, items: [track], currentIndex: 0 };
  }
  const insertAt = Math.min(state.items.length, state.currentIndex + 1);
  const nextItems = [
    ...state.items.slice(0, insertAt),
    track,
    ...state.items.slice(insertAt),
  ];
  return { ...state, items: nextItems };
}

export function removeFromQueue(state: AudioQueueState, index: number): AudioQueueState {
  if (index < 0 || index >= state.items.length) return state;
  const nextItems = state.items.filter((_, i) => i !== index);
  if (nextItems.length === 0) {
    return { ...state, items: [], currentIndex: -1 };
  }
  let nextIdx = state.currentIndex;
  if (index < state.currentIndex) {
    nextIdx = state.currentIndex - 1;
  } else if (index === state.currentIndex) {
    nextIdx = Math.min(state.currentIndex, nextItems.length - 1);
  }
  return { ...state, items: nextItems, currentIndex: nextIdx };
}

export function advanceQueue(
  state: AudioQueueState,
  opts: { manual?: boolean; random?: () => number } = {},
): AudioQueueState {
  const len = state.items.length;
  if (len === 0 || state.currentIndex < 0) return state;

  if (!opts.manual && state.repeat === 'one') {
    return state;
  }

  if (state.shuffle && len > 1) {
    const rng = opts.random ?? Math.random;
    let pick = Math.floor(rng() * (len - 1));
    if (pick >= state.currentIndex) pick += 1;
    return { ...state, currentIndex: pick };
  }

  if (state.currentIndex + 1 < len) {
    return { ...state, currentIndex: state.currentIndex + 1 };
  }
  if (state.repeat === 'all') {
    return { ...state, currentIndex: 0 };
  }
  return state;
}

export function previousQueue(state: AudioQueueState): AudioQueueState {
  const len = state.items.length;
  if (len === 0 || state.currentIndex < 0) return state;
  if (state.currentIndex > 0) {
    return { ...state, currentIndex: state.currentIndex - 1 };
  }
  if (state.repeat === 'all') {
    return { ...state, currentIndex: len - 1 };
  }
  return state;
}

export function cycleRepeatMode(mode: RepeatMode): RepeatMode {
  switch (mode) {
    case 'off':
      return 'all';
    case 'all':
      return 'one';
    case 'one':
      return 'off';
  }
}

export function parseMarkerTimeInputMs(raw: string): number | null {
  const trimmed = raw.trim();
  if (!trimmed) return null;
  // Support pure seconds (e.g. "32" or "32.5") or MM:SS / HH:MM:SS(.mmm)
  if (/^\d+(?:\.\d+)?$/.test(trimmed)) {
    const secs = Number(trimmed);
    return Number.isFinite(secs) && secs >= 0 ? Math.round(secs * 1000) : null;
  }
  const parts = trimmed.split(':');
  if (parts.length !== 2 && parts.length !== 3) return null;
  let hours = 0;
  let mins = 0;
  let secs = 0;
  if (parts.length === 3) {
    hours = Number(parts[0]);
    mins = Number(parts[1]);
    secs = Number(parts[2]);
  } else {
    mins = Number(parts[0]);
    secs = Number(parts[1]);
  }
  if (
    !Number.isFinite(hours) ||
    !Number.isFinite(mins) ||
    !Number.isFinite(secs) ||
    hours < 0 ||
    mins < 0 ||
    secs < 0 ||
    mins >= 60 ||
    secs >= 60
  ) {
    return null;
  }
  return Math.round(((hours * 60 + mins) * 60 + secs) * 1000);
}
