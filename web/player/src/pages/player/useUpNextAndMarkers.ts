import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { useQueryCache } from '@goby/shared/queryCache';
import {
  api,
  safeResolveMediaUrl,
  type ItemSummary,
  type PlaybackMarker,
  type PlaybackSessionResponse,
} from '../../lib/api.ts';
import { shouldShowUpNext } from '../../lib/upNext.ts';
import type { UserPlaybackPrefs } from '../../lib/preferences.ts';
import type { PlaybackClock } from './playbackClock.ts';
import { formatMarkerNounZh } from './playerLabels.ts';
import {
  formatAutoSkipMarkerKey,
  type InitialAutoSkipInfo,
} from './playerState.ts';

function isSameMarker(a: PlaybackMarker | undefined, b: PlaybackMarker | undefined): boolean {
  if (a === b) return true;
  if (!a || !b) return false;
  return a.kind === b.kind && a.start_ms === b.start_ms && a.end_ms === b.end_ms && a.title === b.title;
}

export interface UseUpNextAndMarkersOptions {
  itemId: number;
  session: PlaybackSessionResponse | null;
  initialAutoSkip?: InitialAutoSkipInfo | null;
  nextEpisode: ItemSummary | null;
  loading: boolean;
  error: string;
  playbackClock: PlaybackClock;
  durationMs: number;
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
  initialAutoSkip,
  nextEpisode,
  loading,
  error,
  playbackClock,
  durationMs,
  ended,
  prefs,
  onUpdatePrefs,
  onPlayItem,
  flushDebouncedPrefs,
  sendStopOnce,
  seekToMs,
  onNotify,
}: UseUpNextAndMarkersOptions) {
  const queryCache = useQueryCache();
  const [upNextDismissed, setUpNextDismissed] = useState(false);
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

      // Silently pre-warm next episode metadata in QueryCache in the final 60s
      // so switching to the next episode gets an immediate cache hit.
      if (
        nextEpisode &&
        prefetchedNextIdRef.current !== nextEpisode.id &&
        effectiveDurMs > 0 &&
        effectiveDurMs - posMs <= 60_000
      ) {
        prefetchedNextIdRef.current = nextEpisode.id;
        void queryCache
          .fetch(['item', nextEpisode.id], (signal) => api.getItem(nextEpisode.id, signal), {
            staleTimeMs: 60_000,
          })
          .catch(() => undefined);
      }
    };

    evaluate(playbackClock.getPositionMs());
    return playbackClock.subscribe(evaluate);
  }, [
    playbackClock,
    queryCache,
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

  // Record an intro/recap marker skipped pre-attach by PlayerController so it never
  // triggers a duplicate seek while still offering the undo toast.
  useEffect(() => {
    if (!initialAutoSkip || loading || error) return;
    if (autoSkippedMarkersRef.current.has(initialAutoSkip.key)) return;
    autoSkippedMarkersRef.current.add(initialAutoSkip.key);
    const label = formatMarkerNounZh(initialAutoSkip.marker);
    setUndoAutoSkip({ label, fromMs: initialAutoSkip.fromMs });
    if (undoTimerRef.current !== null) {
      window.clearTimeout(undoTimerRef.current);
    }
    undoTimerRef.current = window.setTimeout(() => {
      undoTimerRef.current = null;
      setUndoAutoSkip(null);
    }, 5_000);
    onNotify(`已自动跳过${label}`);
  }, [initialAutoSkip, loading, error, onNotify]);

  // Honor user auto-skip Intro / Recap / Credits preferences at most once per marker interval.
  useEffect(() => {
    if (!activeMarker || loading || error) return;
    const shouldSkipIntro =
      (activeMarker.kind === 'intro' || activeMarker.kind === 'recap') && prefs.auto_skip_intro;
    const shouldSkipCredits =
      activeMarker.kind === 'credits' && prefs.auto_skip_credits && !upNextVisible;
    if (!shouldSkipIntro && !shouldSkipCredits) return;
    const key = formatAutoSkipMarkerKey(activeMarker);
    if (autoSkippedMarkersRef.current.has(key)) return;
    autoSkippedMarkersRef.current.add(key);
    const label = formatMarkerNounZh(activeMarker);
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
    onNotify(`已自动跳过${label}`);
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

  const nextEpisodeThumbUrl = useMemo(
    () => safeResolveMediaUrl(api, nextEpisode?.backdrop_url || nextEpisode?.poster_url) ?? '',
    [nextEpisode?.backdrop_url, nextEpisode?.poster_url],
  );

  return {
    upNextVisible,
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
