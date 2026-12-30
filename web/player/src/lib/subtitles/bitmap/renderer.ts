// Shared overlay Canvas renderer for bitmap subtitles (Blu-ray PGS, DVD VobSub).
// Owns VideoFrameSync timing, GpuSubtitleCompositor lifecycle, layout/DPR caching,
// video-fit content rect calculation, time offset, HDR brightness, and repaint dedup,
// delegating format-specific fetching/decoding/cue lookup to a BitmapTrackSource.

import { VideoFrameSync, type VideoFrameSyncEvent } from '../frameSync.ts';
import {
  GpuSubtitleCompositor,
  type BitmapTextureSource,
  type GpuCompositorBackend,
  type SubtitleBitmapItem,
} from '../gpuCompositor.ts';

export interface VideoContentRect {
  readonly x: number;
  readonly y: number;
  readonly width: number;
  readonly height: number;
}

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

export function toBitmapTextureSource(obj: {
  readonly bitmap: ImageBitmap | null;
  readonly rgba: Uint8ClampedArray<ArrayBuffer> | null;
  readonly width: number;
  readonly height: number;
}): BitmapTextureSource | null {
  if (obj.bitmap) {
    return {
      kind: 'imageBitmap',
      bitmap: obj.bitmap,
      width: obj.width,
      height: obj.height,
    };
  }
  if (obj.rgba) {
    if (obj.rgba.length !== obj.width * obj.height * 4) {
      return null;
    }
    return {
      kind: 'rgba',
      data: obj.rgba,
      width: obj.width,
      height: obj.height,
    };
  }
  return null;
}

export interface BitmapTrackSourceContext {
  readonly signal: AbortSignal;
  readonly getInitialTimeSec: () => number;
  readonly requestRepaint: (force: boolean) => void;
  readonly evictTexture: (cacheKey: object | string) => void;
}

export interface BitmapCueResolution {
  readonly key: string;
  readonly items: readonly SubtitleBitmapItem[];
  /**
   * True when an active cue exists at this timestamp and is currently decoding
   * off-thread. Adjacent pending updates hold the previously painted frame on
   * screen rather than flashing a blank frame while the Worker settles.
   */
  readonly pending?: boolean;
  readonly fallbackIntrinsicWidth?: number;
  readonly fallbackIntrinsicHeight?: number;
}

export interface BitmapTrackSource {
  load(ctx: BitmapTrackSourceContext): Promise<void>;
  isReady(): boolean;
  resolveCue(effectiveSec: number, intrinsicW: number, intrinsicH: number): BitmapCueResolution;
  getDefaultIntrinsicDimensions(): { readonly width: number; readonly height: number };
  dispose(): void;
}

export interface BitmapSubtitleOverlayRendererOptions {
  readonly video: HTMLVideoElement;
  readonly canvas: HTMLCanvasElement;
  readonly source: BitmapTrackSource;
  readonly initialTimeSec?: number;
  readonly timeOffsetMs?: number;
  readonly videoFit?: SubtitleVideoFitMode;
  readonly brightness?: number;
}

export class BitmapSubtitleOverlayRenderer {
  private readonly video: HTMLVideoElement;
  private readonly canvas: HTMLCanvasElement;
  private readonly source: BitmapTrackSource;
  private readonly initialTimeSec: number;
  private readonly abortController = new AbortController();

  private awaitingInitialSeek: boolean;
  private timeOffsetMs = 0;
  private videoFit: SubtitleVideoFitMode = 'contain';
  private brightness: number | null = null;
  private compositor: GpuSubtitleCompositor | null = null;
  private frameSync: VideoFrameSync | null = null;
  private disposed = false;

  // Deduplication and layout cache to avoid per-frame forced layout reflows and redundant redraws.
  private lastCueKey = '';
  private hasVisibleItems = false;
  private lastActiveMediaTimeSec: number | null = null;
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

  constructor(options: BitmapSubtitleOverlayRendererOptions) {
    this.video = options.video;
    this.canvas = options.canvas;
    this.source = options.source;
    this.initialTimeSec =
      typeof options.initialTimeSec === 'number' &&
      Number.isFinite(options.initialTimeSec) &&
      options.initialTimeSec > 0
        ? options.initialTimeSec
        : 0;
    this.awaitingInitialSeek = this.initialTimeSec > 0 && this.video.currentTime < 0.001;
    this.timeOffsetMs = Number.isFinite(options.timeOffsetMs)
      ? Math.round(options.timeOffsetMs!)
      : 0;
    this.videoFit = options.videoFit ?? 'contain';
    this.canvas.style.pointerEvents = 'none';
    if (options.brightness !== undefined) {
      this.setBrightness(options.brightness);
    }
  }

  /** Active GPU/Canvas compositor backend once loaded, or null before load / after dispose. */
  get backend(): GpuCompositorBackend | null {
    return this.compositor?.backend ?? null;
  }

  setVideoFit(fit: SubtitleVideoFitMode): void {
    if (this.videoFit === fit) return;
    this.videoFit = fit;
    this.requestRepaint(true);
  }

  /**
   * Adjusts subtitle timing in milliseconds. Positive values delay subtitles
   * (appear later); negative values advance them.
   */
  setTimeOffsetMs(offsetMs: number): void {
    const next = Number.isFinite(offsetMs) ? Math.round(offsetMs) : 0;
    if (this.timeOffsetMs === next) return;
    this.timeOffsetMs = next;
    this.requestRepaint(true);
  }

  /**
   * Adjusts HDR/OLED luminance dimming (0.5..1.0) on the overlay canvas.
   */
  setBrightness(brightness: number): void {
    const clamped = Number.isFinite(brightness)
      ? Math.round(Math.min(1, Math.max(0.5, brightness)) * 100) / 100
      : 1;
    if (this.brightness === clamped) return;
    this.brightness = clamped;
    this.canvas.style.filter = clamped < 1 ? `brightness(${clamped})` : '';
  }

