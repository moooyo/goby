// Per-series & per-item audio/subtitle track memory persisted in localStorage
// with bounded LRU eviction so switching tracks on Episode 1 automatically
// carries forward to Episode 2, 3, ... and movie resumes.

import {
  languageMatches,
  scopedPreferenceStorageKey,
  type PreferenceStorageLike,
} from './preferences.ts';

export interface RememberedAudioTrack {
  language?: string;
  title?: string;
  codec?: string;
  channels?: number;
}

export interface RememberedSubtitleTrack {
  off: boolean;
  language?: string;
  title?: string;
  is_forced?: boolean;
  codec?: string;
}

export interface TrackMemoryEntry {
  audio?: RememberedAudioTrack;
  subtitle?: RememberedSubtitleTrack;
  updatedAt: number;
}

export interface AudioTrackLike {
  readonly index: number;
  readonly language?: string;
  readonly title?: string;
  readonly codec?: string;
  readonly channels?: number;
}

export interface SubtitleTrackLike {
  readonly index: number;
  readonly language?: string;
  readonly title?: string;
  readonly is_forced?: boolean;
  readonly codec?: string;
}

const TRACK_MEMORY_STORAGE_KEY = 'goby.player.track.memory.v1';
const MAX_TRACK_MEMORY_ENTRIES = 200;

function getBrowserStorage(): PreferenceStorageLike | null {
  try {
    const ls = (globalThis as { localStorage?: PreferenceStorageLike }).localStorage;
    if (ls && typeof ls.getItem === 'function' && typeof ls.setItem === 'function') {
      return ls;
    }
  } catch {
    return null;
  }
  return null;
}

function normText(v: string | undefined): string {
  return (v ?? '').trim().toLowerCase();
}

function loadStore(
  storage: PreferenceStorageLike | null,
  userId?: number | null,
): Record<string, TrackMemoryEntry> {
  if (!storage) return {};
  try {
    const raw = storage.getItem(scopedPreferenceStorageKey(TRACK_MEMORY_STORAGE_KEY, userId));
    if (!raw) return {};
    const parsed = JSON.parse(raw) as unknown;
    if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) return {};
    return parsed as Record<string, TrackMemoryEntry>;
  } catch {
    return {};
  }
}

function saveStore(
  store: Record<string, TrackMemoryEntry>,
  storage: PreferenceStorageLike | null,
  userId?: number | null,
): void {
  if (!storage) return;
  const entries = Object.entries(store);
  let trimmed = store;
  if (entries.length > MAX_TRACK_MEMORY_ENTRIES) {
    entries.sort(([, a], [, b]) => (b.updatedAt ?? 0) - (a.updatedAt ?? 0));
    trimmed = Object.fromEntries(entries.slice(0, MAX_TRACK_MEMORY_ENTRIES));
  }
  try {
    storage.setItem(
      scopedPreferenceStorageKey(TRACK_MEMORY_STORAGE_KEY, userId),
      JSON.stringify(trimmed),
    );
  } catch {
    // Ignore storage quota or private-mode write failures.
  }
}

export function clearLegacyTrackMemory(
  storage: PreferenceStorageLike | null = getBrowserStorage(),
): void {
  if (!storage || typeof storage.removeItem !== 'function') return;
  try {
    storage.removeItem(TRACK_MEMORY_STORAGE_KEY);
  } catch {
    // Ignore restricted storage environments.
  }
}

export function buildTrackMemoryKeys(itemId: number, seriesId?: number): string[] {
  const keys: string[] = [];
  if (itemId > 0) {
    keys.push(`item:${itemId}`);
  }
  if (seriesId && seriesId > 0) {
    keys.push(`series:${seriesId}`);
  }
  return keys;
}

export function rememberTrackChoice(
  params: {
    itemId: number;
    seriesId?: number;
    audio?: RememberedAudioTrack;
    subtitle?: RememberedSubtitleTrack;
    now?: number;
  },
  storage: PreferenceStorageLike | null = getBrowserStorage(),
  userId?: number | null,
): void {
  const keys = buildTrackMemoryKeys(params.itemId, params.seriesId);
  if (keys.length === 0) return;
  const store = loadStore(storage, userId);
  const ts = params.now ?? Date.now();
  for (const key of keys) {
    const prev = store[key];
    store[key] = {
      audio: params.audio !== undefined ? params.audio : prev?.audio,
      subtitle: params.subtitle !== undefined ? params.subtitle : prev?.subtitle,
      updatedAt: ts,
    };
  }
  saveStore(store, storage, userId);
}

