// Blu-ray PGS (.sup) bitmap subtitle track source and renderer wrapper over the
// shared BitmapSubtitleOverlayRenderer, supporting Epoch-aligned chunked
// sliding-window streaming and lazy off-main-thread Web Worker cue decoding
// backed by a bounded main-thread ImageBitmap LRU cache.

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
import type { DecodedPgsCue, ParsedPgsCueMeta, ParsedPgsTrack } from '../bitmap/worker.ts';
import { BitmapDecodeWorkerClient, disposeDecodedPgsCue } from '../bitmap/workerClient.ts';
import type { GpuCompositorBackend, SubtitleBitmapItem } from '../gpuCompositor.ts';

export { computeVideoContentRect, type SubtitleVideoFitMode, type VideoContentRect };

export const DEFAULT_PGS_DECODED_CUE_CACHE_SIZE = 12;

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

export function findParsedPgsCueAtTime(
  track: ParsedPgsTrack,
  timeSec: number,
): { index: number; cue: ParsedPgsCueMeta | null } {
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
  readonly maxCachedCues?: number;
  readonly workerClient?: BitmapDecodeWorkerClient;
}

interface CachedPgsCueEntry {
  readonly trackId: number;
  readonly decoded: DecodedPgsCue;
}

function pgsCueCacheKey(trackId: number, cueIndex: number): string {
  return `${trackId}:${cueIndex}`;
}

export class PgsTrackSource implements BitmapTrackSource {
  private readonly url: string;
  private readonly manifestUrl: string | null;
  private readonly resolveWindowUrl: (rawUrl: string) => string;
  private readonly workerClient: BitmapDecodeWorkerClient;
  private readonly ownsWorkerClient: boolean;
  private readonly maxCachedCues: number;

  private ctx: BitmapTrackSourceContext | null = null;
  private fullTrack: ParsedPgsTrack | null = null;
  private manifest: PgsWindowManifest | null = null;
  private manifestWindowSet = new Set<number>();
  private readonly loadedWindows = new Map<number, ParsedPgsTrack>();
  private readonly inflightWindows = new Map<number, AbortController>();
  private readonly decodedCueCache = new Map<string, CachedPgsCueEntry>();
  private readonly inflightCueDecodes = new Set<string>();
  private disposed = false;

  constructor(options: PgsTrackSourceOptions) {
    this.url = options.url;
    this.manifestUrl = options.manifestUrl?.trim() ? options.manifestUrl.trim() : null;
    this.resolveWindowUrl = options.resolveWindowUrl ?? ((raw) => raw);
    this.ownsWorkerClient = !options.workerClient;
    this.workerClient = options.workerClient ?? new BitmapDecodeWorkerClient();
    const configured = options.maxCachedCues ?? DEFAULT_PGS_DECODED_CUE_CACHE_SIZE;
    this.maxCachedCues = Number.isFinite(configured) && configured >= 1 ? Math.floor(configured) : 1;
  }

  /** Number of decoded cues currently retained in the bounded main-thread LRU cache. */
  get cachedCueCount(): number {
    return this.decodedCueCache.size;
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
    const parsed = await this.workerClient.loadPgs(buffer);
    if (this.disposed || ctx.signal.aborted) {
      this.workerClient.releasePgs(parsed.trackId);
      return;
    }
    this.fullTrack = parsed;
  }

