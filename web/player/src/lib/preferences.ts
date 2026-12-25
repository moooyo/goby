// Protocol-neutral user playback & subtitle preferences backed by users.ui_prefs.

export type SubtitleStyle = 'shadow' | 'outline' | 'background';

export interface UserPlaybackPrefs {
  preferred_audio_lang: string; // '' = auto, otherwise ISO 639-2 code e.g. 'eng', 'zho', 'jpn'
  preferred_sub_lang: string;   // '' = auto, 'off' = disable, otherwise ISO 639-2 code
  parallel_downloads: number;
  auto_play_next: boolean;
  auto_skip_intro: boolean;
  auto_skip_credits: boolean;
  subtitle_style: SubtitleStyle;
  subtitle_font_scale: number;     // 0.75 .. 1.75
  subtitle_bg_opacity: number;     // 0 .. 1
  subtitle_bottom_offset: number;  // 0 .. 16 (percentage / vh lift)
  subtitle_brightness: number;     // 0.5 .. 1 (HDR / OLED luminance dimming)
}

export const DEFAULT_USER_PREFS: UserPlaybackPrefs = {
  preferred_audio_lang: '',
  preferred_sub_lang: '',
  parallel_downloads: 1,
  auto_play_next: true,
  auto_skip_intro: false,
  auto_skip_credits: false,
  subtitle_style: 'shadow',
  subtitle_font_scale: 1,
  subtitle_bg_opacity: 0,
  subtitle_bottom_offset: 4,
  subtitle_brightness: 1,
};

export interface LanguageOption {
  readonly code: string;
  readonly label: string;
}

export const LANGUAGE_OPTIONS: readonly LanguageOption[] = [
  { code: 'eng', label: 'English' },
  { code: 'zho', label: '中文 (Chinese)' },
  { code: 'jpn', label: '日本語 (Japanese)' },
  { code: 'kor', label: '한국어 (Korean)' },
  { code: 'spa', label: 'Español (Spanish)' },
  { code: 'fra', label: 'Français (French)' },
  { code: 'deu', label: 'Deutsch (German)' },
];

const LANG_ALIASES: Record<string, readonly string[]> = {
  eng: ['en', 'eng', 'english'],
  zho: ['zh', 'zho', 'chi', 'cmn', 'yue', 'chs', 'cht', 'chinese', 'zh-cn', 'zh-tw', 'zh-hans', 'zh-hant'],
  jpn: ['ja', 'jpn', 'jp', 'japanese'],
  kor: ['ko', 'kor', 'kr', 'korean'],
  spa: ['es', 'spa', 'spanish'],
  fra: ['fr', 'fra', 'fre', 'french'],
  deu: ['de', 'deu', 'ger', 'german'],
};

const TRADITIONAL_CHINESE_ALIASES = new Set(['zh-tw', 'zh-hk', 'zh-hant', 'cht']);

/**
 * Display-only canonicalization for settings selectors: maps legacy aliases
 * like `chi`/`cmn`/`zh` to `zho` while preserving Traditional Chinese (`zh-tw`)
 * as a distinct subtitle option. Never writes back to stored preferences.
 */
export function normalizeDisplayLanguageCode(raw: string): string {
  const code = raw.trim().toLowerCase().replace(/_/g, '-');
  if (!code || code === 'off') return code;
  if (TRADITIONAL_CHINESE_ALIASES.has(code)) return 'zh-tw';
  for (const [canonical, aliases] of Object.entries(LANG_ALIASES)) {
    if (aliases.includes(code)) return canonical;
  }
  return code;
}

function clampNumber(val: unknown, fallback: number, min: number, max: number): number {
  if (typeof val !== 'number' || !Number.isFinite(val)) return fallback;
  return Math.min(max, Math.max(min, val));
}

function parseSubtitleStyle(val: unknown): SubtitleStyle {
  if (val === 'shadow' || val === 'outline' || val === 'background') return val;
  return DEFAULT_USER_PREFS.subtitle_style;
}

export function parseUserPrefs(raw: Record<string, unknown> | undefined | null): UserPlaybackPrefs {
  if (!raw || typeof raw !== 'object') {
    return { ...DEFAULT_USER_PREFS };
  }
  return {
    preferred_audio_lang:
      typeof raw.preferred_audio_lang === 'string' ? raw.preferred_audio_lang.trim().toLowerCase() : '',
    preferred_sub_lang:
      typeof raw.preferred_sub_lang === 'string' ? raw.preferred_sub_lang.trim().toLowerCase() : '',
    parallel_downloads: Math.round(clampNumber(raw.parallel_downloads, 1, 1, 4)),
    auto_play_next:
      typeof raw.auto_play_next === 'boolean' ? raw.auto_play_next : DEFAULT_USER_PREFS.auto_play_next,
    auto_skip_intro:
      typeof raw.auto_skip_intro === 'boolean' ? raw.auto_skip_intro : DEFAULT_USER_PREFS.auto_skip_intro,
    auto_skip_credits:
      typeof raw.auto_skip_credits === 'boolean'
        ? raw.auto_skip_credits
        : DEFAULT_USER_PREFS.auto_skip_credits,
    subtitle_style: parseSubtitleStyle(raw.subtitle_style),
    subtitle_font_scale: clampNumber(
      raw.subtitle_font_scale,
      DEFAULT_USER_PREFS.subtitle_font_scale,
      0.75,
      1.75,
    ),
    subtitle_bg_opacity: clampNumber(
      raw.subtitle_bg_opacity,
      DEFAULT_USER_PREFS.subtitle_bg_opacity,
      0,
      1,
    ),
    subtitle_bottom_offset: clampNumber(
      raw.subtitle_bottom_offset,
      DEFAULT_USER_PREFS.subtitle_bottom_offset,
      0,
      16,
    ),
    subtitle_brightness: clampNumber(
      raw.subtitle_brightness,
      DEFAULT_USER_PREFS.subtitle_brightness,
      0.5,
      1,
    ),
  };
}

