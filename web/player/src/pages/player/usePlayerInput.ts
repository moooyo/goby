import {
  useCallback,
  useEffect,
  useRef,
  type Dispatch,
  type MouseEvent as ReactMouseEvent,
  type MutableRefObject,
  type PointerEvent as ReactPointerEvent,
  type RefObject,
  type SetStateAction,
} from 'react';
import type { ItemSummary, MarkerDTO } from '../../lib/api.ts';
import { formatTimestampMs } from '../../lib/format.ts';
import { stepPlaybackSpeed } from '../../lib/upNext.ts';
import { formatSubtitleOffsetMs } from '../../lib/preferences.ts';
import {
  digitKeyToSeekMs,
  resolveModalShortcutAction,
  shouldIgnorePlayerShortcut,
} from '../../lib/playerShortcuts.ts';
import {
  LONG_PRESS_MOVE_TOLERANCE_PX,
  LONG_PRESS_SPEED_DELAY_MS,
  resolveLongPressBoostRate,
} from '../../lib/videoFit.ts';
import type { IconName } from '../../components/Icons';
import { DOUBLE_CLICK_DELAY_MS, DOUBLE_TAP_WINDOW_MS } from './types.ts';

export interface UsePlayerInputOptions {
  subTuneAnchorRef: RefObject<HTMLDivElement | null>;
  showShortcuts: boolean;
  setShowShortcuts: Dispatch<SetStateAction<boolean>>;
  showStats: boolean;
  setShowStats: Dispatch<SetStateAction<boolean>>;
  showEpisodes: boolean;
  setShowEpisodes: Dispatch<SetStateAction<boolean>>;
  hasEpisodes: boolean;
  showSubTune: boolean;
  setShowSubTune: Dispatch<SetStateAction<boolean>>;
  showMobileSheet: boolean;
  setShowMobileSheet: Dispatch<SetStateAction<boolean>>;
  subtitleOffsetMs: number;
  setSubtitleOffsetMs: Dispatch<SetStateAction<number>>;
  effectiveDurationMs: number;
  volumeRef: MutableRefObject<number>;
  mutedRef: MutableRefObject<boolean>;
  playbackRateRef: MutableRefObject<number>;
  pipSupported: boolean;
  activeMarker: MarkerDTO | undefined;
  upNextVisible?: boolean;
  nextEpisode: ItemSummary | null;
  hasOnPlayItem: boolean;
  handleExit: () => void;
  wakeChrome: () => void;
  toggleChromeIdleOnTap: () => void;
  flashHud: (label: string, icon?: IconName) => void;
  togglePlayPause: (showHud?: boolean) => void;
  seekByMs: (deltaMs: number, showHud?: boolean) => void;
  seekToMs: (targetMs: number) => void;
  updateVolume: (nextVol: number, showHud?: boolean) => void;
  updatePlaybackRate: (nextRate: number, showHud?: boolean) => void;
  toggleMute: (showHud?: boolean) => void;
  toggleNightAudio: () => void;
  cycleSubtitles: () => void;
  toggleFullscreen: () => void;
  togglePip: () => void;
  cycleVideoFit: () => void;
  onTemporarySpeedChange: (boostRate: number | null) => void;
  isVideoPaused: () => boolean;
  triggerSkipActiveMarker: () => void;
  handlePlayNextEpisode: () => void;
}

