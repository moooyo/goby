import { memo, useEffect, useRef, type RefObject } from 'react';
import type { DanmakuAppearance } from '../../lib/danmaku/appearance.ts';
import { DanmakuLayout } from '../../lib/danmaku/layout.ts';
import type { DanmakuComment } from '../../lib/danmaku/source.ts';
import { usePlayerController } from './playerContext.tsx';

export const DanmakuOverlay = memo(function DanmakuOverlay({
  comments,
  videoRef,
  offsetSec,
  appearance: { area, speed, opacity, fontSize: fontScale, density, showScrolling, showTop, showBottom, blockedKeywords },
}: {
  comments: readonly DanmakuComment[];
  videoRef: RefObject<HTMLVideoElement | null>;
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
      ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
      ctx.font = `600 ${fontSize}px system-ui, sans-serif`;
      ctx.textBaseline = 'middle';
      ctx.lineWidth = 3;
      ctx.lineJoin = 'round';
      ctx.strokeStyle = '#000';
      layout = new DanmakuLayout(comments, width, height, fontSize + 6, {
        speed, density, showScrolling, showTop, showBottom, blockedKeywords,
      });
      reset();
    };
    const observer = new ResizeObserver(resize);
    observer.observe(canvas);
    const unsubscribe = controller.playbackClock.subscribe(schedule);
    const resets = ['seeking', 'seeked', 'emptied', 'loadedmetadata'];
    const ticks = ['play', 'pause', 'ended'];
    for (const event of resets) video.addEventListener(event, reset);
    for (const event of ticks) video.addEventListener(event, schedule);
    resize();
    return () => {
      observer.disconnect();
      unsubscribe();
      for (const event of resets) video.removeEventListener(event, reset);
      for (const event of ticks) video.removeEventListener(event, schedule);
      cancelAnimationFrame(animation);
      ctx.clearRect(0, 0, width, height);
    };
  }, [blockedKeywords, comments, controller, density, fontScale, offsetSec, showBottom, showScrolling, showTop, speed, videoRef]);

  return (
    <canvas
      ref={canvasRef}
      className="player-danmaku-canvas"
      style={{ height: `${area}%`, opacity: opacity / 100 }}
      aria-hidden="true"
    />
  );
});
