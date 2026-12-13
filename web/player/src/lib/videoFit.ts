// Pure video aspect/zoom mode helpers + long-press 2x speed boost helper.

export type VideoFitMode = 'contain' | 'cover' | 'fill';

export const VIDEO_FIT_MODES: readonly VideoFitMode[] = ['contain', 'cover', 'fill'];

export const LONG_PRESS_SPEED_DELAY_MS = 350;
export const LONG_PRESS_MOVE_TOLERANCE_PX = 12;

export function nextVideoFitMode(current: VideoFitMode): VideoFitMode {
  const idx = VIDEO_FIT_MODES.indexOf(current);
  return VIDEO_FIT_MODES[(idx + 1) % VIDEO_FIT_MODES.length]!;
}

export function formatVideoFitLabel(mode: VideoFitMode): string {
  switch (mode) {
    case 'cover':
      return 'Fill (Crop)';
    case 'fill':
      return 'Stretch';
    default:
      return 'Fit';
  }
}

export function formatVideoFitShortBadge(mode: VideoFitMode): string {
  switch (mode) {
    case 'cover':
      return 'Fill';
    case 'fill':
      return 'Stretch';
    default:
      return '';
  }
}

export function resolveLongPressBoostRate(currentRate: number): number {
  const base = Number.isFinite(currentRate) && currentRate > 0 ? currentRate : 1;
  return base >= 2 ? base : 2;
}