  resolveCue(effectiveSec: number, intrinsicW: number, intrinsicH: number): BitmapCueResolution {
    let prefix: string;
    let activeTrack: ParsedPgsTrack | null;

    if (this.manifest) {
      void this.ensureWindowsForTime(effectiveSec, false);
      const curWin = this.windowIndexForSec(effectiveSec);
      const winTrack = this.loadedWindows.get(curWin);
      if (!winTrack) {
        return { key: `w${curWin}:none`, items: [] };
      }
      prefix = `w${curWin}`;
      activeTrack = winTrack;
    } else if (this.fullTrack) {
      prefix = 'full';
      activeTrack = this.fullTrack;
    } else {
      return { key: 'full:none', items: [] };
    }

    const found = findParsedPgsCueAtTime(activeTrack, effectiveSec);
    const key = `${prefix}:${found.index}`;
    const cueMeta = found.cue;
    if (!cueMeta || cueMeta.objectCount === 0) {
      return { key, items: [] };
    }

    const cacheKey = pgsCueCacheKey(activeTrack.trackId, found.index);
    let decoded = this.touchCachedCue(cacheKey);
    if (!decoded) {
      if (!this.workerClient.hasWorker) {
        // Synchronous inline fallback when Web Workers are unavailable (e.g. Node unit tests).
        decoded = this.workerClient.decodePgsCueSync(activeTrack.trackId, found.index);
        if (decoded) {
          this.putCachedCue(activeTrack.trackId, found.index, decoded);
        }
      } else {
        this.scheduleCueDecode(activeTrack.trackId, found.index);
        return {
          key: `${prefix}:pending:${found.index}`,
          items: [],
          fallbackIntrinsicWidth: cueMeta.videoWidth || undefined,
          fallbackIntrinsicHeight: cueMeta.videoHeight || undefined,
        };
      }
    }

    if (!decoded || decoded.objects.length === 0) {
      return { key, items: [] };
    }

    const pgsW = decoded.videoWidth > 0 ? decoded.videoWidth : intrinsicW;
    const pgsH = decoded.videoHeight > 0 ? decoded.videoHeight : intrinsicH;

    const items: SubtitleBitmapItem[] = decoded.objects.map((obj) => ({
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
      fallbackIntrinsicWidth: decoded.videoWidth || undefined,
      fallbackIntrinsicHeight: decoded.videoHeight || undefined,
    };
  }

  dispose(): void {
    if (this.disposed) return;
    this.disposed = true;
    for (const [, ac] of this.inflightWindows) {
      ac.abort();
    }
    this.inflightWindows.clear();
    this.inflightCueDecodes.clear();

    for (const [, entry] of this.decodedCueCache) {
      this.evictCueEntry(entry);
    }
    this.decodedCueCache.clear();

    if (this.fullTrack) {
      this.workerClient.releasePgs(this.fullTrack.trackId);
      this.fullTrack = null;
    }
    for (const [, track] of this.loadedWindows) {
      this.workerClient.releasePgs(track.trackId);
    }
    this.loadedWindows.clear();
    if (this.ownsWorkerClient) {
      this.workerClient.dispose();
    }
    this.manifest = null;
    this.manifestWindowSet.clear();
    this.ctx = null;
  }

  private evictCueEntry(entry: CachedPgsCueEntry): void {
    if (this.ctx) {
      for (const obj of entry.decoded.objects) {
        this.ctx.evictTexture(obj);
      }
    }
    disposeDecodedPgsCue(entry.decoded);
  }

  private evictCuesForTrack(trackId: number): void {
    for (const [cacheKey, entry] of this.decodedCueCache) {
      if (entry.trackId === trackId) {
        this.decodedCueCache.delete(cacheKey);
        this.evictCueEntry(entry);
      }
    }
  }

  private isTrackLoaded(trackId: number): boolean {
    if (this.fullTrack?.trackId === trackId) {
      return true;
    }
    for (const [, track] of this.loadedWindows) {
      if (track.trackId === trackId) {
        return true;
      }
    }
    return false;
  }

  private touchCachedCue(cacheKey: string): DecodedPgsCue | null {
    const existing = this.decodedCueCache.get(cacheKey);
    if (!existing) {
      return null;
    }
    this.decodedCueCache.delete(cacheKey);
    this.decodedCueCache.set(cacheKey, existing);
    return existing.decoded;
  }

  private putCachedCue(trackId: number, cueIndex: number, decoded: DecodedPgsCue): void {
    const cacheKey = pgsCueCacheKey(trackId, cueIndex);
    const prev = this.decodedCueCache.get(cacheKey);
    if (prev) {
      this.decodedCueCache.delete(cacheKey);
      if (prev.decoded !== decoded) {
        this.evictCueEntry(prev);
      }
    }
    this.decodedCueCache.set(cacheKey, { trackId, decoded });

    while (this.decodedCueCache.size > this.maxCachedCues) {
      const oldest = this.decodedCueCache.entries().next();
      if (oldest.done) break;
      const [evictKey, evictEntry] = oldest.value;
      this.decodedCueCache.delete(evictKey);
      this.evictCueEntry(evictEntry);
    }
  }

  private scheduleCueDecode(trackId: number, cueIndex: number): void {
    const cacheKey = pgsCueCacheKey(trackId, cueIndex);
    if (this.disposed || this.inflightCueDecodes.has(cacheKey)) {
      return;
    }
    this.inflightCueDecodes.add(cacheKey);
    void this.workerClient
      .decodePgsCue(trackId, cueIndex)
      .then((decoded) => {
        this.inflightCueDecodes.delete(cacheKey);
        if (this.disposed || !this.isTrackLoaded(trackId)) {
          disposeDecodedPgsCue(decoded);
          return;
        }
        this.putCachedCue(trackId, cueIndex, decoded);
        this.ctx?.requestRepaint(true);
      })
      .catch(() => {
        this.inflightCueDecodes.delete(cacheKey);
      });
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

    // Evict parsed windows outside [curWin-1, curWin+1] to keep RAM and VRAM bounded.
    for (const [winIdx, track] of this.loadedWindows) {
      if (winIdx < keepMin || winIdx > keepMax) {
        this.evictCuesForTrack(track.trackId);
        this.workerClient.releasePgs(track.trackId);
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
      const p = this.fetchAndLoadWindow(winIdx);
      if (winIdx === curWin) {
        curPromise = p;
      }
    }

    if (awaitCurrent && curPromise) {
      await curPromise;
    }
  }

  private async fetchAndLoadWindow(winIdx: number): Promise<void> {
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
      const parsed = await this.workerClient.loadPgs(buffer);
      if (this.disposed || ac.signal.aborted) {
        this.workerClient.releasePgs(parsed.trackId);
        return;
      }
      const prev = this.loadedWindows.get(winIdx);
      if (prev) {
        this.evictCuesForTrack(prev.trackId);
        this.workerClient.releasePgs(prev.trackId);
      }
      this.loadedWindows.set(winIdx, parsed);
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
