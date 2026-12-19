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
  readonly hasOpenPanel?: boolean;
  readonly isDanmakuPanel?: boolean;
}): ModalShortcutAction {
  const hasModal = Boolean(
    params.showShortcuts || params.showMobileSheet || params.showEpisodes || params.hasOpenPanel,
  );
  if (!hasModal) {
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
  if ((params.key === 'd' || params.key === 'D') && params.isDanmakuPanel) {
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
  { keys: ['空格', 'K'], description: '播放 / 暂停' },
  { keys: ['←', 'J'], description: '后退 10 秒' },
  { keys: ['→', 'L'], description: '快进 10 秒' },
  { keys: ['↑', '↓'], description: '音量 ±5%' },
  { keys: ['0–9'], description: '跳至 0%–90%' },
  { keys: [',', '.'], description: '上一帧 / 下一帧（暂停时）' },
  { keys: ['<', '>'], description: '减速 / 加速播放' },
  { keys: ['M'], description: '静音 / 取消静音' },
  { keys: ['A'], description: '切换夜间音效（对白增强）' },
  { keys: ['C'], description: '切换字幕轨' },
  { keys: ['[', ']'], description: '字幕同步 ±100ms' },
  { keys: ['D'], description: '开启 / 切换弹幕' },
  { keys: ['S'], description: '跳过片头 / 片尾' },
  { keys: ['N'], description: '播放下一集' },
  { keys: ['E'], description: '打开 / 关闭选集' },
  { keys: ['P'], description: '画中画' },
  { keys: ['F'], description: '切换全屏' },
  { keys: ['Z'], description: '切换画面比例（适应 / 铺满 / 拉伸）' },
  { keys: ['I'], description: '显示 / 隐藏播放信息' },
  { keys: ['?'], description: '显示 / 隐藏快捷键' },
  { keys: ['Esc'], description: '关闭浮层或退出播放' },
];