export function toUiPrefsPatch(prefs: Partial<UserPlaybackPrefs>): Record<string, unknown> {
  const out: Record<string, unknown> = {};
  if (prefs.preferred_audio_lang !== undefined) {
    out.preferred_audio_lang = prefs.preferred_audio_lang.trim().toLowerCase();
  }
  if (prefs.preferred_sub_lang !== undefined) {
    out.preferred_sub_lang = prefs.preferred_sub_lang.trim().toLowerCase();
  }
  if (typeof prefs.parallel_downloads === 'number' && Number.isFinite(prefs.parallel_downloads)) {
    out.parallel_downloads = Math.round(clampNumber(prefs.parallel_downloads, 1, 1, 4));
  }
  if (typeof prefs.auto_play_next === 'boolean') {
    out.auto_play_next = prefs.auto_play_next;
  }
  if (typeof prefs.auto_skip_intro === 'boolean') {
    out.auto_skip_intro = prefs.auto_skip_intro;
  }
  if (typeof prefs.auto_skip_credits === 'boolean') {
    out.auto_skip_credits = prefs.auto_skip_credits;
  }
  if (prefs.subtitle_style === 'shadow' || prefs.subtitle_style === 'outline' || prefs.subtitle_style === 'background') {
    out.subtitle_style = prefs.subtitle_style;
  }
  if (typeof prefs.subtitle_font_scale === 'number' && Number.isFinite(prefs.subtitle_font_scale)) {
    out.subtitle_font_scale = Math.round(clampNumber(prefs.subtitle_font_scale, 1, 0.75, 1.75) * 100) / 100;
  }
  if (typeof prefs.subtitle_bg_opacity === 'number' && Number.isFinite(prefs.subtitle_bg_opacity)) {
    out.subtitle_bg_opacity = Math.round(clampNumber(prefs.subtitle_bg_opacity, DEFAULT_USER_PREFS.subtitle_bg_opacity, 0, 1) * 100) / 100;
  }
  if (typeof prefs.subtitle_bottom_offset === 'number' && Number.isFinite(prefs.subtitle_bottom_offset)) {
    out.subtitle_bottom_offset = Math.round(clampNumber(prefs.subtitle_bottom_offset, 4, 0, 16));
  }
  if (typeof prefs.subtitle_brightness === 'number' && Number.isFinite(prefs.subtitle_brightness)) {
    out.subtitle_brightness = Math.round(clampNumber(prefs.subtitle_brightness, 1, 0.5, 1) * 100) / 100;
  }
  return out;
}

export function languageMatches(trackLang: string | undefined, preferredCode: string): boolean {
  const pref = preferredCode.trim().toLowerCase();
  if (!pref || !trackLang) return false;
  const norm = trackLang.trim().toLowerCase();
  if (norm === pref) return true;
  const aliases = LANG_ALIASES[pref];
  if (aliases) {
    return aliases.includes(norm) || aliases.some((a) => norm.startsWith(`${a}-`) || norm.startsWith(`${a}_`));
  }
  return norm.startsWith(`${pref}-`) || norm.startsWith(`${pref}_`);
}

export interface LanguageTaggedTrack {
  readonly index: number;
  readonly language?: string;
  readonly title?: string;
  readonly is_default?: boolean;
  readonly is_forced?: boolean;
}

/**
 * Picks the first track matching the user's preferred language code.
 * For subtitles, prefers non-forced full tracks over forced tracks when both match.
 */
export function matchPreferredTrackIndex(
  tracks: readonly LanguageTaggedTrack[],
  preferredCode: string,
): number | undefined {
  const pref = preferredCode.trim().toLowerCase();
  if (!pref || pref === 'off' || tracks.length === 0) {
    return undefined;
  }
  const fullMatch = tracks.find((t) => !t.is_forced && languageMatches(t.language, pref));
  if (fullMatch) return fullMatch.index;
  const anyMatch = tracks.find((t) => languageMatches(t.language, pref));
  return anyMatch?.index;
}

