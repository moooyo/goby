// Overlay Canvas renderer for Blu-ray PGS (.sup) bitmap subtitles with
// Epoch-aligned chunked sliding-window streaming, dedicated Web Worker decoding,
// and requestVideoFrameCallback frame-accurate synchronization.

import type { DecodedPgsCue, DecodedPgsTrack } from './worker.ts';
import { disposeDecodedPgsTrack, PgsDecodeWorkerClient } from './workerClient.ts';

export interface VideoContentRect {
  readonly x: number;
  readonly y: number;
  readonly width: number;
  readonly height: number;
}

export interface PgsWindowManifestEntry {
  readonly index: number;
  readonly start_ms: number;
  readonly end_ms: number;
  readonly byte_offset: number;
  readonly byte_length: number;
  readonly cue_count: number;
}

export interface PgsWindowManifest {
  readonly version: number;
  readonly window_ms: number;
  readonly duration_ms: number;
  readonly total_bytes: number;
  readonly windows: readonly PgsWindowManifestEntry[];
  readonly window_url_template: string;
}

type VideoWithRVFC = HTMLVideoElement & {
  requestVideoFrameCallback?: (
    callback: (now: DOMHighResTimeStamp, metadata: { mediaTime: number }) => void,
  ) => number;
  cancelVideoFrameCallback?: (handle: number) => void;
};

export type SubtitleVideoFitMode = 'contain' | 'cover' | 'fill';

/**
 * Computes the rendered video content rectangle inside an overlay canvas,
 * accounting for `object-fit` (`contain` / `cover` / `fill`) and any offset
 * between the `<video>` element and the overlay `<canvas>`.
 */
