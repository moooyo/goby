import { useCallback, useEffect, useMemo, useRef, useState, type CSSProperties } from 'react';
import type { SubtitleStyle, UserPlaybackPrefs } from '../../lib/preferences.ts';
import { INLINE_PREFS_DEBOUNCE_MS } from './types.ts';

export interface UseSubtitlePrefsOptions {
  prefs: UserPlaybackPrefs;
  onUpdatePrefs?: (patch: Partial<UserPlaybackPrefs>) => Promise<void> | void;
}

export function useSubtitlePrefs({ prefs, onUpdatePrefs }: UseSubtitlePrefsOptions) {
  const [subStyle, setSubStyle] = useState<SubtitleStyle>(prefs.subtitle_style);
  const [subFontScale, setSubFontScale] = useState<number>(prefs.subtitle_font_scale);
  const [subBgOpacity, setSubBgOpacity] = useState<number>(prefs.subtitle_bg_opacity);
  const [subBottomOffset, setSubBottomOffset] = useState<number>(prefs.subtitle_bottom_offset);
  const [subBrightness, setSubBrightness] = useState<number>(prefs.subtitle_brightness);

  const prefsDebounceTimerRef = useRef<number | null>(null);
  const pendingPrefsPatchRef = useRef<Partial<UserPlaybackPrefs>>({});
  const saveSeqRef = useRef(0);
  const settledSeqRef = useRef(0);
  const onUpdatePrefsRef = useRef(onUpdatePrefs);
  onUpdatePrefsRef.current = onUpdatePrefs;

  useEffect(() => {
    const hasPendingEdits =
      prefsDebounceTimerRef.current !== null ||
      Object.keys(pendingPrefsPatchRef.current).length > 0 ||
      settledSeqRef.current < saveSeqRef.current;
    if (hasPendingEdits) {
      return;
    }
    setSubStyle(prefs.subtitle_style);
    setSubFontScale(prefs.subtitle_font_scale);
    setSubBgOpacity(prefs.subtitle_bg_opacity);
    setSubBottomOffset(prefs.subtitle_bottom_offset);
    setSubBrightness(prefs.subtitle_brightness);
  }, [
    prefs.subtitle_style,
    prefs.subtitle_font_scale,
    prefs.subtitle_bg_opacity,
    prefs.subtitle_bottom_offset,
    prefs.subtitle_brightness,
  ]);

  const flushDebouncedPrefs = useCallback(() => {
    if (prefsDebounceTimerRef.current !== null) {
      window.clearTimeout(prefsDebounceTimerRef.current);
      prefsDebounceTimerRef.current = null;
    }
    const patch = pendingPrefsPatchRef.current;
    if (Object.keys(patch).length === 0) return;
    pendingPrefsPatchRef.current = {};
    if (onUpdatePrefsRef.current) {
      const seq = ++saveSeqRef.current;
      void Promise.resolve(onUpdatePrefsRef.current(patch))
        .catch(() => undefined)
        .finally(() => {
          if (seq > settledSeqRef.current) {
            settledSeqRef.current = seq;
          }
        });
    }
  }, []);

  const scheduleDebouncedPrefsPatch = useCallback(
    (patch: Partial<UserPlaybackPrefs>) => {
      pendingPrefsPatchRef.current = { ...pendingPrefsPatchRef.current, ...patch };
      if (prefsDebounceTimerRef.current !== null) {
        window.clearTimeout(prefsDebounceTimerRef.current);
      }
      prefsDebounceTimerRef.current = window.setTimeout(() => {
        flushDebouncedPrefs();
      }, INLINE_PREFS_DEBOUNCE_MS);
    },
    [flushDebouncedPrefs],
  );

  const handleInlineSubStyle = useCallback(
    (next: SubtitleStyle) => {
      setSubStyle(next);
      scheduleDebouncedPrefsPatch({ subtitle_style: next });
    },
    [scheduleDebouncedPrefsPatch],
  );

  const handleInlineSubFontScale = useCallback(
    (next: number) => {
      setSubFontScale(next);
      scheduleDebouncedPrefsPatch({ subtitle_font_scale: next });
    },
    [scheduleDebouncedPrefsPatch],
  );

  const handleInlineSubBgOpacity = useCallback(
    (next: number) => {
      setSubBgOpacity(next);
      scheduleDebouncedPrefsPatch({ subtitle_bg_opacity: next });
    },
    [scheduleDebouncedPrefsPatch],
  );

  const handleInlineSubBottomOffset = useCallback(
    (next: number) => {
      setSubBottomOffset(next);
      scheduleDebouncedPrefsPatch({ subtitle_bottom_offset: next });
    },
    [scheduleDebouncedPrefsPatch],
  );

  const handleInlineSubBrightness = useCallback(
    (next: number) => {
      setSubBrightness(next);
      scheduleDebouncedPrefsPatch({ subtitle_brightness: next });
    },
    [scheduleDebouncedPrefsPatch],
  );

  useEffect(() => {
    return () => {
      if (prefsDebounceTimerRef.current !== null) {
        window.clearTimeout(prefsDebounceTimerRef.current);
        prefsDebounceTimerRef.current = null;
      }
    };
  }, []);

  const playerStageStyle = useMemo(
    () =>
      ({
        '--goby-sub-scale': String(subFontScale),
        '--goby-sub-bg-alpha': String(subBgOpacity),
        '--goby-sub-bottom': `${subBottomOffset}%`,
        '--goby-sub-brightness': String(subBrightness),
      }) as CSSProperties,
    [subFontScale, subBgOpacity, subBottomOffset, subBrightness],
  );

  return {
    subStyle,
    subFontScale,
    subBgOpacity,
    subBottomOffset,
    subBrightness,
    flushDebouncedPrefs,
    handleInlineSubStyle,
    handleInlineSubFontScale,
    handleInlineSubBgOpacity,
    handleInlineSubBottomOffset,
    handleInlineSubBrightness,
    playerStageStyle,
  };
}