export function usePlayerInput({
  subTuneAnchorRef,
  showShortcuts,
  setShowShortcuts,
  showStats,
  setShowStats,
  showEpisodes,
  setShowEpisodes,
  hasEpisodes,
  showSubTune,
  setShowSubTune,
  showMobileSheet,
  setShowMobileSheet,
  subtitleOffsetMs,
  setSubtitleOffsetMs,
  effectiveDurationMs,
  volumeRef,
  mutedRef,
  playbackRateRef,
  pipSupported,
  activeMarker,
  upNextVisible = false,
  nextEpisode,
  hasOnPlayItem,
  handleExit,
  wakeChrome,
  toggleChromeIdleOnTap,
  flashHud,
  togglePlayPause,
  seekByMs,
  seekToMs,
  updateVolume,
  updatePlaybackRate,
  toggleMute,
  toggleNightAudio,
  cycleSubtitles,
  toggleFullscreen,
  togglePip,
  cycleVideoFit,
  onTemporarySpeedChange,
  isVideoPaused,
  triggerSkipActiveMarker,
  handlePlayNextEpisode,
}: UsePlayerInputOptions) {
  const clickTimerRef = useRef<number | null>(null);
  const lastPointerTypeRef = useRef<string>('mouse');
  const lastTapRef = useRef<{ time: number; zone: 'left' | 'center' | 'right'; streak: number } | null>(null);
  const tapTimerRef = useRef<number | null>(null);
  const longPressTimerRef = useRef<number | null>(null);
  const longPressOriginRef = useRef<{ x: number; y: number } | null>(null);
  const longPressActiveRef = useRef<boolean>(false);
  const suppressNextClickRef = useRef<boolean>(false);
  const subtitleOffsetMsRef = useRef<number>(subtitleOffsetMs);
  subtitleOffsetMsRef.current = subtitleOffsetMs;

  const endLongPressBoost = useCallback(() => {
    if (longPressTimerRef.current !== null) {
      window.clearTimeout(longPressTimerRef.current);
      longPressTimerRef.current = null;
    }
    longPressOriginRef.current = null;
    if (longPressActiveRef.current) {
      longPressActiveRef.current = false;
      onTemporarySpeedChange(null);
    }
  }, [onTemporarySpeedChange]);

  // Clear click/tap/long-press gesture timers on unmount or window blur.
  useEffect(() => {
    const onWindowBlur = () => endLongPressBoost();
    window.addEventListener('blur', onWindowBlur);
    return () => {
      window.removeEventListener('blur', onWindowBlur);
      if (clickTimerRef.current !== null) {
        window.clearTimeout(clickTimerRef.current);
        clickTimerRef.current = null;
      }
      if (tapTimerRef.current !== null) {
        window.clearTimeout(tapTimerRef.current);
        tapTimerRef.current = null;
      }
      endLongPressBoost();
    };
  }, [endLongPressBoost]);

  // Keyboard shortcuts while player is mounted.
  useEffect(() => {
    const onKeyDown = (event: KeyboardEvent) => {
      if (
        shouldIgnorePlayerShortcut({
          key: event.key,
          metaKey: event.metaKey,
          ctrlKey: event.ctrlKey,
          altKey: event.altKey,
          target: event.target as HTMLElement | null,
        })
      ) {
        return;
      }

      const modalAction = resolveModalShortcutAction({
        key: event.key,
        showShortcuts,
        showMobileSheet,
        showEpisodes,
      });
      if (modalAction === 'close_modal') {
        event.preventDefault();
        if (showShortcuts) {
          setShowShortcuts(false);
        } else if (showMobileSheet) {
          setShowMobileSheet(false);
        } else if (showEpisodes) {
          setShowEpisodes(false);
        }
        return;
      }
      if (modalAction === 'toggle_shortcuts') {
        event.preventDefault();
        setShowShortcuts(false);
        return;
      }
      if (modalAction === 'block') {
        return;
      }

      if (event.key === 'Escape') {
        event.preventDefault();
        if (showSubTune) {
          setShowSubTune(false);
          return;
        }
        if (showEpisodes) {
          setShowEpisodes(false);
          return;
        }
        if (showStats) {
          setShowStats(false);
          return;
        }
        handleExit();
        return;
      }

      wakeChrome();

      const digitTarget = digitKeyToSeekMs(event.key, effectiveDurationMs);
      if (digitTarget !== null) {
        event.preventDefault();
        seekToMs(digitTarget);
        flashHud(`${Number.parseInt(event.key, 10) * 10}% · ${formatTimestampMs(digitTarget)}`);
        return;
      }

      switch (event.key) {
        case ' ':
        case 'k':
        case 'K':
          event.preventDefault();
          togglePlayPause(true);
          break;
        case '[': {
          event.preventDefault();
          const next = Math.max(-30_000, subtitleOffsetMsRef.current - 100);
          subtitleOffsetMsRef.current = next;
          setSubtitleOffsetMs(next);
          flashHud(`Subtitles ${formatSubtitleOffsetMs(next)}`, 'subtitles');
          break;
        }
        case ']': {
          event.preventDefault();
          const next = Math.min(30_000, subtitleOffsetMsRef.current + 100);
          subtitleOffsetMsRef.current = next;
          setSubtitleOffsetMs(next);
          flashHud(`Subtitles ${formatSubtitleOffsetMs(next)}`, 'subtitles');
          break;
        }
        case 'ArrowLeft':
        case 'j':
        case 'J':
          event.preventDefault();
          seekByMs(-10_000, true);
          break;
        case 'ArrowRight':
        case 'l':
        case 'L':
          event.preventDefault();
          seekByMs(10_000, true);
          break;
        case 'ArrowUp':
          event.preventDefault();
          updateVolume((mutedRef.current ? 0 : volumeRef.current) + 0.05, true);
          break;
        case 'ArrowDown':
          event.preventDefault();
          updateVolume((mutedRef.current ? 0 : volumeRef.current) - 0.05, true);
          break;
        case '<':
          event.preventDefault();
          updatePlaybackRate(stepPlaybackSpeed(playbackRateRef.current, -1), true);
          break;
        case '>':
          event.preventDefault();
          updatePlaybackRate(stepPlaybackSpeed(playbackRateRef.current, 1), true);
          break;
        case 'm':
        case 'M':
          event.preventDefault();
          toggleMute(true);
          break;
        case 'a':
        case 'A':
          event.preventDefault();
          toggleNightAudio();
          break;
        case 'c':
        case 'C':
          event.preventDefault();
          cycleSubtitles();
          break;
        case 'f':
        case 'F':
          event.preventDefault();
          toggleFullscreen();
          break;
        case 'p':
        case 'P':
          if (pipSupported) {
            event.preventDefault();
            togglePip();
          }
          break;
        case ',':
          if (isVideoPaused()) {
            event.preventDefault();
            seekByMs(-42, false);
            flashHud('Frame -1', 'restart');
          }
          break;
        case '.':
          if (isVideoPaused()) {
            event.preventDefault();
            seekByMs(42, false);
            flashHud('Frame +1', 'skipForward');
          }
          break;
        case 's':
        case 'S':
          if (activeMarker && !(upNextVisible && activeMarker.kind === 'credits')) {
            event.preventDefault();
            triggerSkipActiveMarker();
          }
          break;
        case 'n':
        case 'N':
          if (nextEpisode && hasOnPlayItem) {
            event.preventDefault();
            handlePlayNextEpisode();
          }
          break;
        case 'e':
        case 'E':
          if (hasEpisodes) {
            event.preventDefault();
            setShowEpisodes((v) => !v);
          }
          break;
        case 'z':
        case 'Z':
          event.preventDefault();
          cycleVideoFit();
          break;
        case 'i':
        case 'I':
          event.preventDefault();
          setShowStats((v) => !v);
          break;
        case '?':
          event.preventDefault();
          setShowShortcuts((v) => !v);
          break;
      }
    };
    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  }, [
    showShortcuts,
    setShowShortcuts,
    showStats,
    setShowStats,
    showEpisodes,
    setShowEpisodes,
    hasEpisodes,
    showSubTune,
    setShowSubTune,
    showMobileSheet,
    setShowMobileSheet,
    setSubtitleOffsetMs,
    handleExit,
    wakeChrome,
    effectiveDurationMs,
    seekToMs,
    flashHud,
    togglePlayPause,
    seekByMs,
    updateVolume,
    volumeRef,
    mutedRef,
    updatePlaybackRate,
    playbackRateRef,
    toggleMute,
    toggleNightAudio,
    cycleSubtitles,
    toggleFullscreen,
    pipSupported,
    togglePip,
    cycleVideoFit,
    activeMarker,
    upNextVisible,
    isVideoPaused,
    triggerSkipActiveMarker,
    nextEpisode,
    hasOnPlayItem,
    handlePlayNextEpisode,
  ]);

  // Close the Subtitle Sync popover when clicking elsewhere in the topbar or control bar
  // (while keeping it open when clicking the video viewport so users can pause/resume while syncing).
  useEffect(() => {
    if (!showSubTune) return;
    const onPointerDown = (event: PointerEvent) => {
      const target = event.target as HTMLElement | null;
      if (!target) return;
      if (subTuneAnchorRef.current?.contains(target)) return;
      if (target.closest('.player-topbar, .player-controls')) {
        setShowSubTune(false);
      }
    };
    document.addEventListener('pointerdown', onPointerDown);
    return () => document.removeEventListener('pointerdown', onPointerDown);
  }, [showSubTune, subTuneAnchorRef, setShowSubTune]);

  const handleVideoPointerDown = useCallback(
    (event: ReactPointerEvent<HTMLVideoElement>) => {
      lastPointerTypeRef.current = event.pointerType || 'mouse';
      if (event.button !== 0 || showShortcuts || showMobileSheet) return;
      if (isVideoPaused()) return;

      endLongPressBoost();
      longPressOriginRef.current = { x: event.clientX, y: event.clientY };
      longPressTimerRef.current = window.setTimeout(() => {
        longPressTimerRef.current = null;
        if (isVideoPaused()) return;
        longPressActiveRef.current = true;
        suppressNextClickRef.current = true;
        onTemporarySpeedChange(resolveLongPressBoostRate(playbackRateRef.current));
      }, LONG_PRESS_SPEED_DELAY_MS);
    },
    [showShortcuts, showMobileSheet, isVideoPaused, endLongPressBoost, onTemporarySpeedChange, playbackRateRef],
  );

  const handleVideoPointerMove = useCallback(
    (event: ReactPointerEvent<HTMLVideoElement>) => {
      const origin = longPressOriginRef.current;
      if (!origin || longPressActiveRef.current) return;
      const dx = event.clientX - origin.x;
      const dy = event.clientY - origin.y;
      if (Math.hypot(dx, dy) > LONG_PRESS_MOVE_TOLERANCE_PX) {
        endLongPressBoost();
      }
    },
    [endLongPressBoost],
  );

  const handleVideoPointerUpOrCancel = useCallback(() => {
    endLongPressBoost();
  }, [endLongPressBoost]);

  const handleVideoClick = useCallback(
    (event: ReactMouseEvent<HTMLVideoElement>) => {
      if (suppressNextClickRef.current) {
        suppressNextClickRef.current = false;
        return;
      }
      const pointerType = lastPointerTypeRef.current;

      if (pointerType === 'touch') {
        const rect = event.currentTarget.getBoundingClientRect();
        const ratio = rect.width > 0 ? (event.clientX - rect.left) / rect.width : 0.5;
        const zone: 'left' | 'center' | 'right' =
          ratio < 0.33 ? 'left' : ratio > 0.67 ? 'right' : 'center';
        const now = Date.now();
        const prev = lastTapRef.current;

        if (prev && now - prev.time <= DOUBLE_TAP_WINDOW_MS && prev.zone === zone) {
          if (tapTimerRef.current !== null) {
            window.clearTimeout(tapTimerRef.current);
            tapTimerRef.current = null;
          }
          if (zone === 'left' || zone === 'right') {
            // Support cumulative multi-tap seek (-10s, -20s, -30s / +10s, +20s, +30s).
            const nextStreak = prev.streak + 1;
            lastTapRef.current = { time: now, zone, streak: nextStreak };
            const deltaMs = zone === 'left' ? -10_000 : 10_000;
            seekByMs(deltaMs, false);
            const totalSec = nextStreak * 10;
            flashHud(
              zone === 'left' ? `-${totalSec}s` : `+${totalSec}s`,
              zone === 'left' ? 'restart' : 'skipForward',
            );
            tapTimerRef.current = window.setTimeout(() => {
              tapTimerRef.current = null;
              lastTapRef.current = null;
            }, DOUBLE_TAP_WINDOW_MS + 120);
          } else {
            lastTapRef.current = null;
            togglePlayPause(true);
          }
          return;
        }

        lastTapRef.current = { time: now, zone, streak: 0 };
        if (tapTimerRef.current !== null) {
          window.clearTimeout(tapTimerRef.current);
        }
        tapTimerRef.current = window.setTimeout(() => {
          tapTimerRef.current = null;
          lastTapRef.current = null;
          toggleChromeIdleOnTap();
        }, DOUBLE_TAP_WINDOW_MS);
        return;
      }

      // Mouse / pen: single click toggles play/pause; double-click toggles fullscreen cleanly.
      wakeChrome();
      if (event.detail >= 2) {
        if (clickTimerRef.current !== null) {
          window.clearTimeout(clickTimerRef.current);
          clickTimerRef.current = null;
        }
        toggleFullscreen();
        return;
      }

      if (clickTimerRef.current !== null) {
        window.clearTimeout(clickTimerRef.current);
      }
      clickTimerRef.current = window.setTimeout(() => {
        clickTimerRef.current = null;
        togglePlayPause(true);
      }, DOUBLE_CLICK_DELAY_MS);
    },
    [seekByMs, flashHud, togglePlayPause, toggleFullscreen, wakeChrome, toggleChromeIdleOnTap],
  );

  return {
    handleVideoPointerDown,
    handleVideoPointerMove,
    handleVideoPointerUpOrCancel,
    handleVideoClick,
  };
}
