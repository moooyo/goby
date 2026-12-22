import { memo, useEffect, useRef, useState, type RefObject } from 'react';
import type { VideoFitMode } from '../../lib/videoFit.ts';
import type { PlayerLayoutMode } from './types.ts';

const SAMPLE_WIDTH = 32;
const SAMPLE_HEIGHT = 18;
const SAMPLE_INTERVAL_MS = 800;

function hasBlackBars(
  video: HTMLVideoElement,
  viewport: HTMLElement | null,
  videoFit: VideoFitMode,
  layoutMode: PlayerLayoutMode,
): boolean {
  if (videoFit === 'cover' || videoFit === 'fill') return false;
  if (layoutMode === 'portrait') return true;
  const vw = video.videoWidth;
  const vh = video.videoHeight;
  const boxW = viewport?.clientWidth ?? video.clientWidth;
  const boxH = viewport?.clientHeight ?? video.clientHeight;
  if (!vw || !vh || boxW < 16 || boxH < 16) return false;
  const boxRatio = boxW / boxH;
  const videoRatio = vw / vh;
  return Math.abs(boxRatio - videoRatio) / Math.max(boxRatio, videoRatio) >= 0.015;
}

export interface AmbientLightProps {
  enabled: boolean;
  videoRef: RefObject<HTMLVideoElement | null>;
  viewportRef: RefObject<HTMLDivElement | null>;
  videoFit: VideoFitMode;
  layoutMode: PlayerLayoutMode;
  paused: boolean;
}

export const AmbientLight = memo(function AmbientLight({
  enabled,
  videoRef,
  viewportRef,
  videoFit,
  layoutMode,
  paused,
}: AmbientLightProps) {
  const canvasARef = useRef<HTMLCanvasElement>(null);
  const canvasBRef = useRef<HTMLCanvasElement>(null);
  const activeSlotRef = useRef<0 | 1>(0);
  const [activeSlot, setActiveSlot] = useState<0 | 1>(0);
  const [hasSample, setHasSample] = useState(false);
  const [failed, setFailed] = useState(false);

  useEffect(() => {
    if (!enabled) {
      setHasSample(false);
      setFailed(false);
      return undefined;
    }

    const video = videoRef.current;
    const canvasA = canvasARef.current;
    const canvasB = canvasBRef.current;
    if (!video || !canvasA || !canvasB) return undefined;

    const ctxA = canvasA.getContext('2d', { alpha: false });
    const ctxB = canvasB.getContext('2d', { alpha: false });
    if (!ctxA || !ctxB) return undefined;

    const reducedMotion =
      typeof window !== 'undefined' &&
      typeof window.matchMedia === 'function' &&
      window.matchMedia('(prefers-reduced-motion: reduce)').matches;

    let timer: number | undefined;
    let disposed = false;
    let staticSampled = false;

    const drawFrame = (): boolean => {
      if (disposed || document.hidden) return false;
      if (video.readyState < 2 || video.videoWidth <= 0 || video.videoHeight <= 0) return false;
      if (!hasBlackBars(video, viewportRef.current, videoFit, layoutMode)) {
        setHasSample(false);
        return false;
      }
      const nextSlot: 0 | 1 = activeSlotRef.current === 0 ? 1 : 0;
      const targetCtx = nextSlot === 0 ? ctxA : ctxB;
      try {
        // Draw directly without calling getImageData so cross-origin streams never taint.
        targetCtx.drawImage(video, 0, 0, SAMPLE_WIDTH, SAMPLE_HEIGHT);
      } catch {
        setFailed(true);
        setHasSample(false);
        return false;
      }
      activeSlotRef.current = nextSlot;
      setActiveSlot(nextSlot);
      setHasSample(true);
      setFailed(false);
      return true;
    };

    const stopPolling = () => {
      if (timer !== undefined) {
        window.clearInterval(timer);
        timer = undefined;
      }
    };

    const startPolling = () => {
      stopPolling();
      if (disposed || document.hidden) return;
      if (reducedMotion) {
        if (!staticSampled) {
          staticSampled = drawFrame();
        }
        return;
      }
      drawFrame();
      if (paused || video.paused || video.ended) return;
      timer = window.setInterval(() => {
        if (document.hidden || video.paused || video.ended) {
          stopPolling();
          return;
        }
        drawFrame();
      }, SAMPLE_INTERVAL_MS);
    };

    const handleVisibility = () => {
      if (document.hidden) stopPolling();
      else startPolling();
    };

    const handleReadyFrame = () => {
      if (reducedMotion) {
        staticSampled = drawFrame();
      } else {
        startPolling();
      }
    };

    video.addEventListener('loadeddata', handleReadyFrame);
    video.addEventListener('seeked', handleReadyFrame);
    video.addEventListener('play', startPolling);
    video.addEventListener('pause', stopPolling);
    video.addEventListener('ended', stopPolling);
    document.addEventListener('visibilitychange', handleVisibility);

    startPolling();

    return () => {
      disposed = true;
      stopPolling();
      video.removeEventListener('loadeddata', handleReadyFrame);
      video.removeEventListener('seeked', handleReadyFrame);
      video.removeEventListener('play', startPolling);
      video.removeEventListener('pause', stopPolling);
      video.removeEventListener('ended', stopPolling);
      document.removeEventListener('visibilitychange', handleVisibility);
    };
  }, [enabled, videoRef, viewportRef, videoFit, layoutMode, paused]);

  if (!enabled || failed) return null;

  return (
    <div
      className={`player-ambient ${hasSample ? 'is-visible' : ''}`}
      data-testid="player-ambient-light"
      aria-hidden="true"
    >
      <canvas
        ref={canvasARef}
        width={SAMPLE_WIDTH}
        height={SAMPLE_HEIGHT}
        className={`player-ambient__canvas ${activeSlot === 0 ? 'is-active' : ''}`}
      />
      <canvas
        ref={canvasBRef}
        width={SAMPLE_WIDTH}
        height={SAMPLE_HEIGHT}
        className={`player-ambient__canvas ${activeSlot === 1 ? 'is-active' : ''}`}
      />
      <div className="player-ambient__veil" />
    </div>
  );
});
