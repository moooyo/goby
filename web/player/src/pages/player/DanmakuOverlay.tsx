import { memo, useEffect, useRef, type RefObject } from 'react';
import type { DanmakuAppearance } from '../../lib/danmaku/appearance.ts';
import { DanmakuLayout } from '../../lib/danmaku/layout.ts';
import type { DanmakuComment } from '../../lib/danmaku/source.ts';
import type { VideoFitMode } from '../../lib/videoFit.ts';
import { usePlayerController } from './playerContext.tsx';

interface RenderedVideoRect {
  left: number;
  top: number;
  width: number;
  height: number;
  hasVideoDims: boolean;
}

function computeRenderedVideoRect(video: HTMLVideoElement, fit: VideoFitMode): RenderedVideoRect | null {
  const boxW = video.clientWidth;
  const boxH = video.clientHeight;
  if (boxW < 16 || boxH < 16) return null;

  const vw = video.videoWidth;
  const vh = video.videoHeight;
  if (!vw || !vh || fit === 'fill' || fit === 'cover') {
    return { left: 0, top: 0, width: boxW, height: boxH, hasVideoDims: Boolean(vw && vh) };
  }

  const boxRatio = boxW / boxH;
  const videoRatio = vw / vh;
  if (videoRatio > boxRatio) {
    // Letterboxed top and bottom (e.g., 16:9 picture inside mobile portrait viewport).
    const renderH = boxW / videoRatio;
    return {
      left: 0,
      top: Math.round((boxH - renderH) / 2),
      width: boxW,
      height: Math.round(renderH),
      hasVideoDims: true,
    };
  }

  // Pillarboxed left and right.
  const renderW = boxH * videoRatio;
  return {
    left: Math.round((boxW - renderW) / 2),
    top: 0,
    width: Math.round(renderW),
    height: boxH,
    hasVideoDims: true,
  };
}

export const DanmakuOverlay = memo(function DanmakuOverlay({
  comments,
  videoRef,
  videoFit = 'contain',
  offsetSec,
  appearance: { area, speed, opacity, fontSize: fontScale, density, showScrolling, showTop, showBottom, blockedKeywords },
}: {
  comments: readonly DanmakuComment[];
  videoRef: RefObject<HTMLVideoElement | null>;
  videoFit?: VideoFitMode;
  offsetSec: number;
  appearance: DanmakuAppearance;
}) {
  const canvasRef = useRef<HTMLCanvasElement>(null);
  const controller = usePlayerController();
  useEffect(() => {
    const canvas = canvasRef.current;
    const element = videoRef.current;
    const context = canvas?.getContext('2d');
    if (!canvas || !element || !context) return;
    const video = element;
    const ctx = context;

    let animation = 0;
    let lastTime: number | undefined;
    let width = 0;
    let height = 0;
    let wasDrawn = false;
    let layout: DanmakuLayout | undefined;
    const measure = (text: string) => ctx.measureText(text).width;
    const currentTime = () => controller.toPresentationMs(video.currentTime) / 1000 - offsetSec;
    const schedule = () => {
      if (!animation) animation = requestAnimationFrame(draw);
    };
    function draw() {
      animation = 0;
      if (!layout || video.seeking || video.readyState === 0) return;
      const time = currentTime();
      if (lastTime === undefined || time < lastTime || time - lastTime > 1) layout.seek(time);
      if (time === lastTime) {
        if (wasDrawn && !video.paused && !video.ended) schedule();
        return;
      }
      lastTime = time;
      const frame = layout.frame(time, measure);
      if (wasDrawn) ctx.clearRect(0, 0, width, height);
      wasDrawn = frame.length > 0;
      for (const { comment, x, y, width: textWidth } of frame) {
        ctx.fillStyle = comment.color;
        ctx.strokeText(comment.text, x, y, textWidth);
        ctx.fillText(comment.text, x, y, textWidth);
      }
      if (wasDrawn && !video.paused && !video.ended) schedule();
    }
    function reset() {
      if (wasDrawn) ctx.clearRect(0, 0, width, height);
      wasDrawn = false;
      lastTime = undefined;
      schedule();
    }
    const resize = () => {
      const rect = computeRenderedVideoRect(video, videoFit);
      if (rect && rect.hasVideoDims) {
        canvas.style.left = `${rect.left}px`;
        canvas.style.top = `${rect.top}px`;
        canvas.style.width = `${rect.width}px`;
        canvas.style.height = `${Math.max(16, Math.round((rect.height * area) / 100))}px`;
      } else {
        canvas.style.left = '';
        canvas.style.top = '';
        canvas.style.width = '';
        canvas.style.height = `${area}%`;
      }

      width = canvas.clientWidth;
      height = canvas.clientHeight;
      if (width < 16 || height < 16) {
        layout = undefined;
        reset();
        return;
      }
      const dpr = Math.min(window.devicePixelRatio || 1, 2);
      canvas.width = Math.round(width * dpr);
      canvas.height = Math.round(height * dpr);
      const fontSize = Math.round(Math.max(16, Math.min(26, width / 48)) * fontScale);
      const sansVar = getComputedStyle(canvas).getPropertyValue('--sans').trim();
      const fontFamily = sansVar || "'Noto Sans SC', system-ui, sans-serif";
      ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
      ctx.font = `600 ${fontSize}px ${fontFamily}`;
      ctx.textBaseline = 'middle';
      ctx.lineWidth = Math.max(2, Math.round(fontSize * 0.12));
      ctx.lineJoin = 'round';
      ctx.strokeStyle = 'rgba(0, 0, 0, 0.78)';
      ctx.shadowBlur = 4;
      ctx.shadowColor = 'rgba(0, 0, 0, 0.65)';
      ctx.shadowOffsetX = 0;
      ctx.shadowOffsetY = 1;
      layout = new DanmakuLayout(comments, width, height, fontSize + 6, {
        speed, density, showScrolling, showTop, showBottom, blockedKeywords,
      });
      reset();
    };
    const observer = new ResizeObserver(resize);
    observer.observe(video);
    observer.observe(canvas);
    const unsubscribe = controller.playbackClock.subscribe(schedule);
    const resets = ['seeking', 'seeked', 'emptied'];
    const metaEvents = ['loadedmetadata', 'resize'];
    const ticks = ['play', 'pause', 'ended'];
    for (const event of resets) video.addEventListener(event, reset);
    for (const event of metaEvents) video.addEventListener(event, resize);
    for (const event of ticks) video.addEventListener(event, schedule);
    resize();
    return () => {
      observer.disconnect();
      unsubscribe();
      for (const event of resets) video.removeEventListener(event, reset);
      for (const event of metaEvents) video.removeEventListener(event, resize);
      for (const event of ticks) video.removeEventListener(event, schedule);
      cancelAnimationFrame(animation);
      ctx.clearRect(0, 0, width, height);
    };
  }, [area, blockedKeywords, comments, controller, density, fontScale, offsetSec, showBottom, showScrolling, showTop, speed, videoFit, videoRef]);

  return (
    <canvas
      ref={canvasRef}
      className="player-danmaku-canvas"
      style={{ height: `${area}%`, opacity: opacity / 100 }}
      aria-hidden="true"
    />
  );
});
