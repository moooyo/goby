// Keyboard shortcut focus guards, digit seek math, and legend metadata for PlayerPage.

export interface ShortcutTargetLike {
  readonly tagName?: string;
  readonly isContentEditable?: boolean;
  closest?(selector: string): unknown;
}

export interface ShortcutKeyEventLike {
  readonly key: string;
  readonly metaKey?: boolean;
  readonly ctrlKey?: boolean;
  readonly altKey?: boolean;
  readonly target: ShortcutTargetLike | null;
}

const EDITABLE_SELECTOR = 'input,textarea,select,[contenteditable="true"],[contenteditable=""]';

export function isEditableTarget(target: ShortcutTargetLike | null): boolean {
  if (!target) return false;
  if (target.isContentEditable) return true;
  if (typeof target.closest === 'function') {
    if (target.closest(EDITABLE_SELECTOR)) return true;
  }
  const tag = (target.tagName ?? '').toUpperCase();
  return tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT';
}

export function isButtonTarget(target: ShortcutTargetLike | null): boolean {
  if (!target) return false;
  if (typeof target.closest === 'function') {
    if (target.closest('button')) return true;
  }
  return (target.tagName ?? '').toUpperCase() === 'BUTTON';
}

/**
 * Determines whether a player keyboard shortcut should be suppressed.
 * - Escape is always allowed (closes popovers/sheets first, then exits player).
 * - Modified keys (Ctrl / Meta / Alt) are ignored so browser shortcuts keep working.
 * - Form/text inputs suppress all shortcuts except Escape.
 * - Focused buttons only suppress Space/Enter (native activation) so non-activation
 *   player hotkeys (arrows, J/L, F, M, C, [/], 0-9, </>, S, P, N, ?) still work cleanly.
 */
export function shouldIgnorePlayerShortcut(event: ShortcutKeyEventLike): boolean {
  if (event.metaKey || event.ctrlKey || event.altKey) {
    return true;
  }
  if (event.key === 'Escape') {
    return false;
  }
  if (isEditableTarget(event.target)) {
    return true;
  }
  if ((event.key === ' ' || event.key === 'Enter') && isButtonTarget(event.target)) {
    return true;
  }
  return false;
}

export type ModalShortcutAction = 'close_modal' | 'toggle_shortcuts' | 'block' | 'passthrough';

/**
 * Isolates player keyboard shortcuts whenever a modal overlay (shortcuts help,
 * mobile settings sheet, or episode drawer) is open so keys like Space/N/J/L/F
 * never control the underlying video behind the dialog.
 */
export function resolveModalShortcutAction(params: {
  readonly key: string;
  readonly showShortcuts: boolean;
  readonly showMobileSheet: boolean;
  readonly showEpisodes?: boolean;
}): ModalShortcutAction {
  if (!params.showShortcuts && !params.showMobileSheet && !params.showEpisodes) {
    return 'passthrough';
  }
  if (params.key === 'Escape') {
    return 'close_modal';
  }
  if (params.key === '?' && params.showShortcuts) {
    return 'toggle_shortcuts';
  }
  if ((params.key === 'e' || params.key === 'E') && params.showEpisodes) {
    return 'close_modal';
  }
  return 'block';
}

/**
 * Converts a digit key ('0'..'9') to a target seek position in milliseconds (0%..90%).
 * Returns null for non-digit keys or invalid durations.
 */
export function digitKeyToSeekMs(key: string, durationMs: number): number | null {
  if (key.length !== 1 || key < '0' || key > '9') {
    return null;
  }
  if (!Number.isFinite(durationMs) || durationMs <= 0) {
    return null;
  }
  const digit = Number.parseInt(key, 10);
  return Math.round((digit / 10) * durationMs);
}

export interface ShortcutLegendEntry {
  readonly keys: readonly string[];
  readonly description: string;
}

export const PLAYER_SHORTCUT_LEGEND: readonly ShortcutLegendEntry[] = [
  { keys: ['Space', 'K'], description: 'Play / Pause' },
  { keys: ['←', 'J'], description: 'Rewind 10 seconds' },
  { keys: ['→', 'L'], description: 'Forward 10 seconds' },
  { keys: ['↑', '↓'], description: 'Volume ±5%' },
  { keys: ['0–9'], description: 'Jump to 0%–90%' },
  { keys: [',', '.'], description: 'Previous / Next frame (paused)' },
  { keys: ['<', '>'], description: 'Playback speed down / up' },
  { keys: ['M'], description: 'Mute / Unmute' },
  { keys: ['A'], description: 'Toggle Night Audio (dialogue boost)' },
  { keys: ['C'], description: 'Cycle subtitle track' },
  { keys: ['[', ']'], description: 'Subtitle sync ±100ms' },
  { keys: ['S'], description: 'Skip active Intro / Credits' },
  { keys: ['N'], description: 'Play next episode' },
  { keys: ['E'], description: 'Toggle episode drawer' },
  { keys: ['P'], description: 'Picture-in-Picture' },
  { keys: ['F'], description: 'Toggle fullscreen' },
  { keys: ['Z'], description: 'Cycle video zoom (Fit / Fill / Stretch)' },
  { keys: ['I'], description: 'Toggle playback technical info' },
  { keys: ['?'], description: 'Toggle shortcuts help' },
  { keys: ['Esc'], description: 'Close overlay or exit player' },
];
