import {
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
  type PointerEvent as ReactPointerEvent,
  type RefObject,
} from 'react';
import type { PlaybackMarker } from '../../lib/api.ts';
import { extractChapterMarkers, findActiveChapter } from '../../lib/bif.ts';
import { watchRangePointerRelease } from '../../lib/playbackTuning.ts';
import type { PlaybackClock } from './playbackClock.ts';
import type { PlayerController } from './playerStore.ts';
import type { ScrubPreviewState } from './types.ts';

export function useChapterMarkers(
  markers: readonly PlaybackMarker[] | undefined,
  playbackClock: PlaybackClock,
) {
  const chapters = useMemo(() => extractChapterMarkers(markers), [markers]);
  const [activeChapter, setActiveChapter] = useState<PlaybackMarker | null>(null);

  // Only update React state when playback crosses into a different chapter.
  useEffect(() => {
    if (chapters.length === 0) {
      setActiveChapter((prev) => (prev === null ? prev : null));
      return;
    }
    const update = (posMs: number) => {
      const next = findActiveChapter(chapters, posMs);
      setActiveChapter((prev) =>
        prev?.start_ms === next?.start_ms && prev?.title === next?.title ? prev : next,
      );
    };
    update(playbackClock.getPositionMs());
    return playbackClock.subscribe(update);
  }, [chapters, playbackClock]);

  return { chapters, activeChapter };
}

export interface UseScrubPreviewOptions {
  controller: PlayerController;
  chapters: readonly PlaybackMarker[];
  effectiveDurationMs: number;
  bifReadyNonce: number;
  resetScrubRef: RefObject<() => void>;
  seekToMs: (targetMs: number) => void;
  onScrubbingChange: (scrubbing: boolean) => void;
}

/**
 * Isolates 60fps scrubber hover preview and pointer-drag state inside
 * `PlayerScrubber` so pointermove frames never re-render `PlayerPageBody` or
 * `PlayerControlsBar`, and caches track width in `ScrubPreviewState` to avoid
 * synchronous layout reads during render.
 */
