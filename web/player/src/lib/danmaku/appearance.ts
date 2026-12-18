const STORAGE_KEY = 'goby.player.danmaku.appearance.v1';

export const DANMAKU_AREAS = [30, 55, 80] as const;
export const DANMAKU_SPEEDS = [0.5, 0.75, 1, 1.25, 1.5, 2] as const;
export const DANMAKU_OPACITIES = [40, 60, 80, 100] as const;
export const DANMAKU_FONT_SIZES = [0.75, 1, 1.25] as const;
export const DANMAKU_DENSITIES = ['low', 'normal', 'high'] as const;

export interface DanmakuAppearance {
  area: (typeof DANMAKU_AREAS)[number];
  speed: (typeof DANMAKU_SPEEDS)[number];
  opacity: (typeof DANMAKU_OPACITIES)[number];
  fontSize: (typeof DANMAKU_FONT_SIZES)[number];
  density: (typeof DANMAKU_DENSITIES)[number];
  showScrolling: boolean;
  showFixed: boolean;
}

export const DEFAULT_DANMAKU_APPEARANCE: Readonly<DanmakuAppearance> = {
  area: 55, speed: 1, opacity: 100, fontSize: 1, density: 'normal', showScrolling: true, showFixed: true,
};

type Storage = Pick<globalThis.Storage, 'getItem' | 'setItem'>;

function setting<T>(values: readonly T[], value: unknown, fallback: T): T {
  return values.find((choice) => choice === value) ?? fallback;
}

export function loadDanmakuAppearance(storage?: Storage): DanmakuAppearance {
  const defaults = DEFAULT_DANMAKU_APPEARANCE;
  try {
    const raw = JSON.parse((storage ?? globalThis.localStorage)?.getItem(STORAGE_KEY) ?? 'null');
    return {
      area: setting(DANMAKU_AREAS, raw?.area, defaults.area),
      speed: setting(DANMAKU_SPEEDS, raw?.speed, defaults.speed),
      opacity: setting(DANMAKU_OPACITIES, raw?.opacity, defaults.opacity),
      fontSize: setting(DANMAKU_FONT_SIZES, raw?.fontSize, defaults.fontSize),
      density: setting(DANMAKU_DENSITIES, raw?.density, defaults.density),
      showScrolling: typeof raw?.showScrolling === 'boolean' ? raw.showScrolling : defaults.showScrolling,
      showFixed: typeof raw?.showFixed === 'boolean' ? raw.showFixed : defaults.showFixed,
    };
  } catch {
    return { ...defaults };
  }
}

export function saveDanmakuAppearance(appearance: DanmakuAppearance, storage?: Storage): void {
  try {
    // Only visual preferences persist. Consent to contact the provider is page-scoped.
    const { area, speed, opacity, fontSize, density, showScrolling, showFixed } = appearance;
    (storage ?? globalThis.localStorage)?.setItem(STORAGE_KEY, JSON.stringify({
      area, speed, opacity, fontSize, density, showScrolling, showFixed,
    }));
  } catch {
    // The current player still uses the setting when local storage is unavailable.
  }
}
