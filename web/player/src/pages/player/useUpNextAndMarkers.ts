import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { api, type ItemSummary, type PlaybackMarker, type PlaybackSessionResponse } from '../../lib/api.ts';
import {
  DEFAULT_UP_NEXT_COUNTDOWN_SEC,
  shouldShowUpNext,
  shouldTickUpNextCountdown,
} from '../../lib/upNext.ts';
import type { UserPlaybackPrefs } from '../../lib/preferences.ts';
import type { PlaybackClock } from './playbackClock.ts';

function isSameMarker(a: PlaybackMarker | undefined, b: PlaybackMarker | undefined): boolean {
  if (a === b) return true;
  if (!a || !b) return false;
  return a.kind === b.kind && a.start_ms === b.start_ms && a.end_ms === b.end_ms && a.title === b.title;
}

export interface UseUpNextAndMarkersOptions {
  itemId: number;
  session: PlaybackSessionResponse | null;
  nextEpisode: ItemSummary | null;
  loading: boolean;
  error: string;
  playbackClock: PlaybackClock;
  durationMs: number;
  paused: boolean;
  ended: boolean;
  prefs: UserPlaybackPrefs;
  onUpdatePrefs?: (patch: Partial<UserPlaybackPrefs>) => Promise<void>;
  onPlayItem?: (itemId: number, restart?: boolean, assetId?: number) => void;
  flushDebouncedPrefs: () => void;
  sendStopOnce: () => void;
  seekToMs: (targetMs: number) => void;
  onNotify: (message: string) => void;
}

export interface AutoSkipUndoState {
  readonly label: string;
  readonly fromMs: number;
}

