// Overlay Canvas renderer for Blu-ray PGS (.sup) bitmap subtitles.

import {
  decodePgsObjectRgba,
  findPgsCueIndexAtTime,
  parsePgsSup,
  type PgsCue,
  type PgsTrack,
} from './parser.ts';

export interface VideoContentRect {
  readonly x: number;
  readonly y: number;
  readonly width: number;
  readonly height: number;
}

/**
 * Computes the rendered video content rectangle inside an overlay canvas,
 * accounting for `object-fit: contain` letterboxing/pillarboxing and any offset
 * between the `<video>` element and the overlay `<canvas>`.
 */
export function computeVideoContentRect(params: {
  readonly videoBoxWidth: number;
  readonly videoBoxHeight: number;
  readonly intrinsicWidth: number;
  readonly intrinsicHeight: number;
  readonly offsetX?: number;
  readonly offsetY?: number;
}): VideoContentRect {
  const {
    videoBoxWidth,
    videoBoxHeight,
    intrinsicWidth,
    intrinsicHeight,
    offsetX = 0,
    offsetY = 0,
  } = params;

  if (videoBoxWidth <= 0 || videoBoxHeight <= 0) {
    return { x: offsetX, y: offsetY, width: 0, height: 0 };
  }

  if (intrinsicWidth <= 0 || intrinsicHeight <= 0) {
    return { x: offsetX, y: offsetY, width: videoBoxWidth, height: videoBoxHeight };
  }

  const videoAspect = intrinsicWidth / intrinsicHeight;
  const boxAspect = videoBoxWidth / videoBoxHeight;

  if (videoAspect > boxAspect) {
    const height = videoBoxWidth / videoAspect;
    return {
      x: offsetX,
      y: offsetY + (videoBoxHeight - height) / 2,
      width: videoBoxWidth,
      height,
    };
  }

  const width = videoBoxHeight * videoAspect;
  return {
    x: offsetX + (videoBoxWidth - width) / 2,
    y: offsetY,
    width,
    height: videoBoxHeight,
  };
}

export interface PgsCanvasRendererOptions {
  readonly video: HTMLVideoElement;
  readonly canvas: HTMLCanvasElement;
  readonly url: string;
  readonly timeOffsetMs?: number;
}

export class PgsCanvasRenderer {
  private readonly video: HTMLVideoElement;
  private readonly canvas: HTMLCanvasElement;
  private readonly url: string;
  private readonly abortController = new AbortController();

  private timeOffsetMs = 0;
  private ctx: CanvasRenderingContext2D | null = null;
  private offscreenCanvas: HTMLCanvasElement | null = null;
  private offscreenCtx: CanvasRenderingContext2D | null = null;
  private track: PgsTrack | null = null;
  private resizeObserver: ResizeObserver | null = null;
  private rafId: number | null = null;
  private disposed = false;

  // Deduplication cache to avoid redundant Canvas redraws.
  private lastCueIdx = -2;
  private lastBackingW = 0;
  private lastBackingH = 0;
  private lastRectX = -1;
  private lastRectY = -1;
  private lastRectW = -1;
  private lastRectH = -1;

  constructor(options: PgsCanvasRendererOptions) {
    this.video = options.video;
    this.canvas = options.canvas;
    this.url = options.url;
    this.timeOffsetMs = Number.isFinite(options.timeOffsetMs) ? Math.round(options.timeOffsetMs!) : 0;
    this.canvas.style.pointerEvents = 'none';
  }

  /**
   * Adjusts subtitle timing in milliseconds. Positive values delay subtitles
   * (appear later); negative values advance them.
   */
  setTimeOffsetMs(offsetMs: number): void {
    const next = Number.isFinite(offsetMs) ? Math.round(offsetMs) : 0;
    if (this.timeOffsetMs === next) return;
    this.timeOffsetMs = next;
    this.render(true);
  }

  /**
   * Fetches the `.sup` binary, parses its PGS display sets, and attaches playback
   * and layout observers to render synchronized bitmap subtitles.
   */
  async load(): Promise<void> {
    const ctx = this.canvas.getContext('2d');
    if (!ctx) {
      throw new Error('Unable to acquire 2D canvas context for PGS subtitles');
    }
    this.ctx = ctx;

    let resp: Response;
    try {
      resp = await fetch(this.url, {
        signal: this.abortController.signal,
        credentials: 'omit',
      });
    } catch (err) {
      if (this.disposed || this.abortController.signal.aborted) {
        return;
      }
      throw err;
    }

    if (!resp.ok) {
      throw new Error(`HTTP ${resp.status}`);
    }

    let buffer: ArrayBuffer;
    try {
      buffer = await resp.arrayBuffer();
    } catch (err) {
      if (this.disposed || this.abortController.signal.aborted) {
        return;
      }
      throw err;
    }

    if (this.disposed || this.abortController.signal.aborted) {
      return;
    }

    this.track = parsePgsSup(buffer);
    this.attachListeners();
    this.render(true);

    if (!this.video.paused && !this.video.ended) {
      this.startRafLoop();
    }
  }

