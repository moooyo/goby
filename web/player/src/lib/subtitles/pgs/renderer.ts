// Blu-ray PGS (.sup) bitmap subtitle track source and renderer wrapper over the
// shared BitmapSubtitleOverlayRenderer, supporting Epoch-aligned chunked
// sliding-window streaming and dedicated off-thread Web Worker decoding.

import {
  BitmapSubtitleOverlayRenderer,
  computeVideoContentRect,
  toBitmapTextureSource,
  type BitmapCueResolution,
  type BitmapTrackSource,
  type BitmapTrackSourceContext,
  type SubtitleVideoFitMode,
  type VideoContentRect,
} from '../bitmap/renderer.ts';
import type { DecodedPgsCue, DecodedPgsTrack } from '../bitmap/worker.ts';
import { BitmapDecodeWorkerClient, disposeDecodedPgsTrack } from '../bitmap/workerClient.ts';
import type { GpuCompositorBackend, SubtitleBitmapItem } from '../gpuCompositor.ts';

export { computeVideoContentRect, type SubtitleVideoFitMode, type VideoContentRect };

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
  return { index: best, cue: cues[best]! };
}

export interface PgsTrackSourceOptions {
  readonly url: string;
  readonly manifestUrl?: string;
  readonly resolveWindowUrl?: (rawUrl: string) => string;
}

export class PgsTrackSource implements BitmapTrackSource {
  private readonly url: string;
  private readonly manifestUrl: string | null;
  private readonly resolveWindowUrl: (rawUrl: string) => string;
  private readonly workerClient = new BitmapDecodeWorkerClient();

  private ctx: BitmapTrackSourceContext | null = null;
  private fullTrack: DecodedPgsTrack | null = null;
  private manifest: PgsWindowManifest | null = null;
  private manifestWindowSet = new Set<number>();
  private readonly loadedWindows = new Map<number, DecodedPgsTrack>();
  private readonly inflightWindows = new Map<number, AbortController>();
  private disposed = false;

  constructor(options: PgsTrackSourceOptions) {
    this.url = options.url;
    this.manifestUrl = options.manifestUrl?.trim() ? options.manifestUrl.trim() : null;
    this.resolveWindowUrl = options.resolveWindowUrl ?? ((raw) => raw);
  }

  getDefaultIntrinsicDimensions(): { readonly width: number; readonly height: number } {
    return { width: 1920, height: 1080 };
  }

  isReady(): boolean {
    return Boolean(this.manifest || this.fullTrack);
  }

  async load(ctx: BitmapTrackSourceContext): Promise<void> {
    this.ctx = ctx;

    let chunkedReady = false;
    if (this.manifestUrl) {
      try {
        const mResp = await fetch(this.manifestUrl, {
          signal: ctx.signal,
          credentials: 'omit',
        });
        if (mResp.ok) {
          const parsed = (await mResp.json()) as PgsWindowManifest;
          if (
            parsed &&
            parsed.window_ms > 0 &&
            Array.isArray(parsed.windows) &&
            parsed.window_url_template
          ) {
            this.manifest = parsed;
            this.manifestWindowSet = new Set(parsed.windows.map((w) => w.index));
            chunkedReady = true;
          }
        }
      } catch (err) {
        if (this.disposed || ctx.signal.aborted) {
          return;
        }
        // Fall through to full-file .sup fetch if manifest endpoint is unavailable.
        void err;
      }
    }

    if (this.disposed || ctx.signal.aborted) {
      return;
    }

    if (chunkedReady && this.manifest) {
      await this.ensureWindowsForTime(ctx.getInitialTimeSec(), true);
      return;
    }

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
    const decoded = await this.workerClient.decodePgs(buffer);
    if (this.disposed || ctx.signal.aborted) {
      disposeDecodedPgsTrack(decoded);
      return;
    }
    this.fullTrack = decoded;
  }

  resolveCue(effectiveSec: number, intrinsicW: number, intrinsicH: number): BitmapCueResolution {
    let key: string;
    let cue: DecodedPgsCue | null;

    if (this.manifest) {
      void this.ensureWindowsForTime(effectiveSec, false);
      const curWin = this.windowIndexForSec(effectiveSec);
      const winTrack = this.loadedWindows.get(curWin);
      if (!winTrack) {
        return { key: `w${curWin}:none`, items: [] };
      }
      const found = findDecodedPgsCueAtTime(winTrack, effectiveSec);
      key = `w${curWin}:${found.index}`;
      cue = found.cue;
    } else if (this.fullTrack) {
      const found = findDecodedPgsCueAtTime(this.fullTrack, effectiveSec);
      key = `full:${found.index}`;
      cue = found.cue;
    } else {
      return { key: 'full:none', items: [] };
    }

    if (!cue || cue.objects.length === 0) {
      return { key, items: [] };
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
      decodeSource: () => toBitmapTextureSource(obj),
    }));

    return {
      key,
      items,
      fallbackIntrinsicWidth: cue.videoWidth || undefined,
      fallbackIntrinsicHeight: cue.videoHeight || undefined,
    };
  }

  dispose(): void {
    if (this.disposed) return;
    this.disposed = true;
    for (const [, ac] of this.inflightWindows) {
      ac.abort();
    }
    this.inflightWindows.clear();
    this.workerClient.dispose();
    disposeDecodedPgsTrack(this.fullTrack);
    this.fullTrack = null;
    for (const [, track] of this.loadedWindows) {
      disposeDecodedPgsTrack(track);
    }
    this.loadedWindows.clear();
    this.manifest = null;
    this.manifestWindowSet.clear();
    this.ctx = null;
  }

  private evictTrackTextures(track: DecodedPgsTrack): void {
    if (!this.ctx) return;
    for (const cue of track.cues) {
      for (const obj of cue.objects) {
        this.ctx.evictTexture(obj);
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
    const ctx = this.ctx;
    if (!this.manifest || !ctx || this.disposed) return;
    const ac = new AbortController();
    this.inflightWindows.set(winIdx, ac);

    const onMasterAbort = (): void => ac.abort();
    ctx.signal.addEventListener('abort', onMasterAbort, { once: true });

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
      const decoded = await this.workerClient.decodePgs(buffer);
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
      ctx.requestRepaint(true);
    } catch {
      // Aborted seek or transient window fetch failure: ignore cleanly.
    } finally {
      ctx.signal.removeEventListener('abort', onMasterAbort);
      if (this.inflightWindows.get(winIdx) === ac) {
        this.inflightWindows.delete(winIdx);
      }
    }
  }
}

export interface PgsCanvasRendererOptions {
  readonly video: HTMLVideoElement;
  readonly canvas: HTMLCanvasElement;
  readonly url: string;
  readonly manifestUrl?: string;
  readonly resolveWindowUrl?: (rawUrl: string) => string;
  readonly timeOffsetMs?: number;
  readonly videoFit?: SubtitleVideoFitMode;
  readonly brightness?: number;
}

export class PgsCanvasRenderer {
  private readonly overlay: BitmapSubtitleOverlayRenderer;

  constructor(options: PgsCanvasRendererOptions) {
    const source = new PgsTrackSource({
      url: options.url,
      manifestUrl: options.manifestUrl,
      resolveWindowUrl: options.resolveWindowUrl,
    });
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
