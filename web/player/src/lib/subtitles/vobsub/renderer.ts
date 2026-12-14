// Overlay Canvas renderer for DVD VobSub (GVOB) bitmap subtitles.

import { computeVideoContentRect, type SubtitleVideoFitMode } from '../pgs/renderer.ts';
import {
  decodeVobSubCueRgba,
  findVobSubCueIndexAtTime,
  parseGvob,
  type VobSubCue,
  type VobSubTrack,
} from './parser.ts';

interface VideoFrameCallbackMetadataLike {
  readonly mediaTime?: number;
}

type VideoWithFrameCallback = HTMLVideoElement & {
  requestVideoFrameCallback?: (
    callback: (now: DOMHighResTimeStamp, metadata: VideoFrameCallbackMetadataLike) => void,
  ) => number;
  cancelVideoFrameCallback?: (handle: number) => void;
};

export interface VobSubCanvasRendererOptions {
  readonly video: HTMLVideoElement;
  readonly canvas: HTMLCanvasElement;
  readonly url: string;
  readonly timeOffsetMs?: number;
  readonly videoFit?: SubtitleVideoFitMode;
}

export class VobSubCanvasRenderer {
  private readonly video: VideoWithFrameCallback;
  private readonly canvas: HTMLCanvasElement;
  private readonly url: string;
  private readonly abortController = new AbortController();

  private timeOffsetMs = 0;
  private videoFit: SubtitleVideoFitMode = 'contain';
  private ctx: CanvasRenderingContext2D | null = null;
  private offscreenCanvas: HTMLCanvasElement | null = null;
  private offscreenCtx: CanvasRenderingContext2D | null = null;
  private track: VobSubTrack | null = null;
  private resizeObserver: ResizeObserver | null = null;
  private rvfcId: number | null = null;
  private rafId: number | null = null;
  private disposed = false;

  // Deduplication and layout cache to avoid per-frame forced layout reflows and redundant redraws.
  private lastCueIdx = -2;
  private lastBackingW = 0;
  private lastBackingH = 0;
  private lastRectX = -1;
  private lastRectY = -1;
  private lastRectW = -1;
  private lastRectH = -1;
  private lastVideoW = -1;
  private lastVideoH = -1;
  private layoutDirty = true;
  private cachedCanvasCssW = 0;
  private cachedCanvasCssH = 0;
  private cachedVideoBoxW = 0;
  private cachedVideoBoxH = 0;
  private cachedOffsetX = 0;
  private cachedOffsetY = 0;
  private cachedDpr = 1;

  constructor(options: VobSubCanvasRendererOptions) {
    this.video = options.video as VideoWithFrameCallback;
    this.canvas = options.canvas;
    this.url = options.url;
    this.timeOffsetMs = Number.isFinite(options.timeOffsetMs) ? Math.round(options.timeOffsetMs!) : 0;
    this.videoFit = options.videoFit ?? 'contain';
    this.canvas.style.pointerEvents = 'none';
  }

