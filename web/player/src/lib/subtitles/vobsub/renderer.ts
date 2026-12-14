// Overlay Canvas renderer for DVD VobSub (GVOB) bitmap subtitles using unified
// VideoFrameSync frame-accurate timing and WebGL GPU bitmap compositing.

import { VideoFrameSync, type VideoFrameSyncEvent } from '../frameSync.ts';
import {
  GpuSubtitleCompositor,
  type GpuCompositorBackend,
  type SubtitleBitmapItem,
} from '../gpuCompositor.ts';
import {
  computeVideoContentRect,
  type SubtitleVideoFitMode,
  type VideoContentRect,
} from '../pgs/renderer.ts';
import {
  decodeVobSubCueRgba,
  findVobSubCueIndexAtTime,
  parseGvob,
  type VobSubCue,
  type VobSubTrack,
} from './parser.ts';

export interface VobSubCanvasRendererOptions {
  readonly video: HTMLVideoElement;
  readonly canvas: HTMLCanvasElement;
  readonly url: string;
  readonly timeOffsetMs?: number;
  readonly videoFit?: SubtitleVideoFitMode;
}

export class VobSubCanvasRenderer {
  private readonly video: HTMLVideoElement;
  private readonly canvas: HTMLCanvasElement;
  private readonly url: string;
  private readonly abortController = new AbortController();

  private timeOffsetMs = 0;
  private videoFit: SubtitleVideoFitMode = 'contain';
  private compositor: GpuSubtitleCompositor | null = null;
  private frameSync: VideoFrameSync | null = null;
  private track: VobSubTrack | null = null;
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
    this.video = options.video;
    this.canvas = options.canvas;
    this.url = options.url;
    this.timeOffsetMs = Number.isFinite(options.timeOffsetMs) ? Math.round(options.timeOffsetMs!) : 0;
    this.videoFit = options.videoFit ?? 'contain';
    this.canvas.style.pointerEvents = 'none';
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
   * Fetches the `GVOB` binary stream, parses its VobSub SPU cues, and attaches
   * frame-accurate playback and layout observers to render synchronized bitmap subtitles.
   */
  async load(): Promise<void> {
    this.compositor = new GpuSubtitleCompositor({
      canvas: this.canvas,
      onContextLost: () => this.requestRepaint(true),
      onContextRestored: () => this.requestRepaint(true),
    });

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
    this.frameSync = new VideoFrameSync({
      video: this.video,
      observeElements: [this.video, this.canvas],
      onFrame: this.handleFrameSync,
    });
    this.frameSync.start();
    this.frameSync.requestImmediateRender({ force: true, layoutChanged: true });
  }

  /**
   * Detaches all listeners/observers, aborts any in-flight fetch, releases GPU
   * textures, and clears the overlay canvas.
   */
  dispose(): void {
    if (this.disposed) return;
    this.disposed = true;
    this.abortController.abort();

    this.frameSync?.stop();
    this.frameSync = null;

    this.compositor?.dispose();
    this.compositor = null;

    this.track = null;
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

  private render(force: boolean, mediaTimeSec?: number): void {
    if (this.disposed || !this.track || !this.compositor) return;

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

    this.lastCueIdx = cueIdx;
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

    if (!cue || contentRect.width <= 0 || contentRect.height <= 0) {
      this.compositor.render([], backingContentRect, backingW, backingH);
      return;
    }

    const track = this.track;
    const vobW = track.canvasWidth > 0 ? track.canvasWidth : intrinsicW;
    const vobH = track.canvasHeight > 0 ? track.canvasHeight : intrinsicH;

    const item: SubtitleBitmapItem = {
      cacheKey: cue,
      sourceWidth: cue.width,
      sourceHeight: cue.height,
      x: cue.x,
      y: cue.y,
      subtitleSpaceWidth: vobW,
      subtitleSpaceHeight: vobH,
      decodeSource: () => {
        const rgba = decodeVobSubCueRgba(cue, track.paletteRgb);
        if (rgba.length !== cue.width * cue.height * 4) return null;
        return {
          kind: 'rgba',
          data: rgba,
          width: cue.width,
          height: cue.height,
        };
      },
    };

    this.compositor.render([item], backingContentRect, backingW, backingH);
  }
}