export function formatSubtitleOffsetMs(offsetMs: number): string {
  const rounded = Math.round(offsetMs);
  if (rounded === 0) return '0ms';
  return rounded > 0 ? `+${rounded}ms` : `${rounded}ms`;
}

export function formatFileSize(bytes: number | undefined): string {
  if (!bytes || !Number.isFinite(bytes) || bytes <= 0) return '';
  const units = ['B', 'KB', 'MB', 'GB', 'TB'];
  let val = bytes;
  let idx = 0;
  while (val >= 1024 && idx < units.length - 1) {
    val /= 1024;
    idx += 1;
  }
  return `${val >= 100 || idx === 0 ? Math.round(val) : val.toFixed(1)} ${units[idx]}`;
}

export interface LocalPlaybackPrefs {
  volume: number;       // 0 .. 1
  muted: boolean;
  playbackRate: number; // 0.5 .. 2
  qualityCap: string;   // 'auto' or rendition option id e.g. 'rung:1080p-8m'
}

export const DEFAULT_LOCAL_PLAYBACK_PREFS: LocalPlaybackPrefs = {
  volume: 1,
  muted: false,
  playbackRate: 1,
  qualityCap: 'auto',
};

const LOCAL_PLAYBACK_PREFS_KEY = 'goby.player.local.prefs.v1';

export interface PreferenceStorageLike {
  getItem(key: string): string | null;
  setItem(key: string, value: string): void;
  removeItem?(key: string): void;
}

let activePreferenceUserId: number | null = null;

function normalizeUserId(userId: number | null | undefined): number | null {
  return typeof userId === 'number' && Number.isSafeInteger(userId) && userId > 0 ? userId : null;
}

export function setActivePreferenceUserId(userId: number | null): void {
  activePreferenceUserId = normalizeUserId(userId);
}

export function getActivePreferenceUserId(): number | null {
  return activePreferenceUserId;
}

export function scopedPreferenceStorageKey(baseKey: string, userId?: number | null): string {
  const resolved = userId !== undefined ? normalizeUserId(userId) : activePreferenceUserId;
  return resolved !== null ? `${baseKey}:${resolved}` : baseKey;
}

function getBrowserLocalStorage(): PreferenceStorageLike | null {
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

function normalizeLocalPlaybackPrefs(raw: Partial<LocalPlaybackPrefs> | null | undefined): LocalPlaybackPrefs {
  if (!raw || typeof raw !== 'object') {
    return { ...DEFAULT_LOCAL_PLAYBACK_PREFS };
  }
  const volume = Math.round(clampNumber(raw.volume, DEFAULT_LOCAL_PLAYBACK_PREFS.volume, 0, 1) * 100) / 100;
  const muted = typeof raw.muted === 'boolean' ? raw.muted : DEFAULT_LOCAL_PLAYBACK_PREFS.muted;
  const playbackRate =
    Math.round(clampNumber(raw.playbackRate, DEFAULT_LOCAL_PLAYBACK_PREFS.playbackRate, 0.5, 2) * 100) / 100;
  const qualityCap =
    typeof raw.qualityCap === 'string' && raw.qualityCap.trim().length > 0
      ? raw.qualityCap.trim()
      : DEFAULT_LOCAL_PLAYBACK_PREFS.qualityCap;
  return { volume, muted, playbackRate, qualityCap };
}

export function loadLocalPlaybackPrefs(
  storage: PreferenceStorageLike | null = getBrowserLocalStorage(),
  userId?: number | null,
): LocalPlaybackPrefs {
  if (!storage) return { ...DEFAULT_LOCAL_PLAYBACK_PREFS };
  try {
    const raw = storage.getItem(scopedPreferenceStorageKey(LOCAL_PLAYBACK_PREFS_KEY, userId));
    if (!raw) return { ...DEFAULT_LOCAL_PLAYBACK_PREFS };
    const parsed = JSON.parse(raw) as Partial<LocalPlaybackPrefs>;
    return normalizeLocalPlaybackPrefs(parsed);
  } catch {
    return { ...DEFAULT_LOCAL_PLAYBACK_PREFS };
  }
}

export function saveLocalPlaybackPrefs(
  patch: Partial<LocalPlaybackPrefs>,
  storage: PreferenceStorageLike | null = getBrowserLocalStorage(),
  userId?: number | null,
): LocalPlaybackPrefs {
  const current = loadLocalPlaybackPrefs(storage, userId);
  const next = normalizeLocalPlaybackPrefs({ ...current, ...patch });
  if (storage) {
    try {
      storage.setItem(
        scopedPreferenceStorageKey(LOCAL_PLAYBACK_PREFS_KEY, userId),
        JSON.stringify(next),
      );
    } catch {
      // Ignore storage quota or private-mode write failures.
    }
  }
  return next;
}

export function clearLegacyLocalPlaybackPrefs(
  storage: PreferenceStorageLike | null = getBrowserLocalStorage(),
): void {
  if (!storage || typeof storage.removeItem !== 'function') return;
  try {
    storage.removeItem(LOCAL_PLAYBACK_PREFS_KEY);
  } catch {
    // Ignore restricted storage environments.
  }
}