  setVideoFit(fit: SubtitleVideoFitMode): void {
    if (this.videoFit === fit) return;
    this.videoFit = fit;
    this.render(true);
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
   * Fetches the `GVOB` binary stream, parses its VobSub SPU cues, and attaches
   * playback and layout observers to render synchronized bitmap subtitles.
   */
  async load(): Promise<void> {
    const ctx =
      this.canvas.getContext('2d', { alpha: true, desynchronized: true }) ??
      this.canvas.getContext('2d');
    if (!ctx) {
      throw new Error('Unable to acquire 2D canvas context for VobSub subtitles');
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

    this.track = parseGvob(buffer);
    this.attachListeners();
    this.render(true);

    if (!this.video.paused && !this.video.ended) {
      this.startSyncLoop();
    }
  }

  /**
   * Detaches all listeners/observers, aborts any in-flight fetch, and clears the overlay canvas.
   */
  dispose(): void {
    if (this.disposed) return;
    this.disposed = true;
    this.abortController.abort();
    this.stopSyncLoop();
    this.detachListeners();

    if (this.ctx && this.canvas.width > 0 && this.canvas.height > 0) {
      this.ctx.clearRect(0, 0, this.canvas.width, this.canvas.height);
    }
    // Shrink backing stores to 0x0 to release GPU framebuffer memory when disposed.
    this.canvas.width = 0;
    this.canvas.height = 0;
    if (this.offscreenCanvas) {
      this.offscreenCanvas.width = 0;
      this.offscreenCanvas.height = 0;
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
    this.layoutDirty = true;
    this.render(true);
  };

  private readonly onPlay = (): void => {
    this.render(false);
    this.startSyncLoop();
  };

  private readonly onPauseOrEnded = (): void => {
    this.stopSyncLoop();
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
        this.layoutDirty = true;
        this.render(true);
      });
      this.resizeObserver.observe(this.video);
      if ((this.canvas as unknown) !== (this.video as unknown)) {
        this.resizeObserver.observe(this.canvas);
      }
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

  private startSyncLoop(): void {
    if (this.disposed) return;

    if (typeof this.video.requestVideoFrameCallback === 'function') {
      if (this.rvfcId !== null) return;
      const onFrame = (
        _now: DOMHighResTimeStamp,
        metadata: VideoFrameCallbackMetadataLike,
      ): void => {
        this.rvfcId = null;
        if (this.disposed) return;
        const mediaSec =
          typeof metadata?.mediaTime === 'number' && Number.isFinite(metadata.mediaTime)
            ? metadata.mediaTime
            : this.video.currentTime;
        this.render(false, mediaSec);
        if (!this.video.paused && !this.video.ended && this.video.requestVideoFrameCallback) {
          this.rvfcId = this.video.requestVideoFrameCallback(onFrame);
        }
      };
      this.rvfcId = this.video.requestVideoFrameCallback(onFrame);
      return;
    }

    if (this.rafId !== null || typeof requestAnimationFrame !== 'function') {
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

  private stopSyncLoop(): void {
    if (this.rvfcId !== null && typeof this.video.cancelVideoFrameCallback === 'function') {
      this.video.cancelVideoFrameCallback(this.rvfcId);
    }
    this.rvfcId = null;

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

  private measureLayout(): boolean {
    const videoRect = this.video.getBoundingClientRect();
    const canvasRect = this.canvas.getBoundingClientRect();
    const canvasCssW = Math.round(canvasRect.width || this.video.clientWidth);
    const canvasCssH = Math.round(canvasRect.height || this.video.clientHeight);
    if (canvasCssW <= 0 || canvasCssH <= 0) {
      this.layoutDirty = true;
      return false;
    }
    const rawDpr = typeof window !== 'undefined' ? window.devicePixelRatio : 1;
    this.cachedDpr = Number.isFinite(rawDpr) && rawDpr > 0 ? Math.min(rawDpr, 2) : 1;
    this.cachedCanvasCssW = canvasCssW;
    this.cachedCanvasCssH = canvasCssH;
    this.cachedVideoBoxW = videoRect.width || this.video.clientWidth;
    this.cachedVideoBoxH = videoRect.height || this.video.clientHeight;
    this.cachedOffsetX =
      videoRect.width > 0 && canvasRect.width > 0 ? videoRect.left - canvasRect.left : 0;
    this.cachedOffsetY =
      videoRect.height > 0 && canvasRect.height > 0 ? videoRect.top - canvasRect.top : 0;
    this.layoutDirty = false;
    return true;
  }

  private render(force: boolean, mediaTimeSec?: number): void {
    if (this.disposed || !this.track || !this.ctx) return;

    const currentSec =
      mediaTimeSec !== undefined && Number.isFinite(mediaTimeSec)
        ? mediaTimeSec
        : this.video.currentTime;
    const effectiveSec = currentSec - this.timeOffsetMs / 1000;
    const cueIdx = effectiveSec < 0 ? -1 : findVobSubCueIndexAtTime(this.track, effectiveSec);
    const cue: VobSubCue | null = cueIdx >= 0 ? this.track.cues[cueIdx]! : null;

    const videoW = this.video.videoWidth || 0;
    const videoH = this.video.videoHeight || 0;

    // Fast path: skip forced DOM layout reads (getBoundingClientRect) on steady-state frames.
    if (
      !force &&
      !this.layoutDirty &&
      cueIdx === this.lastCueIdx &&
      this.lastBackingW > 0 &&
      videoW === this.lastVideoW &&
      videoH === this.lastVideoH
    ) {
      return;
    }

    if (force || this.layoutDirty || this.cachedCanvasCssW <= 0 || this.cachedCanvasCssH <= 0) {
      if (!this.measureLayout()) {
        return;
      }
    }

    const dpr = this.cachedDpr;
    const backingW = Math.max(1, Math.round(this.cachedCanvasCssW * dpr));
    const backingH = Math.max(1, Math.round(this.cachedCanvasCssH * dpr));

    const intrinsicW = videoW || this.track.canvasWidth || 720;
    const intrinsicH = videoH || this.track.canvasHeight || 480;

    const contentRect = computeVideoContentRect({
      videoBoxWidth: this.cachedVideoBoxW,
      videoBoxHeight: this.cachedVideoBoxH,
      intrinsicWidth: intrinsicW,
      intrinsicHeight: intrinsicH,
      offsetX: this.cachedOffsetX,
      offsetY: this.cachedOffsetY,
      videoFit: this.videoFit,
    });

    const layoutUnchanged =
      backingW === this.lastBackingW &&
      backingH === this.lastBackingH &&
      Math.abs(contentRect.x - this.lastRectX) < 0.5 &&
      Math.abs(contentRect.y - this.lastRectY) < 0.5 &&
      Math.abs(contentRect.width - this.lastRectW) < 0.5 &&
      Math.abs(contentRect.height - this.lastRectH) < 0.5;

    if (!force && cueIdx === this.lastCueIdx && layoutUnchanged) {
      this.lastVideoW = videoW;
      this.lastVideoH = videoH;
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
    this.lastVideoW = videoW;
    this.lastVideoH = videoH;

    if (!cue || contentRect.width <= 0 || contentRect.height <= 0) {
      return;
    }

    const vobW = this.track.canvasWidth > 0 ? this.track.canvasWidth : intrinsicW;
    const vobH = this.track.canvasHeight > 0 ? this.track.canvasHeight : intrinsicH;
    const scaleX = (contentRect.width * dpr) / vobW;
    const scaleY = (contentRect.height * dpr) / vobH;
    const originX = contentRect.x * dpr;
    const originY = contentRect.y * dpr;

    const offCtx = this.ensureOffscreenContext(cue.width, cue.height);
    if (!offCtx || !this.offscreenCanvas) return;

    const rgba = decodeVobSubCueRgba(cue, this.track.paletteRgb);
    if (rgba.length !== cue.width * cue.height * 4) return;

    const imageData = new ImageData(rgba, cue.width, cue.height);
    offCtx.putImageData(imageData, 0, 0);

    this.ctx.imageSmoothingEnabled = true;
    this.ctx.imageSmoothingQuality = 'high';

    const dx = originX + cue.x * scaleX;
    const dy = originY + cue.y * scaleY;
    const dw = cue.width * scaleX;
    const dh = cue.height * scaleY;
    this.ctx.drawImage(this.offscreenCanvas, 0, 0, cue.width, cue.height, dx, dy, dw, dh);
  }
}
