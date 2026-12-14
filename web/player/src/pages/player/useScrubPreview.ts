import {
  useCallback,
  useEffect,
  useMemo,
  type Dispatch,
  type MutableRefObject,
  type RefObject,
  type SetStateAction,
} from 'react';
import type { MarkerDTO } from '../../lib/api.ts';
import {
  extractChapterMarkers,
  findActiveChapter,
  type BifThumbnailCache,
} from '../../lib/bif.ts';
import type { ScrubCommitTracker } from '../../lib/playbackTuning.ts';
import type { ScrubPreviewState } from './types.ts';

export interface UseScrubPreviewOptions {
  scrubberTrackRef: RefObject<HTMLDivElement | null>;
  markers: readonly MarkerDTO[] | undefined;
  positionMs: number;
  effectiveDurationMs: number;
  bifReadyNonce: number;
  bifCacheRef: MutableRefObject<BifThumbnailCache | null>;
  scrubTrackerRef: MutableRefObject<ScrubCommitTracker>;
  scrubPreview: ScrubPreviewState | null;
  setScrubPreview: Dispatch<SetStateAction<ScrubPreviewState | null>>;
  setScrubbingMs: Dispatch<SetStateAction<number | null>>;
  ensureBifLoaded: () => void;
  seekToMs: (targetMs: number) => void;
}

export function useScrubPreview({
  scrubberTrackRef,
  markers,
  positionMs,
  effectiveDurationMs,
  bifReadyNonce,
  bifCacheRef,
  scrubTrackerRef,
  scrubPreview,
  setScrubPreview,
  setScrubbingMs,
  ensureBifLoaded,
  seekToMs,
}: UseScrubPreviewOptions) {
  const chapters = useMemo(() => extractChapterMarkers(markers), [markers]);
  const activeChapter = useMemo(() => findActiveChapter(chapters, positionMs), [chapters, positionMs]);

  // Refresh active hover thumbnail once a lazy BIF fetch finishes.
  useEffect(() => {
    if (bifReadyNonce === 0) return;
    setScrubPreview((prev) => {
      if (!prev) return prev;
      const thumbUrl = bifCacheRef.current?.getUrlAtMs(prev.ms) ?? null;
      return thumbUrl === prev.thumbUrl ? prev : { ...prev, thumbUrl };
    });
  }, [bifReadyNonce, bifCacheRef, setScrubPreview]);

  const updateScrubPreviewFromClientX = useCallback(
    (clientX: number) => {
      const track = scrubberTrackRef.current;
      if (!track) return;
      const rect = track.getBoundingClientRect();
      if (rect.width <= 0) return;
      ensureBifLoaded();
      const ratio = Math.max(0, Math.min(1, (clientX - rect.left) / rect.width));
      const hoverMs = Math.round(ratio * effectiveDurationMs);
      const thumbUrl = bifCacheRef.current?.getUrlAtMs(hoverMs) ?? null;
      const hoverChapter = findActiveChapter(chapters, hoverMs);
      setScrubPreview({
        ms: hoverMs,
        ratio,
        thumbUrl,
        chapterTitle: hoverChapter?.title,
      });
    },
    [scrubberTrackRef, ensureBifLoaded, effectiveDurationMs, chapters, bifCacheRef, setScrubPreview],
  );

  const commitActiveScrub = useCallback(() => {
    const targetMs = scrubTrackerRef.current.commitPointerDrag();
    setScrubbingMs(null);
    if (targetMs !== null) {
      seekToMs(targetMs);
    }
  }, [seekToMs, scrubTrackerRef, setScrubbingMs]);

  const handleScrubChange = useCallback(
    (nextMs: number) => {
      const immediateTarget = scrubTrackerRef.current.handleChange(nextMs);
      if (immediateTarget !== null) {
        seekToMs(immediateTarget);
      } else {
        setScrubbingMs(nextMs);
      }
      const thumbUrl = bifCacheRef.current?.getUrlAtMs(nextMs) ?? null;
      const ch = findActiveChapter(chapters, nextMs);
      if (scrubPreview || scrubTrackerRef.current.isDragging()) {
        setScrubPreview({
          ms: nextMs,
          ratio: Math.max(0, Math.min(1, nextMs / effectiveDurationMs)),
          thumbUrl,
          chapterTitle: ch?.title,
        });
      }
    },
    [
      scrubTrackerRef,
      seekToMs,
      setScrubbingMs,
      bifCacheRef,
      chapters,
      scrubPreview,
      setScrubPreview,
      effectiveDurationMs,
    ],
  );

  return {
    chapters,
    activeChapter,
    updateScrubPreviewFromClientX,
    commitActiveScrub,
    handleScrubChange,
  };
}