  /**
   * Detaches all listeners/observers, aborts any in-flight fetch, and clears the overlay canvas.
   */
  dispose(): void {
    if (this.disposed) return;
    this.disposed = true;
    this.abortController.abort();
    this.stopRafLoop();
    this.detachListeners();

    if (this.ctx && this.canvas.width > 0 && this.canvas.height > 0) {
      this.ctx.clearRect(0, 0, this.canvas.width, this.canvas.height);
    }

    this.track = null;
    this.ctx = null;
    this.offscreenCtx = null;
    this.offscreenCanvas = null;
  }

  private readonly onMediaSync = (): void => {
    this.render(false);
  };

  private readonly onLayoutChange = (): void => {
    this.render(true);
  };

  private readonly onPlay = (): void => {
    this.render(false);
    this.startRafLoop();
  };

  private readonly onPauseOrEnded = (): void => {
    this.stopRafLoop();
    this.render(false);
  };

  private attachListeners(): void {
    this.video.addEventListener('timeupdate', this.onMediaSync);
    this.video.addEventListener('seeked', this.onMediaSync);
    this.video.addEventListener('loadedmetadata', this.onLayoutChange);
    this.video.addEventListener('resize', this.onLayoutChange);
    this.video.addEventListener('play', this.onPlay);
    this.video.addEventListener('pause', this.onPauseOrEnded);
    this.video.addEventListener('ended', this.onPauseOrEnded);

    if (typeof window !== 'undefined') {
      window.addEventListener('resize', this.onLayoutChange);
    }

    if (typeof ResizeObserver === 'function') {
      this.resizeObserver = new ResizeObserver(() => {
        this.render(true);
      });
      this.resizeObserver.observe(this.video);
    }
  }

  private detachListeners(): void {
    this.video.removeEventListener('timeupdate', this.onMediaSync);
    this.video.removeEventListener('seeked', this.onMediaSync);
    this.video.removeEventListener('loadedmetadata', this.onLayoutChange);
    this.video.removeEventListener('resize', this.onLayoutChange);
    this.video.removeEventListener('play', this.onPlay);
    this.video.removeEventListener('pause', this.onPauseOrEnded);
    this.video.removeEventListener('ended', this.onPauseOrEnded);

    if (typeof window !== 'undefined') {
      window.removeEventListener('resize', this.onLayoutChange);
    }

    if (this.resizeObserver) {
      this.resizeObserver.disconnect();
      this.resizeObserver = null;
    }
  }

  private startRafLoop(): void {
    if (this.disposed || this.rafId !== null || typeof requestAnimationFrame !== 'function') {
      return;
    }
    const tick = (): void => {
      this.rafId = null;
      if (this.disposed || this.video.paused || this.video.ended) {
        return;
      }
      this.render(false);
      this.rafId = requestAnimationFrame(tick);
    };
    this.rafId = requestAnimationFrame(tick);
  }

  private stopRafLoop(): void {
    if (this.rafId !== null && typeof cancelAnimationFrame === 'function') {
      cancelAnimationFrame(this.rafId);
    }
    this.rafId = null;
  }

  private ensureOffscreenContext(width: number, height: number): CanvasRenderingContext2D | null {
    if (!this.offscreenCanvas) {
      this.offscreenCanvas = document.createElement('canvas');
      this.offscreenCtx = this.offscreenCanvas.getContext('2d');
    }
    if (!this.offscreenCanvas || !this.offscreenCtx) {
      return null;
    }
    if (this.offscreenCanvas.width !== width || this.offscreenCanvas.height !== height) {
      this.offscreenCanvas.width = width;
      this.offscreenCanvas.height = height;
    }
    return this.offscreenCtx;
  }