  async load(): Promise<void> {
    this.compositor = new GpuSubtitleCompositor({
      canvas: this.canvas,
    });

    await this.source.load({
      signal: this.abortController.signal,
      getInitialTimeSec: () => {
        const baseSec = Math.max(this.video.currentTime, this.initialTimeSec);
        return Math.max(0, baseSec - this.timeOffsetMs / 1000);
      },
      requestRepaint: (force) => this.requestRepaint(force),
      evictTexture: (key) => this.compositor?.evict(key),
    });

    if (this.disposed || this.abortController.signal.aborted) {
      return;
    }

    this.frameSync = new VideoFrameSync({
      video: this.video,
      observeElements: [this.video, this.canvas],
      onFrame: this.handleFrameSync,
    });
    this.frameSync.start();
    this.frameSync.requestImmediateRender({ force: true, layoutChanged: true });
  }

  dispose(): void {
    if (this.disposed) return;
    this.disposed = true;
    this.abortController.abort();

    this.frameSync?.stop();
    this.frameSync = null;

    this.source.dispose();

    this.compositor?.dispose();
    this.compositor = null;
  }

  private readonly handleFrameSync = (event: VideoFrameSyncEvent): void => {
    if (event.layoutChanged) {
      this.layoutDirty = true;
    }
    this.render(event.force, event.mediaTimeSec);
  };

  private requestRepaint(force: boolean): void {
    if (this.disposed) return;
    if (this.frameSync) {
      this.frameSync.requestImmediateRender({ force });
    } else {
      this.render(force);
    }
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
    if (this.disposed || !this.compositor || !this.source.isReady()) return;

    let rawTimeSec =
      explicitMediaTimeSec !== undefined && Number.isFinite(explicitMediaTimeSec)
        ? explicitMediaTimeSec
        : this.video.currentTime;
    if (this.awaitingInitialSeek) {
      if (rawTimeSec > 0.001 || (this.video.readyState >= 2 && !this.video.seeking)) {
        this.awaitingInitialSeek = false;
      } else {
        rawTimeSec = this.initialTimeSec;
      }
    }
    const effectiveSec = rawTimeSec - this.timeOffsetMs / 1000;

    const videoW = this.video.videoWidth || 0;
    const videoH = this.video.videoHeight || 0;
    const defaults = this.source.getDefaultIntrinsicDimensions();
    const prelimW = videoW || defaults.width;
    const prelimH = videoH || defaults.height;

    const resolution: BitmapCueResolution =
      effectiveSec < 0
        ? { key: 'before-zero', items: [] }
        : this.source.resolveCue(effectiveSec, prelimW, prelimH);

    // Fast path: skip forced DOM layout reads (getBoundingClientRect) on steady-state frames.
    if (
      !force &&
      !this.layoutDirty &&
      resolution.key === this.lastCueKey &&
      this.lastBackingW > 0 &&
      videoW === this.lastVideoW &&
      videoH === this.lastVideoH
    ) {
      if (this.hasVisibleItems) {
        this.lastActiveMediaTimeSec = effectiveSec;
      }
      return;
    }

    // Avoid blank-frame flicker on an unavoidable cache miss (e.g. burst or
    // rapid back-to-back cue): hold the currently displayed subtitle while the
    // Worker finishes decoding an adjacent cue (<= 2s delta). Distant seeks or
    // timestamps with no active cue (pending !== true) still clear cleanly.
    if (resolution.pending) {
      if (!this.hasVisibleItems) {
        return;
      }
      if (
        this.lastActiveMediaTimeSec !== null &&
        Math.abs(effectiveSec - this.lastActiveMediaTimeSec) <= 2.0
      ) {
        return;
      }
    }

    if (force || this.layoutDirty || this.cachedCanvasCssW <= 0 || this.cachedCanvasCssH <= 0) {
      if (!this.measureLayout()) {
        return;
      }
    }

    const dpr = this.cachedDpr;
    const backingW = Math.max(1, Math.round(this.cachedCanvasCssW * dpr));
    const backingH = Math.max(1, Math.round(this.cachedCanvasCssH * dpr));

    const intrinsicW = videoW || resolution.fallbackIntrinsicWidth || defaults.width;
    const intrinsicH = videoH || resolution.fallbackIntrinsicHeight || defaults.height;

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

    if (!force && resolution.key === this.lastCueKey && layoutUnchanged) {
      this.lastVideoW = videoW;
      this.lastVideoH = videoH;
      if (this.hasVisibleItems) {
        this.lastActiveMediaTimeSec = effectiveSec;
      }
      return;
    }

    this.lastCueKey = resolution.key;
    this.lastBackingW = backingW;
    this.lastBackingH = backingH;
    this.lastRectX = contentRect.x;
    this.lastRectY = contentRect.y;
    this.lastRectW = contentRect.width;
    this.lastRectH = contentRect.height;
    this.lastVideoW = videoW;
    this.lastVideoH = videoH;

    const backingContentRect: VideoContentRect = {
      x: contentRect.x * dpr,
      y: contentRect.y * dpr,
      width: contentRect.width * dpr,
      height: contentRect.height * dpr,
    };

    if (resolution.items.length === 0 || contentRect.width <= 0 || contentRect.height <= 0) {
      this.hasVisibleItems = false;
      this.lastActiveMediaTimeSec = null;
      this.compositor.render([], backingContentRect, backingW, backingH);
      return;
    }

    this.hasVisibleItems = true;
    this.lastActiveMediaTimeSec = effectiveSec;
    this.compositor.render(resolution.items, backingContentRect, backingW, backingH);
  }
}
