// DVD VobSub (GVOB) bitmap subtitle track source and renderer wrapper over the
// shared BitmapSubtitleOverlayRenderer, with lazy off-main-thread Web Worker
// cue decoding and a bounded main-thread ImageBitmap LRU cache.

import {
  BitmapSubtitleOverlayRenderer,
  toBitmapTextureSource,
  type BitmapCueResolution,
  type BitmapTrackSource,
  type BitmapTrackSourceContext,
  type SubtitleVideoFitMode,
} from '../bitmap/renderer.ts';
import type { DecodedVobSubCueBitmap, ParsedVobSubTrack } from '../bitmap/worker.ts';
import {
  BitmapDecodeWorkerClient,
  disposeDecodedVobSubCueBitmap,
} from '../bitmap/workerClient.ts';
import type { GpuCompositorBackend, SubtitleBitmapItem } from '../gpuCompositor.ts';
import { findVobSubCueIndexAtTime } from './parser.ts';

export const DEFAULT_VOBSUB_DECODED_CUE_CACHE_SIZE = 10;

export interface VobSubTrackSourceOptions {
  readonly maxCachedCues?: number;
  readonly workerClient?: BitmapDecodeWorkerClient;
}

export class VobSubTrackSource implements BitmapTrackSource {
  private readonly url: string;
  private readonly workerClient: BitmapDecodeWorkerClient;
  private readonly ownsWorkerClient: boolean;
  private readonly maxCachedCues: number;
  private ctx: BitmapTrackSourceContext | null = null;
  private track: ParsedVobSubTrack | null = null;
  private readonly decodedCueCache = new Map<number, DecodedVobSubCueBitmap>();
  private readonly inflightCueDecodes = new Set<number>();
  private disposed = false;

  constructor(url: string, options?: VobSubTrackSourceOptions) {
    this.url = url;
    this.ownsWorkerClient = !options?.workerClient;
    this.workerClient = options?.workerClient ?? new BitmapDecodeWorkerClient();
    const configured = options?.maxCachedCues ?? DEFAULT_VOBSUB_DECODED_CUE_CACHE_SIZE;
    this.maxCachedCues = Number.isFinite(configured) && configured >= 1 ? Math.floor(configured) : 1;
  }

  /** Number of decoded cues currently retained in the bounded main-thread LRU cache. */
  get cachedCueCount(): number {
    return this.decodedCueCache.size;
  }

  getDefaultIntrinsicDimensions(): { readonly width: number; readonly height: number } {
    return {
      width: this.track?.canvasWidth || 720,
      height: this.track?.canvasHeight || 480,
    };
  }

  isReady(): boolean {
    return this.track !== null;
  }

