import {
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
  type Dispatch,
  type RefObject,
  type SetStateAction,
} from 'react';
import type { PlaybackMarker } from '../../lib/api.ts';
import { extractChapterMarkers, findActiveChapter } from '../../lib/bif.ts';
import type { PlayerController } from './playerStore.ts';
import type { ScrubPreviewState } from './types.ts';

export interface UseScrubPreviewOptions {
  controller: PlayerController;
  scrubberTrackRef: RefObject<HTMLDivElement | null>;
  markers: readonly PlaybackMarker[] | undefined;
  effectiveDurationMs: number;
  bifReadyNonce: number;
  setScrubPreview: Dispatch<SetStateAction<ScrubPreviewState | null>>;
  setScrubbingMs: Dispatch<SetStateAction<number | null>>;
  seekToMs: (targetMs: number) => void;
}

export function useScrubPreview({
  controller,
  scrubberTrackRef,
  markers,
  effectiveDurationMs,
  bifReadyNonce,
  setScrubPreview,
  setScrubbingMs,
  seekToMs,
}: UseScrubPreviewOptions) {
  const { playbackClock, scrubTracker, ensureBifLoaded } = controller;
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

  // Refresh active hover thumbnail once a lazy BIF fetch finishes.
  useEffect(() => {
    if (bifReadyNonce === 0) return;
    setScrubPreview((prev) => {
      if (!prev) return prev;
      const thumbUrl = controller.isCurrentPart(prev.ms) ? controller.getBifCache()?.getUrlAtMs(controller.toSourceMs(prev.ms)) ?? null : null;
      return thumbUrl === prev.thumbUrl ? prev : { ...prev, thumbUrl };
    });
  }, [bifReadyNonce, controller, setScrubPreview]);

  // Cache track geometry between resizes and coalesce pointermove hover updates via rAF.
  const cachedTrackRectRef = useRef<{ left: number; width: number } | null>(null);
  const pendingHoverClientXRef = useRef<number | null>(null);
  const hoverRafIdRef = useRef<number | null>(null);

  useEffect(() => {
    const invalidateRect = () => {
      cachedTrackRectRef.current = null;
    };
    window.addEventListener('resize', invalidateRect);
    return () => {
      window.removeEventListener('resize', invalidateRect);
      if (hoverRafIdRef.current !== null && typeof cancelAnimationFrame === 'function') {
        cancelAnimationFrame(hoverRafIdRef.current);
        hoverRafIdRef.current = null;
      }
    };
  }, []);

  const applyHoverClientX = useCallback(
    (clientX: number) => {
      const track = scrubberTrackRef.current;
      if (!track) return;
      let rect = cachedTrackRectRef.current;
      if (!rect || rect.width <= 0) {
        const measured = track.getBoundingClientRect();
        if (measured.width <= 0) return;
        rect = { left: measured.left, width: measured.width };
        cachedTrackRectRef.current = rect;
      }
      ensureBifLoaded();
      const ratio = Math.max(0, Math.min(1, (clientX - rect.left) / rect.width));
      const hoverMs = Math.round(ratio * effectiveDurationMs);
      const thumbUrl = controller.isCurrentPart(hoverMs) ? controller.getBifCache()?.getUrlAtMs(controller.toSourceMs(hoverMs)) ?? null : null;
      const hoverChapter = findActiveChapter(chapters, hoverMs);
      setScrubPreview((prev) => {
        if (
          prev &&
          prev.ms === hoverMs &&
          prev.thumbUrl === thumbUrl &&
          prev.chapterTitle === hoverChapter?.title &&
          Math.abs(prev.ratio - ratio) < 0.0005
        ) {
          return prev;
        }
        return {
          ms: hoverMs,
          ratio,
          thumbUrl,
          chapterTitle: hoverChapter?.title,
        };
      });
    },
    [scrubberTrackRef, ensureBifLoaded, effectiveDurationMs, chapters, controller, setScrubPreview],
  );

  const updateScrubPreviewFromClientX = useCallback(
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

  const clearPendingScrubHover = useCallback(() => {
    pendingHoverClientXRef.current = null;
    cachedTrackRectRef.current = null;
    if (hoverRafIdRef.current !== null && typeof cancelAnimationFrame === 'function') {
      cancelAnimationFrame(hoverRafIdRef.current);
      hoverRafIdRef.current = null;
    }
  }, []);

  const commitActiveScrub = useCallback(() => {
    const targetMs = scrubTracker.commitPointerDrag();
    setScrubbingMs(null);
    if (targetMs !== null) {
      seekToMs(targetMs);
    }
  }, [seekToMs, scrubTracker, setScrubbingMs]);

  const handleScrubChange = useCallback(
    (nextMs: number) => {
      const immediateTarget = scrubTracker.handleChange(nextMs);
      if (immediateTarget !== null) {
        seekToMs(immediateTarget);
      } else {
        setScrubbingMs(nextMs);
      }
      const thumbUrl = controller.isCurrentPart(nextMs) ? controller.getBifCache()?.getUrlAtMs(controller.toSourceMs(nextMs)) ?? null : null;
      const ch = findActiveChapter(chapters, nextMs);
      const isDragging = scrubTracker.isDragging();
      setScrubPreview((prev) => {
        if (!prev && !isDragging) return prev;
        return {
          ms: nextMs,
          ratio: Math.max(0, Math.min(1, nextMs / effectiveDurationMs)),
          thumbUrl,
          chapterTitle: ch?.title,
        };
      });
    },
    [
      scrubTracker,
      seekToMs,
      setScrubbingMs,
      controller,
      chapters,
      setScrubPreview,
      effectiveDurationMs,
    ],
  );

  return {
    chapters,
    activeChapter,
    updateScrubPreviewFromClientX,
    clearPendingScrubHover,
    commitActiveScrub,
    handleScrubChange,
  };
}