export function computeVideoContentRect(params: {
  readonly videoBoxWidth: number;
  readonly videoBoxHeight: number;
  readonly intrinsicWidth: number;
  readonly intrinsicHeight: number;
  readonly offsetX?: number;
  readonly offsetY?: number;
  readonly videoFit?: SubtitleVideoFitMode;
}): VideoContentRect {
  const {
    videoBoxWidth,
    videoBoxHeight,
    intrinsicWidth,
    intrinsicHeight,
    offsetX = 0,
    offsetY = 0,
    videoFit = 'contain',
  } = params;

  if (videoBoxWidth <= 0 || videoBoxHeight <= 0) {
    return { x: offsetX, y: offsetY, width: 0, height: 0 };
  }

  if (videoFit === 'fill' || intrinsicWidth <= 0 || intrinsicHeight <= 0) {
    return { x: offsetX, y: offsetY, width: videoBoxWidth, height: videoBoxHeight };
  }

  const videoAspect = intrinsicWidth / intrinsicHeight;
  const boxAspect = videoBoxWidth / videoBoxHeight;

  if (videoFit === 'cover') {
    if (videoAspect > boxAspect) {
      const width = videoBoxHeight * videoAspect;
      return {
        x: offsetX + (videoBoxWidth - width) / 2,
        y: offsetY,
        width,
        height: videoBoxHeight,
      };
    }
    const height = videoBoxWidth / videoAspect;
    return {
      x: offsetX,
      y: offsetY + (videoBoxHeight - height) / 2,
      width: videoBoxWidth,
      height,
    };
  }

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

export function findDecodedPgsCueAtTime(
  track: DecodedPgsTrack,
  timeSec: number,
): { index: number; cue: DecodedPgsCue | null } {
  const cues = track.cues;
  if (cues.length === 0 || !Number.isFinite(timeSec) || timeSec < 0) {
    return { index: -1, cue: null };
  }
  let lo = 0;
  let hi = cues.length - 1;
  let best = -1;
  while (lo <= hi) {
    const mid = (lo + hi) >>> 1;
    if (cues[mid]!.startSec <= timeSec) {
      best = mid;
      lo = mid + 1;
    } else {
      hi = mid - 1;
    }
  }
  if (best < 0) {
    return { index: -1, cue: null };
  }
  const cue = cues[best]!;
  return { index: best, cue };
}

export interface PgsCanvasRendererOptions {
  readonly video: HTMLVideoElement;
  readonly canvas: HTMLCanvasElement;
  readonly url: string;
  readonly manifestUrl?: string;
  readonly resolveWindowUrl?: (rawUrl: string) => string;
  readonly timeOffsetMs?: number;
  readonly videoFit?: SubtitleVideoFitMode;
}

export class PgsCanvasRenderer {
  private readonly video: VideoWithRVFC;
  private readonly canvas: HTMLCanvasElement;
  private readonly url: string;
  private readonly manifestUrl: string | null;
  private readonly resolveWindowUrl: (rawUrl: string) => string;
  private readonly abortController = new AbortController();
  private readonly workerClient = new PgsDecodeWorkerClient();

  private timeOffsetMs = 0;
  private videoFit: SubtitleVideoFitMode = 'contain';
  private ctx: CanvasRenderingContext2D | null = null;
  private offscreenCanvas: HTMLCanvasElement | null = null;
  private offscreenCtx: CanvasRenderingContext2D | null = null;

  // Full-track mode (fallback when no chunked manifest is available).
  private fullTrack: DecodedPgsTrack | null = null;

  // Chunked sliding-window streaming state.
  private manifest: PgsWindowManifest | null = null;
  private manifestWindowSet = new Set<number>();
  private readonly loadedWindows = new Map<number, DecodedPgsTrack>();
  private readonly inflightWindows = new Map<number, AbortController>();

  private resizeObserver: ResizeObserver | null = null;
  private rafId: number | null = null;
  private rvfcId: number | null = null;
  private disposed = false;

  // Deduplication and layout cache to avoid per-frame forced layout reflows and redundant redraws.
  private lastCueKey = '';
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

  constructor(options: PgsCanvasRendererOptions) {
    this.video = options.video as VideoWithRVFC;
    this.canvas = options.canvas;
    this.url = options.url;
    this.manifestUrl = options.manifestUrl?.trim() ? options.manifestUrl.trim() : null;
    this.resolveWindowUrl = options.resolveWindowUrl ?? ((raw) => raw);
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
   * Loads the chunked PGS streaming manifest (falling back to full-file `.sup`
   * fetch when unavailable), decodes initial cues in a Web Worker, and attaches
   * frame-accurate playback and layout observers.
   */
  async load(): Promise<void> {
    const ctx =
      this.canvas.getContext('2d', { alpha: true, desynchronized: true }) ??
      this.canvas.getContext('2d');
    if (!ctx) {
      throw new Error('Unable to acquire 2D canvas context for PGS subtitles');
    }
    this.ctx = ctx;

    let chunkedReady = false;
    if (this.manifestUrl) {
      try {
        const mResp = await fetch(this.manifestUrl, {
          signal: this.abortController.signal,
          credentials: 'omit',
        });
        if (mResp.ok) {
          const parsed = (await mResp.json()) as PgsWindowManifest;
          if (parsed && parsed.window_ms > 0 && Array.isArray(parsed.windows) && parsed.window_url_template) {
            this.manifest = parsed;
            this.manifestWindowSet = new Set(parsed.windows.map((w) => w.index));
            chunkedReady = true;
          }
        }
      } catch (err) {
        if (this.disposed || this.abortController.signal.aborted) {
          return;
        }
        // Fall through to full-file .sup fetch if manifest endpoint is unavailable.
        void err;
      }
    }

    if (this.disposed || this.abortController.signal.aborted) {
      return;
    }

    if (chunkedReady && this.manifest) {
      this.attachListeners();
      const initialSec = Math.max(0, this.video.currentTime - this.timeOffsetMs / 1000);
      await this.ensureWindowsForTime(initialSec, true);
      if (this.disposed) return;
      this.render(true);
    } else {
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
      const decoded = await this.workerClient.decode(buffer);
      if (this.disposed || this.abortController.signal.aborted) {
        disposeDecodedPgsTrack(decoded);
        return;
      }
      this.fullTrack = decoded;
      this.attachListeners();
      this.render(true);
    }

    if (!this.video.paused && !this.video.ended) {
      this.startSyncLoop();
    }
  }

  /**
   * Detaches all listeners/observers, aborts in-flight fetches, terminates the
   * decode worker, releases ImageBitmaps, and clears the overlay canvas.
   */
  dispose(): void {
    if (this.disposed) return;
    this.disposed = true;
    this.abortController.abort();
    for (const [, ac] of this.inflightWindows) {
      ac.abort();
    }
    this.inflightWindows.clear();
    this.stopSyncLoop();
    this.detachListeners();
    this.workerClient.dispose();

    disposeDecodedPgsTrack(this.fullTrack);
    this.fullTrack = null;
    for (const [, track] of this.loadedWindows) {
      disposeDecodedPgsTrack(track);
    }
    this.loadedWindows.clear();
    this.manifest = null;
    this.manifestWindowSet.clear();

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

    this.ctx = null;
    this.offscreenCtx = null;
    this.offscreenCanvas = null;
  }

  private readonly onMediaSync = (): void => {
    this.render(false);
  };

  private readonly onSeeked = (): void => {
    this.render(true);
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
    this.video.addEventListener('seeked', this.onSeeked);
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
    this.video.removeEventListener('seeked', this.onSeeked);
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

    // Prefer requestVideoFrameCallback for exact mediaTime frame sync.
    if (typeof this.video.requestVideoFrameCallback === 'function') {
      if (this.rvfcId !== null) return;
      const onFrame = (_now: DOMHighResTimeStamp, meta: { mediaTime: number }): void => {
        this.rvfcId = null;
        if (this.disposed || this.video.paused || this.video.ended) {
          return;
        }
        this.render(false, meta.mediaTime);
        this.rvfcId = this.video.requestVideoFrameCallback!(onFrame);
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

  private windowIndexForSec(timeSec: number): number {
    if (!this.manifest || this.manifest.window_ms <= 0) return 0;
    return Math.max(0, Math.floor((timeSec * 1000) / this.manifest.window_ms));
  }

  private async ensureWindowsForTime(timeSec: number, awaitCurrent: boolean): Promise<void> {
    if (!this.manifest || this.disposed) return;
    const curWin = this.windowIndexForSec(timeSec);
    const keepMin = Math.max(0, curWin - 1);
    const keepMax = curWin + 1;

    // Evict decoded windows outside [curWin-1, curWin+1] to keep memory bounded (~1-2 MB).
    for (const [winIdx, track] of this.loadedWindows) {
      if (winIdx < keepMin || winIdx > keepMax) {
        disposeDecodedPgsTrack(track);
        this.loadedWindows.delete(winIdx);
      }
    }
    // Abort stale in-flight fetches after a distant seek.
    for (const [winIdx, ac] of this.inflightWindows) {
      if (winIdx < keepMin || winIdx > keepMax) {
        ac.abort();
        this.inflightWindows.delete(winIdx);
      }
    }

    const targets = [curWin, curWin + 1];
    let curPromise: Promise<void> | null = null;
    for (const winIdx of targets) {
      if (!this.manifestWindowSet.has(winIdx)) continue;
      if (this.loadedWindows.has(winIdx) || this.inflightWindows.has(winIdx)) continue;
      const p = this.fetchAndDecodeWindow(winIdx);
      if (winIdx === curWin) {
        curPromise = p;
      }
    }

    if (awaitCurrent && curPromise) {
      await curPromise;
    }
  }

  private async fetchAndDecodeWindow(winIdx: number): Promise<void> {
    if (!this.manifest || this.disposed) return;
    const ac = new AbortController();
    this.inflightWindows.set(winIdx, ac);

    const onMasterAbort = (): void => ac.abort();
    this.abortController.signal.addEventListener('abort', onMasterAbort, { once: true });

    try {
      const rawUrl = this.manifest.window_url_template.replace('{window}', String(winIdx));
      const resolvedUrl = this.resolveWindowUrl(rawUrl);
      const resp = await fetch(resolvedUrl, {
        signal: ac.signal,
        credentials: 'omit',
      });
      if (!resp.ok) {
        return;
      }
      const buffer = await resp.arrayBuffer();
      if (this.disposed || ac.signal.aborted) {
        return;
      }
      const decoded = await this.workerClient.decode(buffer);
      if (this.disposed || ac.signal.aborted) {
        disposeDecodedPgsTrack(decoded);
        return;
      }
      const prev = this.loadedWindows.get(winIdx);
      if (prev) {
        disposeDecodedPgsTrack(prev);
      }
      this.loadedWindows.set(winIdx, decoded);
      this.render(true);
    } catch {
      // Aborted seek or transient window fetch failure: ignore cleanly.
    } finally {
      this.abortController.signal.removeEventListener('abort', onMasterAbort);
      if (this.inflightWindows.get(winIdx) === ac) {
        this.inflightWindows.delete(winIdx);
      }
    }
  }

  private ensureOffscreenContext(width: number, height: number): CanvasRenderingContext2D | null {
    if (!this.offscreenCanvas) {
      if (typeof document === 'undefined' || typeof document.createElement !== 'function') {
        return null;
      }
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

  private resolveCueForTime(effectiveSec: number): { key: string; cue: DecodedPgsCue | null } {
    if (this.manifest) {
      void this.ensureWindowsForTime(effectiveSec, false);
      const curWin = this.windowIndexForSec(effectiveSec);
      const winTrack = this.loadedWindows.get(curWin);
      if (!winTrack) {
        return { key: `w${curWin}:none`, cue: null };
      }
      const found = findDecodedPgsCueAtTime(winTrack, effectiveSec);
      return { key: `w${curWin}:${found.index}`, cue: found.cue };
    }
    if (!this.fullTrack) {
      return { key: 'full:none', cue: null };
    }
    const found = findDecodedPgsCueAtTime(this.fullTrack, effectiveSec);
    return { key: `full:${found.index}`, cue: found.cue };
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

  private render(force: boolean, explicitMediaTimeSec?: number): void {
    if (this.disposed || !this.ctx) return;
    if (!this.manifest && !this.fullTrack) return;

    const rawTimeSec =
      explicitMediaTimeSec !== undefined && Number.isFinite(explicitMediaTimeSec)
        ? explicitMediaTimeSec
        : this.video.currentTime;
    const effectiveSec = rawTimeSec - this.timeOffsetMs / 1000;
    const { key: cueKey, cue } =
      effectiveSec < 0 ? { key: 'before-zero', cue: null } : this.resolveCueForTime(effectiveSec);

    const videoW = this.video.videoWidth || 0;
    const videoH = this.video.videoHeight || 0;

    // Fast path: skip forced DOM layout reads (getBoundingClientRect) on steady-state frames.
    if (
      !force &&
      !this.layoutDirty &&
      cueKey === this.lastCueKey &&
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

    const intrinsicW = videoW || cue?.videoWidth || 1920;
    const intrinsicH = videoH || cue?.videoHeight || 1080;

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

    if (!force && cueKey === this.lastCueKey && layoutUnchanged) {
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

    this.lastCueKey = cueKey;
    this.lastBackingW = backingW;
    this.lastBackingH = backingH;
    this.lastRectX = contentRect.x;
    this.lastRectY = contentRect.y;
    this.lastRectW = contentRect.width;
    this.lastRectH = contentRect.height;
    this.lastVideoW = videoW;
    this.lastVideoH = videoH;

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

      let source: CanvasImageSource | null = obj.bitmap;
      if (!source && obj.rgba) {
        const offCtx = this.ensureOffscreenContext(obj.width, obj.height);
        if (!offCtx || !this.offscreenCanvas) continue;
        const imageData = new ImageData(obj.rgba, obj.width, obj.height);
        offCtx.putImageData(imageData, 0, 0);
        source = this.offscreenCanvas;
      }
      if (!source) continue;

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
        this.ctx.drawImage(source, sx, sy, sw, sh, dx, dy, dw, dh);
        this.ctx.restore();
      } else {
        this.ctx.drawImage(source, sx, sy, sw, sh, dx, dy, dw, dh);
      }
    }
  }
}