export function useScrubPreview({
  controller,
  chapters,
  effectiveDurationMs,
  bifReadyNonce,
  resetScrubRef,
  seekToMs,
  onScrubbingChange,
}: UseScrubPreviewOptions) {
  const { scrubTracker, ensureBifLoaded } = controller;
  const scrubberTrackRef = useRef<HTMLDivElement>(null);
  const [scrubPreview, setScrubPreview] = useState<ScrubPreviewState | null>(null);
  const [scrubbingMs, setScrubbingMs] = useState<number | null>(null);

  // Cache track geometry between resizes and coalesce pointermove/scrub updates via rAF.
  const cachedTrackRectRef = useRef<{ left: number; width: number } | null>(null);
  const pendingHoverClientXRef = useRef<number | null>(null);
  const hoverRafIdRef = useRef<number | null>(null);
  const pendingScrubMsRef = useRef<number | null>(null);
  const scrubRafIdRef = useRef<number | null>(null);
  const releaseWatchCleanupRef = useRef<(() => void) | null>(null);

  const stopReleaseWatch = useCallback(() => {
    const stop = releaseWatchCleanupRef.current;
    releaseWatchCleanupRef.current = null;
    stop?.();
  }, []);

  const clearPendingScrubChange = useCallback(() => {
    pendingScrubMsRef.current = null;
    if (scrubRafIdRef.current !== null && typeof cancelAnimationFrame === 'function') {
      cancelAnimationFrame(scrubRafIdRef.current);
      scrubRafIdRef.current = null;
    }
  }, []);

  const clearPendingScrubHover = useCallback(() => {
    pendingHoverClientXRef.current = null;
    cachedTrackRectRef.current = null;
    if (hoverRafIdRef.current !== null && typeof cancelAnimationFrame === 'function') {
      cancelAnimationFrame(hoverRafIdRef.current);
      hoverRafIdRef.current = null;
    }
  }, []);

  resetScrubRef.current = () => {
    stopReleaseWatch();
    clearPendingScrubHover();
    clearPendingScrubChange();
    setScrubbingMs(null);
    setScrubPreview(null);
    onScrubbingChange(false);
  };

  // Refresh active hover thumbnail once a lazy BIF fetch finishes.
  useEffect(() => {
    if (bifReadyNonce === 0) return;
    setScrubPreview((prev) => {
      if (!prev) return prev;
      const thumbUrl = controller.isCurrentPart(prev.ms)
        ? (controller.getBifCache()?.getUrlAtMs(controller.toSourceMs(prev.ms)) ?? null)
        : null;
      return thumbUrl === prev.thumbUrl ? prev : { ...prev, thumbUrl };
    });
  }, [bifReadyNonce, controller]);

  useEffect(() => {
    const invalidateRect = () => {
      cachedTrackRectRef.current = null;
    };
    window.addEventListener('resize', invalidateRect);
    return () => {
      window.removeEventListener('resize', invalidateRect);
      stopReleaseWatch();
      if (hoverRafIdRef.current !== null && typeof cancelAnimationFrame === 'function') {
        cancelAnimationFrame(hoverRafIdRef.current);
        hoverRafIdRef.current = null;
      }
      if (scrubRafIdRef.current !== null && typeof cancelAnimationFrame === 'function') {
        cancelAnimationFrame(scrubRafIdRef.current);
        scrubRafIdRef.current = null;
      }
    };
  }, [stopReleaseWatch]);

  const readCachedTrackRect = useCallback(() => {
    const track = scrubberTrackRef.current;
    if (!track) return null;
    let rect = cachedTrackRectRef.current;
    if (!rect || rect.width <= 0) {
      const measured = track.getBoundingClientRect();
      if (measured.width <= 0) return null;
      rect = { left: measured.left, width: measured.width };
      cachedTrackRectRef.current = rect;
    }
    return rect;
  }, []);

  const applyHoverClientX = useCallback(
    (clientX: number) => {
      const rect = readCachedTrackRect();
      if (!rect) return;
      ensureBifLoaded();
      const ratio = Math.max(0, Math.min(1, (clientX - rect.left) / rect.width));
      const hoverMs = Math.round(ratio * effectiveDurationMs);
      const thumbUrl = controller.isCurrentPart(hoverMs)
        ? (controller.getBifCache()?.getUrlAtMs(controller.toSourceMs(hoverMs)) ?? null)
        : null;
      const hoverChapter = findActiveChapter(chapters, hoverMs);
      setScrubPreview((prev) => {
        if (
          prev &&
          prev.ms === hoverMs &&
          prev.trackWidth === rect.width &&
          prev.thumbUrl === thumbUrl &&
          prev.chapterTitle === hoverChapter?.title &&
          Math.abs(prev.ratio - ratio) < 0.0005
        ) {
          return prev;
        }
        return {
          ms: hoverMs,
          ratio,
          trackWidth: rect.width,
          thumbUrl,
          chapterTitle: hoverChapter?.title,
        };
      });
    },
    [readCachedTrackRect, ensureBifLoaded, effectiveDurationMs, chapters, controller],
  );

  const handleTrackPointerMove = useCallback(
    (clientX: number) => {
      pendingHoverClientXRef.current = clientX;
      if (typeof requestAnimationFrame !== 'function') {
        applyHoverClientX(clientX);
        return;
      }
      if (hoverRafIdRef.current !== null) return;
      hoverRafIdRef.current = requestAnimationFrame(() => {
        hoverRafIdRef.current = null;
        const latestX = pendingHoverClientXRef.current;
        pendingHoverClientXRef.current = null;
        if (latestX !== null) {
          applyHoverClientX(latestX);
        }
      });
    },
    [applyHoverClientX],
  );

  const handleTrackPointerLeave = useCallback(() => {
    clearPendingScrubHover();
    if (!scrubTracker.isDragging()) {
      setScrubPreview(null);
    }
  }, [clearPendingScrubHover, scrubTracker]);

  const commitActiveScrub = useCallback(() => {
    stopReleaseWatch();
    clearPendingScrubChange();
    const targetMs = scrubTracker.commitPointerDrag();
    setScrubbingMs(null);
    onScrubbingChange(false);
    if (targetMs !== null) {
      seekToMs(targetMs);
    }
  }, [stopReleaseWatch, clearPendingScrubChange, seekToMs, scrubTracker, onScrubbingChange]);

  const handlePointerEnd = useCallback(() => {
    commitActiveScrub();
    setScrubPreview(null);
  }, [commitActiveScrub]);

  const handlePointerDown = useCallback(
    (event: ReactPointerEvent<HTMLInputElement>, currentMs: number) => {
      if (event.button !== 0) return;
      ensureBifLoaded();
      scrubTracker.beginPointerDrag(currentMs);
      setScrubbingMs(currentMs);
      onScrubbingChange(true);
      stopReleaseWatch();
      releaseWatchCleanupRef.current = watchRangePointerRelease({
        input: event.currentTarget,
        pointerId: event.pointerId,
        pointerType: event.pointerType,
        onRelease: handlePointerEnd,
      });
    },
    [ensureBifLoaded, scrubTracker, onScrubbingChange, stopReleaseWatch, handlePointerEnd],
  );

  const applyScrubPreviewMs = useCallback(
    (nextMs: number, updateScrubbingState: boolean) => {
      if (updateScrubbingState) {
        setScrubbingMs(nextMs);
      }
      const thumbUrl = controller.isCurrentPart(nextMs)
        ? (controller.getBifCache()?.getUrlAtMs(controller.toSourceMs(nextMs)) ?? null)
        : null;
      const ch = findActiveChapter(chapters, nextMs);
      const isDragging = scrubTracker.isDragging();
      const trackWidth = readCachedTrackRect()?.width ?? 0;
      const ratio = effectiveDurationMs > 0 ? Math.max(0, Math.min(1, nextMs / effectiveDurationMs)) : 0;
      setScrubPreview((prev) => {
        if (!prev && !isDragging) return prev;
        const resolvedWidth = trackWidth || prev?.trackWidth || 0;
        if (
          prev &&
          prev.ms === nextMs &&
          prev.trackWidth === resolvedWidth &&
          prev.thumbUrl === thumbUrl &&
          prev.chapterTitle === ch?.title &&
          Math.abs(prev.ratio - ratio) < 0.0005
        ) {
          return prev;
        }
        return {
          ms: nextMs,
          ratio,
          trackWidth: resolvedWidth,
          thumbUrl,
          chapterTitle: ch?.title,
        };
      });
    },
    [controller, chapters, scrubTracker, readCachedTrackRect, effectiveDurationMs],
  );

  const handleScrubChange = useCallback(
    (nextMs: number) => {
      const immediateTarget = scrubTracker.handleChange(nextMs);
      if (immediateTarget !== null) {
        clearPendingScrubChange();
        seekToMs(immediateTarget);
        applyScrubPreviewMs(nextMs, false);
        return;
      }
      pendingScrubMsRef.current = nextMs;
      if (typeof requestAnimationFrame !== 'function') {
        pendingScrubMsRef.current = null;
        applyScrubPreviewMs(nextMs, true);
        return;
      }
      if (scrubRafIdRef.current !== null) return;
      scrubRafIdRef.current = requestAnimationFrame(() => {
        scrubRafIdRef.current = null;
        const latestMs = pendingScrubMsRef.current;
        pendingScrubMsRef.current = null;
        if (latestMs !== null && scrubTracker.isDragging()) {
          applyScrubPreviewMs(latestMs, true);
        }
      });
    },
    [scrubTracker, clearPendingScrubChange, seekToMs, applyScrubPreviewMs],
  );

  return {
    scrubberTrackRef,
    scrubPreview,
    scrubbingMs,
    handleTrackPointerMove,
    handleTrackPointerLeave,
    handlePointerDown,
    handlePointerEnd,
    commitActiveScrub,
    handleScrubChange,
  };
}
