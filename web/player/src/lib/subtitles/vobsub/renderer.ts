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
import type { DecodedVobSubCueBitmap, ParsedVobSubTrack } from '../bitmap/decodeCore.ts';
import {
  acquireSharedBitmapDecodeWorker,
  BitmapDecodeWorkerClient,
  DecodedCueLru,
  disposeDecodedVobSubCueBitmap,
  releaseSharedBitmapDecodeWorker,
} from '../bitmap/workerClient.ts';
import type { GpuCompositorBackend, SubtitleBitmapItem } from '../gpuCompositor.ts';

function findParsedVobSubCueIndexAtTime(track: ParsedVobSubTrack, timeSec: number): number {
  const cues = track.cues;
  if (cues.length === 0 || !Number.isFinite(timeSec) || timeSec < 0) return -1;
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
  if (best < 0) return -1;
  return timeSec < cues[best]!.endSec ? best : -1;
}

export const DEFAULT_VOBSUB_DECODED_CUE_CACHE_SIZE = 10;

export interface VobSubTrackSourceOptions {
  readonly maxCachedCues?: number;
  readonly workerClient?: BitmapDecodeWorkerClient;
}

export class VobSubTrackSource implements BitmapTrackSource {
  private readonly url: string;
  private readonly workerClient: BitmapDecodeWorkerClient;
  private readonly usesSharedWorker: boolean;
  private readonly decodedCueCache: DecodedCueLru<number, DecodedVobSubCueBitmap>;
  private readonly failedCues = new Set<number>();
  private ctx: BitmapTrackSourceContext | null = null;
  private track: ParsedVobSubTrack | null = null;
  private disposed = false;

  constructor(url: string, options?: VobSubTrackSourceOptions) {
    this.url = url;
    this.usesSharedWorker = !options?.workerClient;
    this.workerClient = options?.workerClient ?? acquireSharedBitmapDecodeWorker();
    const configured = options?.maxCachedCues ?? DEFAULT_VOBSUB_DECODED_CUE_CACHE_SIZE;
    this.decodedCueCache = new DecodedCueLru<number, DecodedVobSubCueBitmap>(configured, (val) => {
      this.ctx?.evictTexture(val);
      disposeDecodedVobSubCueBitmap(val);
    });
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

    const cueIdx = findParsedVobSubCueIndexAtTime(track, effectiveSec);
    if (cueIdx < 0) {
      return { key: 'vobsub:-1', items: [] };
    }

    const cue = track.cues[cueIdx]!;
    if (this.failedCues.has(cueIdx)) {
      return { key: `vobsub:empty:${cueIdx}`, items: [] };
    }
    let decoded = this.decodedCueCache.touch(cueIdx);
    if (!decoded) {
      if (!this.workerClient.hasWorker) {
        // Synchronous inline fallback when Web Workers are unavailable (e.g. Node unit tests).
        decoded = this.workerClient.decodeVobSubCueSync(track.trackId, cueIdx);
        if (decoded) {
          this.decodedCueCache.put(cueIdx, decoded);
        } else {
          this.failedCues.add(cueIdx);
        }
      } else {
        this.scheduleCueDecode(track.trackId, cueIdx, true);
        this.prefetchNextCue(track, cueIdx);
        return {
          key: `vobsub:pending:${cueIdx}`,
          items: [],
          pending: true,
          fallbackIntrinsicWidth: track.canvasWidth || undefined,
          fallbackIntrinsicHeight: track.canvasHeight || undefined,
        };
      }
    } else {
      this.prefetchNextCue(track, cueIdx);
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
    this.failedCues.clear();
    this.decodedCueCache.clear();
    if (this.track) {
      this.workerClient.releaseVobSub(this.track.trackId);
      this.track = null;
    }
    if (this.usesSharedWorker) {
      releaseSharedBitmapDecodeWorker(this.workerClient);
    }
    this.ctx = null;
  }

  private prefetchNextCue(track: ParsedVobSubTrack, cueIdx: number): void {
    if (!this.workerClient.hasWorker || this.decodedCueCache.capacity < 2) {
      return;
    }
    const nextIdx = cueIdx + 1;
    if (nextIdx >= track.cues.length) {
      return;
    }
    this.scheduleCueDecode(track.trackId, nextIdx, false);
  }

  private scheduleCueDecode(trackId: number, cueIdx: number, foreground: boolean): void {
    if (
      this.disposed ||
      this.failedCues.has(cueIdx) ||
      !this.decodedCueCache.tryStartInflight(cueIdx, foreground)
    ) {
      return;
    }
    void this.workerClient
      .decodeVobSubCue(trackId, cueIdx)
      .then((decoded) => {
        const shouldRepaint = this.decodedCueCache.finishInflight(cueIdx);
        if (this.disposed || !this.track || this.track.trackId !== trackId) {
          disposeDecodedVobSubCueBitmap(decoded);
          return;
        }
        this.decodedCueCache.put(cueIdx, decoded);
        if (shouldRepaint) {
          this.ctx?.requestRepaint(true);
        }
      })
      .catch(() => {
        const shouldRepaint = this.decodedCueCache.finishInflight(cueIdx);
        if (!this.disposed && this.track && this.track.trackId === trackId) {
          this.failedCues.add(cueIdx);
          if (shouldRepaint) {
            this.ctx?.requestRepaint(true);
          }
        }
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