export function useUpNextAndMarkers({
  itemId,
  session,
  nextEpisode,
  loading,
  error,
  playbackClock,
  durationMs,
  paused,
  ended,
  prefs,
  onUpdatePrefs,
  onPlayItem,
  flushDebouncedPrefs,
  sendStopOnce,
  seekToMs,
  onNotify,
}: UseUpNextAndMarkersOptions) {
  const [upNextDismissed, setUpNextDismissed] = useState(false);
  const [upNextCountdown, setUpNextCountdown] = useState<number>(DEFAULT_UP_NEXT_COUNTDOWN_SEC);
  const [autoPlayNext, setAutoPlayNext] = useState<boolean>(prefs.auto_play_next);
  const [upNextVisible, setUpNextVisible] = useState(false);
  const [activeMarker, setActiveMarker] = useState<PlaybackMarker | undefined>(undefined);
  const [undoAutoSkip, setUndoAutoSkip] = useState<AutoSkipUndoState | null>(null);
  const autoSkippedMarkersRef = useRef<Set<string>>(new Set());
  const undoTimerRef = useRef<number | null>(null);
  const prefetchedNextIdRef = useRef<number | null>(null);

  useEffect(() => {
    setAutoPlayNext(prefs.auto_play_next);
  }, [prefs.auto_play_next]);

  useEffect(() => {
    setUpNextDismissed(false);
    setUpNextCountdown(DEFAULT_UP_NEXT_COUNTDOWN_SEC);
    setUpNextVisible(false);
    setActiveMarker(undefined);
    setUndoAutoSkip(null);
    if (undoTimerRef.current !== null) {
      window.clearTimeout(undoTimerRef.current);
      undoTimerRef.current = null;
    }
    autoSkippedMarkersRef.current.clear();
    prefetchedNextIdRef.current = null;
  }, [itemId]);

  useEffect(() => {
    return () => {
      if (undoTimerRef.current !== null) {
        window.clearTimeout(undoTimerRef.current);
        undoTimerRef.current = null;
      }
    };
  }, []);

  const handlePlayNextEpisode = useCallback(() => {
    if (!nextEpisode || !onPlayItem) return;
    flushDebouncedPrefs();
    sendStopOnce();
    onPlayItem(nextEpisode.id, false);
  }, [nextEpisode, onPlayItem, flushDebouncedPrefs, sendStopOnce]);

  const creditsMarker = useMemo(
    () => session?.markers.find((m) => m.kind === 'credits'),
    [session?.markers],
  );

  // Subscribe to PlaybackClock and only commit React state when upNextVisible
  // or activeMarker actually crosses a boundary (a handful of times per video).
  useEffect(() => {
    const canShowUpNext = Boolean(nextEpisode && onPlayItem && !upNextDismissed && !loading && !error);
    const effectiveDurMs = durationMs || session?.duration_ms || 0;
    const markers = session?.markers;

    const evaluate = (posMs: number) => {
      const nextVisible =
        canShowUpNext &&
        shouldShowUpNext({
          positionMs: posMs,
          durationMs: effectiveDurMs,
          ended,
          creditsStartMs: creditsMarker?.start_ms,
        });
      setUpNextVisible((prev) => (prev === nextVisible ? prev : nextVisible));

      const nextMarker = markers?.find(
        (m) =>
          (m.kind === 'intro' || m.kind === 'recap' || m.kind === 'credits') &&
          posMs >= m.start_ms &&
          posMs < m.end_ms - 1000,
      );
      setActiveMarker((prev) => (isSameMarker(prev, nextMarker) ? prev : nextMarker));

      // Silently pre-warm next episode metadata in the final 60s so transitions feel instant.
      if (
        nextEpisode &&
        prefetchedNextIdRef.current !== nextEpisode.id &&
        effectiveDurMs > 0 &&
        effectiveDurMs - posMs <= 60_000
      ) {
        prefetchedNextIdRef.current = nextEpisode.id;
        void api.getItem(nextEpisode.id).catch(() => undefined);
      }
    };

    evaluate(playbackClock.getPositionMs());
    return playbackClock.subscribe(evaluate);
  }, [
    playbackClock,
    nextEpisode,
    onPlayItem,
    upNextDismissed,
    loading,
    error,
    durationMs,
    session?.duration_ms,
    session?.markers,
    ended,
    creditsMarker,
  ]);

  // Reset Up Next countdown only when card hides or auto-play is disabled.
  useEffect(() => {
    if (!upNextVisible || !autoPlayNext) {
      setUpNextCountdown(DEFAULT_UP_NEXT_COUNTDOWN_SEC);
    }
  }, [upNextVisible, autoPlayNext]);

  // Tick Up Next countdown only while playing (or after video ended); pause cleanly when user pauses!
  const upNextShouldTick = shouldTickUpNextCountdown({
    visible: upNextVisible,
    autoPlayNext,
    paused,
    ended,
  });

  useEffect(() => {
    if (!upNextShouldTick) return undefined;
    const timer = window.setInterval(() => {
      setUpNextCountdown((prev) => (prev > 0 ? prev - 1 : 0));
    }, 1000);
    return () => window.clearInterval(timer);
  }, [upNextShouldTick]);

  useEffect(() => {
    if (upNextShouldTick && upNextCountdown === 0) {
      handlePlayNextEpisode();
    }
  }, [upNextShouldTick, upNextCountdown, handlePlayNextEpisode]);

  // Honor user auto-skip Intro / Recap / Credits preferences at most once per marker interval.
  useEffect(() => {
    if (!activeMarker || loading || error) return;
    const shouldSkipIntro =
      (activeMarker.kind === 'intro' || activeMarker.kind === 'recap') && prefs.auto_skip_intro;
    const shouldSkipCredits =
      activeMarker.kind === 'credits' && prefs.auto_skip_credits && !upNextVisible;
    if (!shouldSkipIntro && !shouldSkipCredits) return;
    const key = `${activeMarker.kind}:${activeMarker.start_ms}:${activeMarker.end_ms}`;
    if (autoSkippedMarkersRef.current.has(key)) return;
    autoSkippedMarkersRef.current.add(key);
    const label =
      activeMarker.title ||
      (activeMarker.kind === 'credits'
        ? 'Credits'
        : activeMarker.kind === 'recap'
          ? 'Recap'
          : 'Intro');
    const fromMs = playbackClock.getPositionMs();
    seekToMs(activeMarker.end_ms);
    setUndoAutoSkip({ label, fromMs });
    if (undoTimerRef.current !== null) {
      window.clearTimeout(undoTimerRef.current);
    }
    undoTimerRef.current = window.setTimeout(() => {
      undoTimerRef.current = null;
      setUndoAutoSkip(null);
    }, 5_000);
    onNotify(`Auto-skipped ${label}`);
  }, [
    activeMarker,
    loading,
    error,
    prefs.auto_skip_intro,
    prefs.auto_skip_credits,
    upNextVisible,
    playbackClock,
    seekToMs,
    onNotify,
  ]);

  const handleUndoAutoSkip = useCallback(() => {
    if (!undoAutoSkip) return;
    if (undoTimerRef.current !== null) {
      window.clearTimeout(undoTimerRef.current);
      undoTimerRef.current = null;
    }
    seekToMs(undoAutoSkip.fromMs);
    setUndoAutoSkip(null);
  }, [undoAutoSkip, seekToMs]);

  const handleToggleAutoPlayNext = useCallback(
    (next: boolean) => {
      setAutoPlayNext(next);
      if (onUpdatePrefs) {
        void onUpdatePrefs({ auto_play_next: next }).catch(() => undefined);
      }
    },
    [onUpdatePrefs],
  );

  const nextEpisodeThumbUrl = useMemo(() => {
    const raw = nextEpisode?.backdrop_url || nextEpisode?.poster_url || '';
    if (!raw) return '';
    try {
      return api.resolveMediaUrl(raw);
    } catch {
      return '';
    }
  }, [nextEpisode?.backdrop_url, nextEpisode?.poster_url]);

  const upNextProgressPct = Math.max(
    0,
    Math.min(100, (upNextCountdown / DEFAULT_UP_NEXT_COUNTDOWN_SEC) * 100),
  );

  return {
    upNextVisible,
    upNextCountdown,
    upNextProgressPct,
    autoPlayNext,
    nextEpisodeThumbUrl,
    activeMarker,
    undoAutoSkip,
    handleUndoAutoSkip,
    dismissUpNext: useCallback(() => setUpNextDismissed(true), []),
    handlePlayNextEpisode,
    handleToggleAutoPlayNext,
  };
}
