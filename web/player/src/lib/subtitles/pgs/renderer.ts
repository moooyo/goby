// Overlay Canvas renderer for Blu-ray PGS (.sup) bitmap subtitles with
// Epoch-aligned chunked sliding-window streaming, dedicated Web Worker decoding,
// unified VideoFrameSync frame-accurate timing, and WebGL GPU bitmap compositing.

import { VideoFrameSync, type VideoFrameSyncEvent } from '../frameSync.ts';
import {
  GpuSubtitleCompositor,
  type BitmapTextureSource,
  type GpuCompositorBackend,
  type SubtitleBitmapItem,
} from '../gpuCompositor.ts';
import type { DecodedPgsCue, DecodedPgsObject, DecodedPgsTrack } from './worker.ts';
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
  private readonly video: HTMLVideoElement;
  private readonly canvas: HTMLCanvasElement;
  private readonly url: string;
  private readonly manifestUrl: string | null;
  private readonly resolveWindowUrl: (rawUrl: string) => string;
  private readonly abortController = new AbortController();
  private readonly workerClient = new PgsDecodeWorkerClient();

  private timeOffsetMs = 0;
  private videoFit: SubtitleVideoFitMode = 'contain';
  private compositor: GpuSubtitleCompositor | null = null;
  private frameSync: VideoFrameSync | null = null;

  // Full-track mode (fallback when no chunked manifest is available).
  private fullTrack: DecodedPgsTrack | null = null;

  // Chunked sliding-window streaming state.
  private manifest: PgsWindowManifest | null = null;
  private manifestWindowSet = new Set<number>();
  private readonly loadedWindows = new Map<number, DecodedPgsTrack>();
  private readonly inflightWindows = new Map<number, AbortController>();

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
    this.video = options.video;
    this.canvas = options.canvas;
    this.url = options.url;
    this.manifestUrl = options.manifestUrl?.trim() ? options.manifestUrl.trim() : null;
    this.resolveWindowUrl = options.resolveWindowUrl ?? ((raw) => raw);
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
   * Loads the chunked PGS streaming manifest (falling back to full-file `.sup`
   * fetch when unavailable), decodes initial cues in a Web Worker, and attaches
   * frame-accurate playback and layout observers.
   */
  async load(): Promise<void> {
    this.compositor = new GpuSubtitleCompositor({
      canvas: this.canvas,
      onContextLost: () => this.requestRepaint(true),
      onContextRestored: () => this.requestRepaint(true),
    });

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
      const initialSec = Math.max(0, this.video.currentTime - this.timeOffsetMs / 1000);
      await this.ensureWindowsForTime(initialSec, true);
      if (this.disposed) return;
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
    }

    this.frameSync = new VideoFrameSync({
      video: this.video,
      observeElements: [this.video, this.canvas],
      onFrame: this.handleFrameSync,
    });
    this.frameSync.start();
    this.frameSync.requestImmediateRender({ force: true, layoutChanged: true });
  }

  /**
   * Detaches all listeners/observers, aborts in-flight fetches, terminates the
   * decode worker, releases ImageBitmaps and GPU textures, and clears the overlay canvas.
   */
  dispose(): void {
    if (this.disposed) return;
    this.disposed = true;
    this.abortController.abort();
    for (const [, ac] of this.inflightWindows) {
      ac.abort();
    }
    this.inflightWindows.clear();

    this.frameSync?.stop();
    this.frameSync = null;
    this.workerClient.dispose();

    disposeDecodedPgsTrack(this.fullTrack);
    this.fullTrack = null;
    for (const [, track] of this.loadedWindows) {
      disposeDecodedPgsTrack(track);
    }
    this.loadedWindows.clear();
    this.manifest = null;
    this.manifestWindowSet.clear();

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

  private evictTrackTextures(track: DecodedPgsTrack): void {
    if (!this.compositor) return;
    for (const cue of track.cues) {
      for (const obj of cue.objects) {
        this.compositor.evict(obj);
      }
    }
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

    // Evict decoded windows outside [curWin-1, curWin+1] to keep RAM and VRAM bounded.
    for (const [winIdx, track] of this.loadedWindows) {
      if (winIdx < keepMin || winIdx > keepMax) {
        this.evictTrackTextures(track);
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
        this.evictTrackTextures(prev);
        disposeDecodedPgsTrack(prev);
      }
      this.loadedWindows.set(winIdx, decoded);
      this.requestRepaint(true);
    } catch {
      // Aborted seek or transient window fetch failure: ignore cleanly.
    } finally {
      this.abortController.signal.removeEventListener('abort', onMasterAbort);
      if (this.inflightWindows.get(winIdx) === ac) {
        this.inflightWindows.delete(winIdx);
      }
    }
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

  private static toBitmapSource(obj: DecodedPgsObject): BitmapTextureSource | null {
    if (obj.bitmap) {
      return {
        kind: 'imageBitmap',
        bitmap: obj.bitmap,
        width: obj.width,
        height: obj.height,
      };
    }
    if (obj.rgba) {
      return {
        kind: 'rgba',
        data: obj.rgba,
        width: obj.width,
        height: obj.height,
      };
    }
    return null;
  }

  private render(force: boolean, explicitMediaTimeSec?: number): void {
    if (this.disposed || !this.compositor) return;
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

    this.lastCueKey = cueKey;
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

    if (!cue || cue.objects.length === 0 || contentRect.width <= 0 || contentRect.height <= 0) {
      this.compositor.render([], backingContentRect, backingW, backingH);
      return;
    }

    const pgsW = cue.videoWidth > 0 ? cue.videoWidth : intrinsicW;
    const pgsH = cue.videoHeight > 0 ? cue.videoHeight : intrinsicH;

    const items: SubtitleBitmapItem[] = cue.objects.map((obj) => ({
      cacheKey: obj,
      sourceWidth: obj.width,
      sourceHeight: obj.height,
      x: obj.x,
      y: obj.y,
      subtitleSpaceWidth: pgsW,
      subtitleSpaceHeight: pgsH,
      crop: obj.crop,
      clipRect: obj.window,
      decodeSource: () => PgsCanvasRenderer.toBitmapSource(obj),
    }));

    this.compositor.render(items, backingContentRect, backingW, backingH);
  }
}