  async load(ctx: BitmapTrackSourceContext): Promise<void> {
    this.ctx = ctx;

    let resp: Response;
    try {
      resp = await fetch(this.url, {
        signal: ctx.signal,
        credentials: 'omit',
      });
    } catch (err) {
      if (this.disposed || ctx.signal.aborted) {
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
      if (this.disposed || ctx.signal.aborted) {
        return;
      }
      throw err;
    }

    if (this.disposed || ctx.signal.aborted) {
      return;
    }

    const parsed = await this.workerClient.loadVobSub(buffer);
    if (this.disposed || ctx.signal.aborted) {
      this.workerClient.releaseVobSub(parsed.trackId);
      return;
    }
    this.track = parsed;
  }

  resolveCue(effectiveSec: number, intrinsicW: number, intrinsicH: number): BitmapCueResolution {
    const track = this.track;
    if (!track) {
      return { key: 'vobsub:none', items: [] };
    }

    const cueIdx = findVobSubCueIndexAtTime(track, effectiveSec);
    if (cueIdx < 0) {
      return { key: 'vobsub:-1', items: [] };
    }

    const cue = track.cues[cueIdx]!;
    let decoded = this.touchCachedCue(cueIdx);
    if (!decoded) {
      if (!this.workerClient.hasWorker) {
        // Synchronous inline fallback when Web Workers are unavailable (e.g. Node unit tests).
        decoded = this.workerClient.decodeVobSubCueSync(track.trackId, cueIdx);
        if (decoded) {
          this.putCachedCue(cueIdx, decoded);
        }
      } else {
        this.scheduleCueDecode(track.trackId, cueIdx);
        return {
          key: `vobsub:pending:${cueIdx}`,
          items: [],
          fallbackIntrinsicWidth: track.canvasWidth || undefined,
          fallbackIntrinsicHeight: track.canvasHeight || undefined,
        };
      }
    }

    if (!decoded) {
      return { key: `vobsub:empty:${cueIdx}`, items: [] };
    }

    const vobW = track.canvasWidth > 0 ? track.canvasWidth : intrinsicW;
    const vobH = track.canvasHeight > 0 ? track.canvasHeight : intrinsicH;

    const item: SubtitleBitmapItem = {
      cacheKey: decoded,
      sourceWidth: cue.width,
      sourceHeight: cue.height,
      x: cue.x,
      y: cue.y,
      subtitleSpaceWidth: vobW,
      subtitleSpaceHeight: vobH,
      decodeSource: () => toBitmapTextureSource(decoded),
    };

    return {
      key: `vobsub:${cueIdx}`,
      items: [item],
      fallbackIntrinsicWidth: track.canvasWidth || undefined,
      fallbackIntrinsicHeight: track.canvasHeight || undefined,
    };
  }

  dispose(): void {
    if (this.disposed) return;
    this.disposed = true;
    this.inflightCueDecodes.clear();
    for (const [, cached] of this.decodedCueCache) {
      this.ctx?.evictTexture(cached);
      disposeDecodedVobSubCueBitmap(cached);
    }
    this.decodedCueCache.clear();
    if (this.track) {
      this.workerClient.releaseVobSub(this.track.trackId);
      this.track = null;
    }
    if (this.ownsWorkerClient) {
      this.workerClient.dispose();
    }
    this.ctx = null;
  }

  private touchCachedCue(cueIdx: number): DecodedVobSubCueBitmap | null {
    const existing = this.decodedCueCache.get(cueIdx);
    if (!existing) {
      return null;
    }
    this.decodedCueCache.delete(cueIdx);
    this.decodedCueCache.set(cueIdx, existing);
    return existing;
  }

  private putCachedCue(cueIdx: number, decoded: DecodedVobSubCueBitmap): void {
    const prev = this.decodedCueCache.get(cueIdx);
    if (prev) {
      this.decodedCueCache.delete(cueIdx);
      if (prev !== decoded) {
        this.ctx?.evictTexture(prev);
        disposeDecodedVobSubCueBitmap(prev);
      }
    }
    this.decodedCueCache.set(cueIdx, decoded);

    while (this.decodedCueCache.size > this.maxCachedCues) {
      const oldest = this.decodedCueCache.entries().next();
      if (oldest.done) break;
      const [evictIdx, evictVal] = oldest.value;
      this.decodedCueCache.delete(evictIdx);
      this.ctx?.evictTexture(evictVal);
      disposeDecodedVobSubCueBitmap(evictVal);
    }
  }

  private scheduleCueDecode(trackId: number, cueIdx: number): void {
    if (this.disposed || this.inflightCueDecodes.has(cueIdx)) {
      return;
    }
    this.inflightCueDecodes.add(cueIdx);
    void this.workerClient
      .decodeVobSubCue(trackId, cueIdx)
      .then((decoded) => {
        this.inflightCueDecodes.delete(cueIdx);
        if (this.disposed || !this.track || this.track.trackId !== trackId) {
          disposeDecodedVobSubCueBitmap(decoded);
          return;
        }
        this.putCachedCue(cueIdx, decoded);
        this.ctx?.requestRepaint(true);
      })
      .catch(() => {
        this.inflightCueDecodes.delete(cueIdx);
      });
  }
}

export interface VobSubCanvasRendererOptions {
  readonly video: HTMLVideoElement;
  readonly canvas: HTMLCanvasElement;
  readonly url: string;
  readonly timeOffsetMs?: number;
  readonly videoFit?: SubtitleVideoFitMode;
  readonly brightness?: number;
}

export class VobSubCanvasRenderer {
  private readonly overlay: BitmapSubtitleOverlayRenderer;

  constructor(options: VobSubCanvasRendererOptions) {
    const source = new VobSubTrackSource(options.url);
    this.overlay = new BitmapSubtitleOverlayRenderer({
      video: options.video,
      canvas: options.canvas,
      source,
      timeOffsetMs: options.timeOffsetMs,
      videoFit: options.videoFit,
      brightness: options.brightness,
    });
  }

  get backend(): GpuCompositorBackend | null {
    return this.overlay.backend;
  }

  setVideoFit(fit: SubtitleVideoFitMode): void {
    this.overlay.setVideoFit(fit);
  }

  setTimeOffsetMs(offsetMs: number): void {
    this.overlay.setTimeOffsetMs(offsetMs);
  }

  setBrightness(brightness: number): void {
    this.overlay.setBrightness(brightness);
  }

  load(): Promise<void> {
    return this.overlay.load();
  }

  dispose(): void {
    this.overlay.dispose();
  }
}
