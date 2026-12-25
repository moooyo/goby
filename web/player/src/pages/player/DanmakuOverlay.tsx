import { memo, useEffect, useRef, type RefObject } from 'react';
import '../../styles/danmaku.css';
import type { DanmakuAppearance } from '../../lib/danmaku/appearance.ts';
import { DanmakuLayout } from '../../lib/danmaku/layout.ts';
import type { DanmakuComment } from '../../lib/danmaku/source.ts';
import type { VideoFitMode } from '../../lib/videoFit.ts';
import { usePlayerController } from './playerContext.tsx';
import type { PlayerLayoutMode } from './types.ts';

interface RenderedVideoRect {
  left: number;
  top: number;
  width: number;
  height: number;
  hasVideoDims: boolean;
}

function computeRenderedVideoRect(
  video: HTMLVideoElement,
  fit: VideoFitMode,
): RenderedVideoRect | null {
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

function computeBottomBaseline(
  canvas: HTMLCanvasElement,
  canvasHeight: number,
  lineHeight: number,
  layoutMode: PlayerLayoutMode,
  isChromeHidden: boolean,
  subBottomOffset: number,
  subFontScale: number,
): number {
  if (layoutMode === 'portrait') {
    // In portrait mode, subtitles live below the video frame; keep bottom danmaku inside the picture.
    return Math.max(lineHeight, canvasHeight - 4);
  }
  const viewport = canvas.closest('.player-viewport');
  const canvasRect = canvas.getBoundingClientRect();
  if (viewport && canvasRect.height > 0) {
    const subEl = viewport.querySelector<HTMLElement>('.player-primary-sub');
    if (subEl) {
      const subRect = subEl.getBoundingClientRect();
      if (subRect.height > 0) {
        return Math.max(lineHeight, Math.min(canvasHeight - 4, Math.round(subRect.top - canvasRect.top - 10)));
      }
    }
    const viewportRect = viewport.getBoundingClientRect();
    const baseSubBottom =
      layoutMode === 'landscape'
        ? (isChromeHidden ? 30 : 128)
        : (isChromeHidden ? 66 : 196);
    const userDeltaPx = ((subBottomOffset - 4) / 100) * viewportRect.height;
    const subFontPx = Math.max(18, Math.min(36, viewportRect.width * 0.024)) * subFontScale;
    const estSubTopInViewport = viewportRect.bottom - (baseSubBottom + userDeltaPx) - subFontPx * 1.8 - 10;
    return Math.max(
      lineHeight,
      Math.min(canvasHeight - 4, Math.round(estSubTopInViewport - canvasRect.top)),
    );
  }
  return Math.max(lineHeight, canvasHeight - 4);
}

const MAX_DANMAKU_SPRITES = 128;
const SPRITE_PAD_X = 4;
const SPRITE_PAD_Y = 4;

interface DanmakuCommentSprite {
  readonly canvas: OffscreenCanvas | HTMLCanvasElement;
  readonly logicalWidth: number;
  readonly logicalHeight: number;
  lastSeenFrame: number;
}

function createSpriteSurface(
  pixelWidth: number,
  pixelHeight: number,
  doc: Document,
): OffscreenCanvas | HTMLCanvasElement {
  if (typeof OffscreenCanvas === 'function') {
    return new OffscreenCanvas(pixelWidth, pixelHeight);
  }
  const el = doc.createElement('canvas');
  el.width = pixelWidth;
  el.height = pixelHeight;
  return el;
}

export const DanmakuOverlay = memo(function DanmakuOverlay({
  comments,
  videoRef,
  videoFit = 'contain',
  layoutMode = 'desktop',
  isChromeHidden = false,
  subBottomOffset = 4,
  subFontScale = 1,
  offsetSec,
  appearance: {
    area,
    speed,
    opacity,
    fontSize: fontScale,
    density,
    showScrolling,
    showTop,
    showBottom,
    blockedKeywords,
  },
}: {
  comments: readonly DanmakuComment[];
  videoRef: RefObject<HTMLVideoElement | null>;
  videoFit?: VideoFitMode;
  layoutMode?: PlayerLayoutMode;
  isChromeHidden?: boolean;
  subBottomOffset?: number;
  subFontScale?: number;
  offsetSec: number;
  appearance: DanmakuAppearance;
}) {
  const canvasRef = useRef<HTMLCanvasElement>(null);
  const layoutRef = useRef<DanmakuLayout | undefined>(undefined);
  const spriteCacheRef = useRef<Map<DanmakuComment, DanmakuCommentSprite>>(new Map());
  const metricsRef = useRef<{ height: number; lineHeight: number }>({ height: 0, lineHeight: 24 });
  const baselineParamsRef = useRef({ layoutMode, isChromeHidden, subBottomOffset, subFontScale });
  baselineParamsRef.current = { layoutMode, isChromeHidden, subBottomOffset, subFontScale };
  const redrawRef = useRef<() => void>(() => undefined);
  const controller = usePlayerController();

  // Clear cached comment sprites whenever opacity changes.
  useEffect(() => {
    spriteCacheRef.current.clear();
  }, [opacity]);

  // Update bottom fixed baseline in place whenever subtitle position changes, avoiding layout rebuild flicker.
  useEffect(() => {
    if (!showBottom) return;
    const canvas = canvasRef.current;
    const layout = layoutRef.current;
    if (!canvas || !layout || metricsRef.current.height <= 0) return;
    const nextBaseline = computeBottomBaseline(
      canvas,
      metricsRef.current.height,
      metricsRef.current.lineHeight,
      layoutMode,
      isChromeHidden,
      subBottomOffset,
      subFontScale,
    );
    if (layout.setBottomBaseline(nextBaseline)) {
      redrawRef.current();
    }
  }, [showBottom, layoutMode, isChromeHidden, subBottomOffset, subFontScale]);

  useEffect(() => {
    const canvas = canvasRef.current;
    const element = videoRef.current;
    const context = canvas?.getContext('2d');
    if (!canvas || !element || !context) return;
    const video = element;
    const ctx = context;
    const spriteCache = spriteCacheRef.current;

    let animation = 0;
    let rafOwner: Window = canvas.ownerDocument.defaultView ?? window;
    let stalled = false;
    let lastTime: number | undefined;
    let width = 0;
    let height = 0;
    let currentDpr = 1;
    let currentLineHeight = 24;
    let currentFont = "600 18px 'Noto Sans SC', system-ui, sans-serif";
    let frameSerial = 0;
    let wasDrawn = false;
    const measure = (text: string) => ctx.measureText(text).width;
    const currentTime = () => controller.toPresentationMs(video.currentTime) / 1000 - offsetSec;
    const cancelScheduled = () => {
      if (animation) {
        rafOwner.cancelAnimationFrame(animation);
        animation = 0;
      }
    };
    const schedule = () => {
      if (stalled || animation) return;
      rafOwner = canvas.ownerDocument.defaultView ?? window;
      animation = rafOwner.requestAnimationFrame(draw);
    };
    const getOrRenderSprite = (
      comment: DanmakuComment,
      textWidth: number,
    ): DanmakuCommentSprite | null => {
      const cached = spriteCache.get(comment);
      if (cached) {
        cached.lastSeenFrame = frameSerial;
        return cached;
      }
      if (spriteCache.size >= MAX_DANMAKU_SPRITES) {
        return null;
      }
      const logicalWidth = Math.max(1, Math.ceil(textWidth) + SPRITE_PAD_X * 2);
      const logicalHeight = Math.max(1, Math.ceil(currentLineHeight) + SPRITE_PAD_Y * 2);
      const pxW = Math.max(1, Math.round(logicalWidth * currentDpr));
      const pxH = Math.max(1, Math.round(logicalHeight * currentDpr));
      const surface = createSpriteSurface(pxW, pxH, canvas.ownerDocument);
      const sctx = surface.getContext('2d') as
        | CanvasRenderingContext2D
        | OffscreenCanvasRenderingContext2D
        | null;
      if (!sctx) {
        return null;
      }
      sctx.setTransform(currentDpr, 0, 0, currentDpr, 0, 0);
      sctx.font = currentFont;
      sctx.textBaseline = 'middle';
      sctx.lineWidth = 1.25;
      sctx.lineJoin = 'round';
      sctx.strokeStyle = 'rgba(0, 0, 0, 0.92)';
      sctx.fillStyle = comment.color;
      sctx.strokeText(comment.text, SPRITE_PAD_X, logicalHeight / 2, textWidth);
      sctx.fillText(comment.text, SPRITE_PAD_X, logicalHeight / 2, textWidth);

      const sprite: DanmakuCommentSprite = {
        canvas: surface,
        logicalWidth,
        logicalHeight,
        lastSeenFrame: frameSerial,
      };
      spriteCache.set(comment, sprite);
      return sprite;
    };
    const renderAt = (time: number) => {
      const layout = layoutRef.current;
      if (!layout) return;
      const frame = layout.frame(time, measure);
      if (wasDrawn) ctx.clearRect(0, 0, width, height);
      wasDrawn = frame.length > 0;
      frameSerial += 1;
      for (const { comment, x, y, width: textWidth } of frame) {
        const sprite = getOrRenderSprite(comment, textWidth);
        if (sprite) {
          ctx.drawImage(
            sprite.canvas,
            x - SPRITE_PAD_X,
            y - sprite.logicalHeight / 2,
            sprite.logicalWidth,
            sprite.logicalHeight,
          );
        } else {
          ctx.fillStyle = comment.color;
          ctx.strokeText(comment.text, x, y, textWidth);
          ctx.fillText(comment.text, x, y, textWidth);
        }
      }
      // Evict sprites for comments that have exited the active viewport.
      for (const [key, entry] of spriteCache) {
        if (entry.lastSeenFrame !== frameSerial) {
          spriteCache.delete(key);
        }
      }
    };
    redrawRef.current = () => {
      if (lastTime !== undefined && layoutRef.current && video.readyState > 0) {
        renderAt(lastTime);
      }
    };
    function draw() {
      animation = 0;
      if (stalled) return;
      const layout = layoutRef.current;
      if (!layout || video.seeking || video.readyState === 0) return;
      const time = currentTime();
      if (lastTime === undefined || time < lastTime || time - lastTime > 1) layout.seek(time);
      if (time === lastTime) {
        if (wasDrawn && !video.paused && !video.ended) schedule();
        return;
      }
      lastTime = time;
      renderAt(time);
      if (wasDrawn && !video.paused && !video.ended) schedule();
    }
    function reset() {
      stalled = false;
      if (wasDrawn) ctx.clearRect(0, 0, width, height);
      wasDrawn = false;
      lastTime = undefined;
      spriteCache.clear();
      schedule();
    }
    const onStall = () => {
      stalled = true;
      cancelScheduled();
    };
    const onResume = () => {
      stalled = false;
      schedule();
    };
    const resize = () => {
      spriteCache.clear();
      const rect = computeRenderedVideoRect(video, videoFit);
      if (rect && rect.hasVideoDims) {
        canvas.style.left = `${rect.left}px`;
        canvas.style.top = `${rect.top}px`;
        canvas.style.width = `${rect.width}px`;
        canvas.style.height = `${rect.height}px`;
      } else {
        canvas.style.left = '';
        canvas.style.top = '';
        canvas.style.width = '';
        canvas.style.height = '100%';
      }

      width = canvas.clientWidth;
      height = canvas.clientHeight;
      if (width < 16 || height < 16) {
        layoutRef.current = undefined;
        metricsRef.current = { height: 0, lineHeight: 24 };
        reset();
        return;
      }
      const ownerWin = canvas.ownerDocument.defaultView ?? window;
      const dpr = Math.min(ownerWin.devicePixelRatio || 1, 2);
      currentDpr = dpr;
      canvas.width = Math.round(width * dpr);
      canvas.height = Math.round(height * dpr);
      const fontSize = Math.round(Math.max(15, Math.min(28, height * 0.032)) * fontScale);
      const lineHeight = Math.round(fontSize * 1.45);
      currentLineHeight = lineHeight;
      const sansVar = ownerWin.getComputedStyle(canvas).getPropertyValue('--sans').trim();
      const fontFamily = sansVar || "'Noto Sans SC', system-ui, sans-serif";
      currentFont = `600 ${fontSize}px ${fontFamily}`;
      ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
      ctx.font = currentFont;
      ctx.textBaseline = 'middle';
      ctx.lineWidth = 1.25;
      ctx.lineJoin = 'round';
      ctx.strokeStyle = 'rgba(0, 0, 0, 0.92)';
      const bp = baselineParamsRef.current;
      const bottomBaseline = showBottom
        ? computeBottomBaseline(
            canvas,
            height,
            lineHeight,
            bp.layoutMode,
            bp.isChromeHidden,
            bp.subBottomOffset,
            bp.subFontScale,
          )
        : height;
      metricsRef.current = { height, lineHeight };
      layoutRef.current = new DanmakuLayout(comments, width, height, lineHeight, {
        speed,
        density,
        showScrolling,
        showTop,
        showBottom,
        blockedKeywords,
        scrollAreaHeight: Math.round((height * area) / 100),
        bottomBaseline,
      });
      reset();
    };
    const observer = new ResizeObserver(resize);
    observer.observe(video);
    const unsubscribe = controller.playbackClock.subscribe(schedule);
    const resets = ['seeking', 'seeked', 'emptied'];
    const metaEvents = ['loadedmetadata', 'resize'];
    const stallEvents = ['waiting', 'stalled'];
    const resumeEvents = ['play', 'playing', 'timeupdate'];
    const pauseEvents = ['pause', 'ended'];
    for (const event of resets) video.addEventListener(event, reset);
    for (const event of metaEvents) video.addEventListener(event, resize);
    for (const event of stallEvents) video.addEventListener(event, onStall);
    for (const event of resumeEvents) video.addEventListener(event, onResume);
    for (const event of pauseEvents) video.addEventListener(event, schedule);
    resize();
    return () => {
      observer.disconnect();
      unsubscribe();
      for (const event of resets) video.removeEventListener(event, reset);
      for (const event of metaEvents) video.removeEventListener(event, resize);
      for (const event of stallEvents) video.removeEventListener(event, onStall);
      for (const event of resumeEvents) video.removeEventListener(event, onResume);
      for (const event of pauseEvents) video.removeEventListener(event, schedule);
      cancelScheduled();
      spriteCache.clear();
      layoutRef.current = undefined;
      ctx.clearRect(0, 0, width, height);
    };
  }, [
    area,
    blockedKeywords,
    comments,
    controller,
    density,
    fontScale,
    offsetSec,
    showBottom,
    showScrolling,
    showTop,
    speed,
    videoFit,
    videoRef,
  ]);

  return (
    <canvas
      ref={canvasRef}
      className="player-danmaku-canvas"
      style={{ opacity: opacity / 100 }}
      aria-hidden="true"
    />
  );
});