/**
 * Loads the most relevant remembered track entry for an item or its parent series.
 * Item-specific memory takes precedence over series-level memory when both exist
 * for the same field; otherwise series-level memory fills in across episodes.
 */
export function loadRememberedTrackChoice(
  itemId: number,
  seriesId?: number,
  storage: PreferenceStorageLike | null = getBrowserStorage(),
  userId?: number | null,
): TrackMemoryEntry | null {
  const store = loadStore(storage, userId);
  const itemEntry = itemId > 0 ? store[`item:${itemId}`] : undefined;
  const seriesEntry = seriesId && seriesId > 0 ? store[`series:${seriesId}`] : undefined;
  if (!itemEntry && !seriesEntry) return null;
  const audio = itemEntry?.audio ?? seriesEntry?.audio;
  const subtitle = itemEntry?.subtitle ?? seriesEntry?.subtitle;
  if (!audio && !subtitle) return null;
  return {
    audio,
    subtitle,
    updatedAt: Math.max(itemEntry?.updatedAt ?? 0, seriesEntry?.updatedAt ?? 0),
  };
}

export function matchRememberedAudioTrack(
  tracks: readonly AudioTrackLike[],
  remembered: RememberedAudioTrack | undefined,
): number | undefined {
  if (!remembered || tracks.length === 0) return undefined;
  const wantLang = normText(remembered.language);
  const wantTitle = normText(remembered.title);
  const wantCodec = normText(remembered.codec);
  if (!wantLang && !wantTitle) return undefined;

  let bestIdx: number | undefined;
  let bestScore = 0;

  for (const t of tracks) {
    let score = 0;
    const tLang = normText(t.language);
    const tTitle = normText(t.title);
    const tCodec = normText(t.codec);

    const langOk = Boolean(
      wantLang && (tLang === wantLang || languageMatches(t.language, wantLang)),
    );
    const titleOk = Boolean(wantTitle && tTitle && tTitle === wantTitle);

    if (langOk) score += 10;
    if (titleOk) score += 8;
    // Require at least language or title match so codec alone never picks a random language.
    if (score === 0) continue;

    if (wantCodec && tCodec === wantCodec) score += 2;
    if (remembered.channels && t.channels === remembered.channels) score += 1;

    if (score > bestScore) {
      bestScore = score;
      bestIdx = t.index;
    }
  }
  return bestIdx;
}

/**
 * Matches a remembered subtitle preference against available subtitle tracks.
 * Returns `-1` if the user explicitly turned subtitles off, a track index >= 0
 * if a compatible track matched, or `undefined` if no match was found.
 */
export function matchRememberedSubtitleTrack(
  tracks: readonly SubtitleTrackLike[],
  remembered: RememberedSubtitleTrack | undefined,
): number | undefined {
  if (!remembered) return undefined;
  if (remembered.off) return -1;
  if (tracks.length === 0) return undefined;

  const wantLang = normText(remembered.language);
  const wantTitle = normText(remembered.title);
  const wantCodec = normText(remembered.codec);
  if (!wantLang && !wantTitle) return undefined;

  let bestIdx: number | undefined;
  let bestScore = 0;

  for (const t of tracks) {
    let score = 0;
    const tLang = normText(t.language);
    const tTitle = normText(t.title);
    const tCodec = normText(t.codec);

    const langOk = Boolean(
      wantLang && (tLang === wantLang || languageMatches(t.language, wantLang)),
    );
    const titleOk = Boolean(wantTitle && tTitle && tTitle === wantTitle);

    if (langOk) score += 10;
    if (titleOk) score += 8;
    if (score === 0) continue;

    if (remembered.is_forced !== undefined && Boolean(t.is_forced) === remembered.is_forced) {
      score += 4;
    }
    if (wantCodec && tCodec === wantCodec) score += 2;

    if (score > bestScore) {
      bestScore = score;
      bestIdx = t.index;
    }
  }
  return bestIdx;
}