  private render(force: boolean): void {
    if (this.disposed || !this.track || !this.ctx) return;

    const effectiveSec = Math.max(0, this.video.currentTime - this.timeOffsetMs / 1000);
    const cueIdx = findPgsCueIndexAtTime(this.track, effectiveSec);
    const cue: PgsCue | null = cueIdx >= 0 ? this.track.cues[cueIdx]! : null;

    const videoRect = this.video.getBoundingClientRect();
    const canvasRect = this.canvas.getBoundingClientRect();

    const canvasCssW = Math.round(canvasRect.width || this.video.clientWidth);
    const canvasCssH = Math.round(canvasRect.height || this.video.clientHeight);
    if (canvasCssW <= 0 || canvasCssH <= 0) {
      return;
    }

    const rawDpr = typeof window !== 'undefined' ? window.devicePixelRatio : 1;
    const dpr = Number.isFinite(rawDpr) && rawDpr > 0 ? Math.min(rawDpr, 2) : 1;
    const backingW = Math.max(1, Math.round(canvasCssW * dpr));
    const backingH = Math.max(1, Math.round(canvasCssH * dpr));

    const intrinsicW = this.video.videoWidth || cue?.videoWidth || 1920;
    const intrinsicH = this.video.videoHeight || cue?.videoHeight || 1080;

    const contentRect = computeVideoContentRect({
      videoBoxWidth: videoRect.width || this.video.clientWidth,
      videoBoxHeight: videoRect.height || this.video.clientHeight,
      intrinsicWidth: intrinsicW,
      intrinsicHeight: intrinsicH,
      offsetX: videoRect.width > 0 && canvasRect.width > 0 ? videoRect.left - canvasRect.left : 0,
      offsetY: videoRect.height > 0 && canvasRect.height > 0 ? videoRect.top - canvasRect.top : 0,
    });

    const layoutUnchanged =
      backingW === this.lastBackingW &&
      backingH === this.lastBackingH &&
      Math.abs(contentRect.x - this.lastRectX) < 0.5 &&
      Math.abs(contentRect.y - this.lastRectY) < 0.5 &&
      Math.abs(contentRect.width - this.lastRectW) < 0.5 &&
      Math.abs(contentRect.height - this.lastRectH) < 0.5;

    if (!force && cueIdx === this.lastCueIdx && layoutUnchanged) {
      return;
    }

    if (this.canvas.width !== backingW || this.canvas.height !== backingH) {
      this.canvas.width = backingW;
      this.canvas.height = backingH;
    } else {
      this.ctx.clearRect(0, 0, backingW, backingH);
    }

    this.lastCueIdx = cueIdx;
    this.lastBackingW = backingW;
    this.lastBackingH = backingH;
    this.lastRectX = contentRect.x;
    this.lastRectY = contentRect.y;
    this.lastRectW = contentRect.width;
    this.lastRectH = contentRect.height;

    if (!cue || cue.objects.length === 0 || contentRect.width <= 0 || contentRect.height <= 0) {
      return;
    }

    const pgsW = cue.videoWidth > 0 ? cue.videoWidth : intrinsicW;
    const pgsH = cue.videoHeight > 0 ? cue.videoHeight : intrinsicH;
    const scaleX = (contentRect.width * dpr) / pgsW;
    const scaleY = (contentRect.height * dpr) / pgsH;
    const originX = contentRect.x * dpr;
    const originY = contentRect.y * dpr;

    this.ctx.imageSmoothingEnabled = true;
    this.ctx.imageSmoothingQuality = 'high';

    for (const obj of cue.objects) {
      const offCtx = this.ensureOffscreenContext(obj.width, obj.height);
      if (!offCtx || !this.offscreenCanvas) continue;

      const rgba = decodePgsObjectRgba(obj);
      const imageData = new ImageData(rgba, obj.width, obj.height);
      offCtx.putImageData(imageData, 0, 0);

      let sx = 0;
      let sy = 0;
      let sw = obj.width;
      let sh = obj.height;
      if (obj.crop) {
        sx = Math.max(0, Math.min(obj.width, obj.crop.x));
        sy = Math.max(0, Math.min(obj.height, obj.crop.y));
        sw = Math.max(0, Math.min(obj.width - sx, obj.crop.width));
        sh = Math.max(0, Math.min(obj.height - sy, obj.crop.height));
      }
      if (sw <= 0 || sh <= 0) continue;

      const dx = originX + obj.x * scaleX;
      const dy = originY + obj.y * scaleY;
      const dw = sw * scaleX;
      const dh = sh * scaleY;

      const win = obj.window;
      if (win && win.width > 0 && win.height > 0) {
        this.ctx.save();
        this.ctx.beginPath();
        this.ctx.rect(
          originX + win.x * scaleX,
          originY + win.y * scaleY,
          win.width * scaleX,
          win.height * scaleY,
        );
        this.ctx.clip();
        this.ctx.drawImage(this.offscreenCanvas, sx, sy, sw, sh, dx, dy, dw, dh);
        this.ctx.restore();
      } else {
        this.ctx.drawImage(this.offscreenCanvas, sx, sy, sw, sh, dx, dy, dw, dh);
      }
    }
  }
}
