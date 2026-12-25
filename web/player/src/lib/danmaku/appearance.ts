import { scopedPreferenceStorageKey } from '../preferences.ts';

const STORAGE_KEY = 'goby.player.danmaku.appearance.v1';
const AUTO_ENABLE_STORAGE_KEY = 'goby.player.danmaku.autoEnable.v1';

export const DANMAKU_AREAS = [30, 55, 80] as const;
export const DANMAKU_SPEEDS = [0.5, 0.75, 1, 1.25, 1.5, 2] as const;
export const DANMAKU_OPACITIES = [40, 60, 80, 100] as const;
export const DANMAKU_FONT_SIZES = [0.75, 1, 1.25] as const;
export const DANMAKU_DENSITIES = ['low', 'normal', 'high'] as const;
export const DANMAKU_KEYWORD_LIMIT = 1024;

export const DANMAKU_DENSITY_LABELS: Record<(typeof DANMAKU_DENSITIES)[number], string> = {
  low: '疏',
  normal: '适中',
  high: '密',
};

export const DANMAKU_FONT_SIZE_LABELS: Record<(typeof DANMAKU_FONT_SIZES)[number], string> = {
  0.75: '小',
  1: '标准',
  1.25: '大',
};

export interface DanmakuAppearance {
  area: (typeof DANMAKU_AREAS)[number];
  speed: (typeof DANMAKU_SPEEDS)[number];
  opacity: (typeof DANMAKU_OPACITIES)[number];
  fontSize: (typeof DANMAKU_FONT_SIZES)[number];
  density: (typeof DANMAKU_DENSITIES)[number];
  showScrolling: boolean;
  showTop: boolean;
  showBottom: boolean;
  blockedKeywords: string;
}

export const DEFAULT_DANMAKU_APPEARANCE: Readonly<DanmakuAppearance> = {
  area: 55, speed: 1, opacity: 100, fontSize: 1, density: 'normal',
  showScrolling: true, showTop: true, showBottom: true, blockedKeywords: '',
};

export function cleanDanmakuKeywords(input: string): string {
  return input.slice(0, DANMAKU_KEYWORD_LIMIT).split(/\r?\n/).map((word) => word.trim()).filter(Boolean).join('\n');
}

export function parseDanmakuKeywordList(value: string): string[] {
  if (!value) return [];
  return cleanDanmakuKeywords(value).split('\n').filter(Boolean);
}

type Storage = Pick<globalThis.Storage, 'getItem' | 'setItem'> & {
  removeItem?(key: string): void;
};

function setting<T>(values: readonly T[], value: unknown, fallback: T): T {
  return values.find((choice) => choice === value) ?? fallback;
}

export function loadDanmakuAppearance(storage?: Storage, userId?: number | null): DanmakuAppearance {
  const defaults = DEFAULT_DANMAKU_APPEARANCE;
  try {
    const key = scopedPreferenceStorageKey(STORAGE_KEY, userId);
    const raw = JSON.parse((storage ?? globalThis.localStorage)?.getItem(key) ?? 'null');
    return {
      area: setting(DANMAKU_AREAS, raw?.area, defaults.area),
      speed: setting(DANMAKU_SPEEDS, raw?.speed, defaults.speed),
      opacity: setting(DANMAKU_OPACITIES, raw?.opacity, defaults.opacity),
      fontSize: setting(DANMAKU_FONT_SIZES, raw?.fontSize, defaults.fontSize),
      density: setting(DANMAKU_DENSITIES, raw?.density, defaults.density),
      showScrolling: typeof raw?.showScrolling === 'boolean' ? raw.showScrolling : defaults.showScrolling,
      showTop: typeof raw?.showTop === 'boolean' ? raw.showTop : defaults.showTop,
      showBottom: typeof raw?.showBottom === 'boolean' ? raw.showBottom : defaults.showBottom,
      blockedKeywords: typeof raw?.blockedKeywords === 'string' ? cleanDanmakuKeywords(raw.blockedKeywords) : defaults.blockedKeywords,
    };
  } catch {
    return { ...defaults };
  }
}

export function saveDanmakuAppearance(
  appearance: DanmakuAppearance,
  storage?: Storage,
  userId?: number | null,
): void {
  try {
    // Display and filter preferences are local. Auto-enable consent is stored separately.
    const { area, speed, opacity, fontSize, density, showScrolling, showTop, showBottom, blockedKeywords } = appearance;
    const key = scopedPreferenceStorageKey(STORAGE_KEY, userId);
    (storage ?? globalThis.localStorage)?.setItem(key, JSON.stringify({
      area, speed, opacity, fontSize, density, showScrolling, showTop, showBottom, blockedKeywords,
    }));
  } catch {
    // The current player still uses the setting when local storage is unavailable.
  }
}

/**
 * Local-only opt-in for automatically enabling danmaku on entering playback.
 * Defaults to false so titles are never disclosed without explicit local consent.
 */
export function loadDanmakuAutoEnable(storage?: Storage, userId?: number | null): boolean {
  try {
    const key = scopedPreferenceStorageKey(AUTO_ENABLE_STORAGE_KEY, userId);
    return (storage ?? globalThis.localStorage)?.getItem(key) === '1';
  } catch {
    return false;
  }
}

export function saveDanmakuAutoEnable(
  enabled: boolean,
  storage?: Storage,
  userId?: number | null,
): void {
  try {
    const key = scopedPreferenceStorageKey(AUTO_ENABLE_STORAGE_KEY, userId);
    (storage ?? globalThis.localStorage)?.setItem(key, enabled ? '1' : '0');
  } catch {
    // Ignore storage write errors in restricted browsing contexts.
  }
}

export function clearLegacyDanmakuPrefs(storage?: Storage): void {
  try {
    const store = storage ?? globalThis.localStorage;
    store?.removeItem?.(STORAGE_KEY);
    store?.removeItem?.(AUTO_ENABLE_STORAGE_KEY);
  } catch {
    // Ignore restricted storage environments.
  }
}
