import { memo, useEffect, useRef, useState, type RefObject } from 'react';
import type { VideoFitMode } from '../../lib/videoFit.ts';
import type { PlayerLayoutMode } from './types.ts';

const SAMPLE_WIDTH = 32;
const SAMPLE_HEIGHT = 18;
const SAMPLE_INTERVAL_MS = 800;

function hasBlackBars(
  video: HTMLVideoElement,
  boxW: number,
  boxH: number,
  layoutMode: PlayerLayoutMode,
): boolean {
  if (layoutMode === 'portrait') return true;
  const vw = video.videoWidth;
  const vh = video.videoHeight;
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
  sourceKey?: string | number;
}

export const AmbientLight = memo(function AmbientLight({
  enabled,
  videoRef,
  viewportRef,
  videoFit,
  layoutMode,
  sourceKey,
}: AmbientLightProps) {
  const containerRef = useRef<HTMLDivElement>(null);
  const canvasARef = useRef<HTMLCanvasElement>(null);
  const canvasBRef = useRef<HTMLCanvasElement>(null);
  const activeSlotRef = useRef<0 | 1>(0);
  const [failed, setFailed] = useState(false);

  const canFillBars = enabled && videoFit !== 'cover' && videoFit !== 'fill';

  // Reset draw failure whenever the episode/session changes or the <video> loads a new source.
  useEffect(() => {
    setFailed(false);
  }, [sourceKey]);

  useEffect(() => {
    const video = videoRef.current;
    if (!video) return undefined;
    const resetFailed = () => setFailed(false);
    video.addEventListener('loadstart', resetFailed);
    video.addEventListener('emptied', resetFailed);
    return () => {
      video.removeEventListener('loadstart', resetFailed);
      video.removeEventListener('emptied', resetFailed);
    };
  }, [videoRef]);

  useEffect(() => {
    if (!canFillBars) {
      setFailed(false);
      return undefined;
    }
    if (failed) {
      return undefined;
    }

    const video = videoRef.current;
    const container = containerRef.current;
    const canvasA = canvasARef.current;
    const canvasB = canvasBRef.current;
    if (!video || !container || !canvasA || !canvasB) return undefined;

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
    const viewport = viewportRef.current;
    let boxW = viewport?.clientWidth ?? video.clientWidth;
    let boxH = viewport?.clientHeight ?? video.clientHeight;

    const syncVisibility = (visible: boolean) => {
      container.classList.toggle('is-visible', visible);
    };

    const drawFrame = (): boolean => {
      if (disposed || document.hidden) return false;
      if (video.readyState < 2 || video.videoWidth <= 0 || video.videoHeight <= 0) return false;
      if (!hasBlackBars(video, boxW, boxH, layoutMode)) {
        syncVisibility(false);
        return false;
      }
      const nextSlot: 0 | 1 = activeSlotRef.current === 0 ? 1 : 0;
      const targetCtx = nextSlot === 0 ? ctxA : ctxB;
      try {
        // Draw directly without calling getImageData so cross-origin streams never taint.
        targetCtx.drawImage(video, 0, 0, SAMPLE_WIDTH, SAMPLE_HEIGHT);
      } catch {
        setFailed(true);
        syncVisibility(false);
        return false;
      }
      activeSlotRef.current = nextSlot;
      canvasA.classList.toggle('is-active', nextSlot === 0);
      canvasB.classList.toggle('is-active', nextSlot === 1);
      syncVisibility(true);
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
      if (video.paused || video.ended) return;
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

    let resizeObserver: ResizeObserver | undefined;
    if (viewport && typeof ResizeObserver !== 'undefined') {
      resizeObserver = new ResizeObserver((entries) => {
        const rect = entries[0]?.contentRect;
        if (!rect) return;
        boxW = rect.width;
        boxH = rect.height;
        if (!hasBlackBars(video, boxW, boxH, layoutMode)) {
          syncVisibility(false);
        } else if (!reducedMotion || !staticSampled) {
          drawFrame();
        }
      });
      resizeObserver.observe(viewport);
    }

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
      resizeObserver?.disconnect();
      video.removeEventListener('loadeddata', handleReadyFrame);
      video.removeEventListener('seeked', handleReadyFrame);
      video.removeEventListener('play', startPolling);
      video.removeEventListener('pause', stopPolling);
      video.removeEventListener('ended', stopPolling);
      document.removeEventListener('visibilitychange', handleVisibility);
    };
  }, [canFillBars, failed, sourceKey, videoRef, viewportRef, layoutMode]);

  if (!canFillBars || failed) return null;

  return (
    <div
      ref={containerRef}
      className="player-ambient"
      data-testid="player-ambient-light"
      aria-hidden="true"
    >
      <canvas
        ref={canvasARef}
        width={SAMPLE_WIDTH}
        height={SAMPLE_HEIGHT}
        className="player-ambient__canvas is-active"
      />
      <canvas
        ref={canvasBRef}
        width={SAMPLE_WIDTH}
        height={SAMPLE_HEIGHT}
        className="player-ambient__canvas"
      />
      <div className="player-ambient__veil" />
    </div>
  );
});
