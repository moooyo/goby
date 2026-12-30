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
import type { DecodedPgsCue, ParsedPgsCueMeta, ParsedPgsTrack } from '../bitmap/decodeCore.ts';
import {
  acquireSharedBitmapDecodeWorker,
  BitmapDecodeWorkerClient,
  DecodedCueLru,
  disposeDecodedPgsCue,
  releaseSharedBitmapDecodeWorker,
} from '../bitmap/workerClient.ts';
import type { GpuCompositorBackend, SubtitleBitmapItem } from '../gpuCompositor.ts';

export { computeVideoContentRect, type SubtitleVideoFitMode, type VideoContentRect };

export const DEFAULT_PGS_DECODED_CUE_CACHE_SIZE = 12;
export const DEFAULT_PGS_SEEK_DEBOUNCE_MS = 150;
const PGS_WINDOW_BACKOFF_BASE_MS = 1000;
const PGS_WINDOW_BACKOFF_MAX_MS = 30_000;

interface FailedPgsWindowState {
  readonly permanent: boolean;
  readonly attempts: number;
  readonly nextRetryAtMs: number;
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
  readonly seekDebounceMs?: number;
  readonly workerClient?: BitmapDecodeWorkerClient;
  readonly now?: () => number;
}

interface CachedPgsCueEntry {
  readonly trackId: number;
  readonly decoded: DecodedPgsCue;
}

function pgsCueCacheKey(trackId: number, cueIndex: number): string {
  return `${trackId}:${cueIndex}`;
}

/**
 * Propagates refreshed signed auth query params (`ticket`, `token`) from a
 * renegotiated subtitle/manifest URL into a PGS `window_url_template` without
 * percent-encoding `{window}` placeholders.
 */
export function applyRefreshedPgsAuthParams(template: string, freshUrl: string): string {
  if (!template || !freshUrl) return template;
  let freshParams: URLSearchParams;
  try {
    freshParams = new URL(freshUrl, 'http://goby.local').searchParams;
  } catch {
    return template;
  }
  const nextTicket = freshParams.get('ticket');
  const nextToken = freshParams.get('token');
  if (nextTicket === null && nextToken === null) {
    return template;
  }
  const qIdx = template.indexOf('?');
  const base = qIdx >= 0 ? template.slice(0, qIdx) : template;
  const params = new URLSearchParams(qIdx >= 0 ? template.slice(qIdx + 1) : '');
  if (nextTicket !== null) {
    params.set('ticket', nextTicket);
  }
  if (nextToken !== null) {
    params.set('token', nextToken);
  }
  const qs = params.toString();
  return qs ? `${base}?${qs}` : base;
}

export interface PgsTrackSourceUpdate {
  readonly url?: string;
  readonly manifestUrl?: string;
  readonly windowUrlTemplate?: string;
}

export class PgsTrackSource implements BitmapTrackSource {
  private url: string;
  private manifestUrl: string | null;
  private windowTemplateOverride: string | null = null;
  private latestAuthUrl: string | null = null;
  private readonly resolveWindowUrl: (rawUrl: string) => string;
  private readonly workerClient: BitmapDecodeWorkerClient;
  private readonly usesSharedWorker: boolean;
  private readonly decodedCueCache: DecodedCueLru<string, CachedPgsCueEntry>;
  private readonly now: () => number;
  private readonly seekDebounceMs: number;

  private ctx: BitmapTrackSourceContext | null = null;
  private fullTrack: ParsedPgsTrack | null = null;
  private manifest: PgsWindowManifest | null = null;
  private manifestWindowSet = new Set<number>();
  private readonly loadedWindows = new Map<number, ParsedPgsTrack>();
  private readonly inflightWindows = new Map<number, AbortController>();
  private readonly failedWindows = new Map<number, FailedPgsWindowState>();
  private readonly failedCueKeys = new Set<string>();
  private lastCheckedWinIdx = -1;
  private prefetchedNextForWinIdx = -1;
  private seekDebounceTimer: ReturnType<typeof setTimeout> | null = null;
  private pendingSeekTimeSec: number | null = null;
  private nextRetryCheckAtMs = Number.POSITIVE_INFINITY;
  private disposed = false;

  constructor(options: PgsTrackSourceOptions) {
    this.url = options.url;
    this.manifestUrl = options.manifestUrl?.trim() ? options.manifestUrl.trim() : null;
    this.resolveWindowUrl = options.resolveWindowUrl ?? ((raw) => raw);
    this.now = options.now ?? Date.now;
    this.seekDebounceMs = Math.max(
      0,
      options.seekDebounceMs ?? DEFAULT_PGS_SEEK_DEBOUNCE_MS,
    );
    this.usesSharedWorker = !options.workerClient;
    this.workerClient = options.workerClient ?? acquireSharedBitmapDecodeWorker();
    const configured = options.maxCachedCues ?? DEFAULT_PGS_DECODED_CUE_CACHE_SIZE;
    this.decodedCueCache = new DecodedCueLru<string, CachedPgsCueEntry>(configured, (entry) => {
      this.evictCueEntry(entry);
    });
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

  /**
   * Forces the next `resolveCue` call to re-evaluate the sliding window range
   * (e.g. after a seek/flush or signed media ticket rotation).
   */
  resetWindowCheck(): void {
    this.lastCheckedWinIdx = -1;
    this.prefetchedNextForWinIdx = -1;
    this.nextRetryCheckAtMs = Number.POSITIVE_INFINITY;
    this.clearSeekDebounceTimer();
  }

  /**
   * Replaces the active manifest `window_url_template` (e.g. after a signed
   * media ticket refresh) without discarding already-loaded windows or LRU cues.
   */
  updateWindowTemplate(template: string): void {
    const trimmed = template.trim();
    if (!trimmed || this.disposed) return;
    this.windowTemplateOverride = trimmed;
    if (!this.manifest) return;
    if (this.manifest.window_url_template === trimmed) return;
    this.manifest = {
      ...this.manifest,
      window_url_template: trimmed,
    };
    this.failedWindows.clear();
    this.resetWindowCheck();
    this.ctx?.requestRepaint(true);
  }

  /**
   * Updates signed subtitle/manifest URLs in place when the playback session
   * renegotiates with the same subtitle source identity key, keeping windowed
   * PGS fetches authorized across ticket rotations.
   */
  updateSource(next: PgsTrackSourceUpdate): void {
    if (this.disposed) return;
    if (next.url !== undefined && next.url.trim()) {
      this.url = next.url.trim();
    }
    if (next.manifestUrl !== undefined) {
      this.manifestUrl = next.manifestUrl.trim() ? next.manifestUrl.trim() : null;
    }
    if (next.windowUrlTemplate !== undefined && next.windowUrlTemplate.trim()) {
      this.updateWindowTemplate(next.windowUrlTemplate);
      return;
    }
    const authUrl =
      (next.manifestUrl && next.manifestUrl.trim()) || (next.url && next.url.trim()) || '';
    if (!authUrl) return;
    this.latestAuthUrl = authUrl;
    if (!this.manifest) return;
    const refreshed = applyRefreshedPgsAuthParams(this.manifest.window_url_template, authUrl);
    if (refreshed !== this.manifest.window_url_template) {
      this.manifest = {
        ...this.manifest,
        window_url_template: refreshed,
      };
      this.failedWindows.clear();
      this.resetWindowCheck();
      this.ctx?.requestRepaint(true);
    }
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
            let effectiveTemplate = this.windowTemplateOverride ?? parsed.window_url_template;
            if (!this.windowTemplateOverride && this.latestAuthUrl) {
              effectiveTemplate = applyRefreshedPgsAuthParams(
                effectiveTemplate,
                this.latestAuthUrl,
              );
            }
            this.manifest =
              effectiveTemplate === parsed.window_url_template
                ? parsed
                : { ...parsed, window_url_template: effectiveTemplate };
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
      const initialSec = ctx.getInitialTimeSec();
      this.lastCheckedWinIdx = this.windowIndexForSec(initialSec);
      // Fetch only [curWin] on initial startup to avoid TTFF contention;
      // curWin + 1 is prefetched once playback settles past 50% of curWin.
      await this.ensureWindowsForTime(initialSec, true, false);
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
      const curWin = this.windowIndexForSec(effectiveSec);
      if (curWin !== this.lastCheckedWinIdx) {
        const prevWin = this.lastCheckedWinIdx;
        this.lastCheckedWinIdx = curWin;
        const shouldDebounce =
          this.seekDebounceMs > 0 && prevWin !== -1 && !this.loadedWindows.has(curWin);
        if (shouldDebounce) {
          this.scheduleWindowEnsure(effectiveSec);
        } else {
          this.clearSeekDebounceTimer();
          const includeNext =
            !this.inflightWindows.has(curWin) && this.isPastWindowMidpoint(effectiveSec, curWin);
          if (includeNext) {
            this.prefetchedNextForWinIdx = curWin;
          }
          void this.ensureWindowsForTime(effectiveSec, false, includeNext);
        }
      } else if (this.seekDebounceTimer === null) {
        const needsMidpointPrefetch =
          curWin !== this.prefetchedNextForWinIdx &&
          !this.inflightWindows.has(curWin) &&
          this.isPastWindowMidpoint(effectiveSec, curWin);
        if (needsMidpointPrefetch) {
          this.prefetchedNextForWinIdx = curWin;
          void this.ensureWindowsForTime(effectiveSec, false, true);
        } else if (
          this.nextRetryCheckAtMs !== Number.POSITIVE_INFINITY &&
          this.now() >= this.nextRetryCheckAtMs
        ) {
          const includeNext =
            this.prefetchedNextForWinIdx === curWin ||
            (!this.inflightWindows.has(curWin) &&
              this.isPastWindowMidpoint(effectiveSec, curWin));
          void this.ensureWindowsForTime(effectiveSec, false, includeNext);
        }
      }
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
    if (this.failedCueKeys.has(cacheKey)) {
      return { key, items: [] };
    }
    let decoded = this.decodedCueCache.touch(cacheKey)?.decoded ?? null;
    if (!decoded) {
      if (!this.workerClient.hasWorker) {
        // Synchronous inline fallback when Web Workers are unavailable (e.g. Node unit tests).
        decoded = this.workerClient.decodePgsCueSync(activeTrack.trackId, found.index);
        if (decoded) {
          this.decodedCueCache.put(cacheKey, { trackId: activeTrack.trackId, decoded });
        } else {
          this.failedCueKeys.add(cacheKey);
        }
      } else {
        this.scheduleCueDecode(activeTrack.trackId, found.index, true);
        this.prefetchUpcomingCues(activeTrack, found.index);
        return {
          key: `${prefix}:pending:${found.index}`,
          items: [],
          pending: true,
          fallbackIntrinsicWidth: cueMeta.videoWidth || undefined,
          fallbackIntrinsicHeight: cueMeta.videoHeight || undefined,
        };
      }
    } else {
      this.prefetchUpcomingCues(activeTrack, found.index);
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
    this.failedWindows.clear();
    this.failedCueKeys.clear();
    this.decodedCueCache.clear();
    this.resetWindowCheck();

    if (this.fullTrack) {
      this.workerClient.releasePgs(this.fullTrack.trackId);
      this.fullTrack = null;
    }
    for (const [, track] of this.loadedWindows) {
      this.workerClient.releasePgs(track.trackId);
    }
    this.loadedWindows.clear();
    if (this.usesSharedWorker) {
      releaseSharedBitmapDecodeWorker(this.workerClient);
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
    this.decodedCueCache.evictWhere((entry) => entry.trackId === trackId);
    const prefix = `${trackId}:`;
    for (const key of this.failedCueKeys) {
      if (key.startsWith(prefix)) {
        this.failedCueKeys.delete(key);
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

  private prefetchUpcomingCues(track: ParsedPgsTrack, cueIndex: number): void {
    if (!this.workerClient.hasWorker || this.decodedCueCache.capacity < 2) {
      return;
    }
    const maxPrefetch = Math.min(2, this.decodedCueCache.capacity - 1);
    let scheduled = 0;
    for (let offset = 1; offset <= 2 && scheduled < maxPrefetch; offset += 1) {
      const nextIdx = cueIndex + offset;
      if (nextIdx >= track.cues.length) break;
      const nextMeta = track.cues[nextIdx];
      if (!nextMeta || nextMeta.objectCount === 0) continue;
      this.scheduleCueDecode(track.trackId, nextIdx, false);
      scheduled += 1;
    }
  }

  private scheduleCueDecode(trackId: number, cueIndex: number, foreground: boolean): void {
    const cacheKey = pgsCueCacheKey(trackId, cueIndex);
    if (
      this.disposed ||
      this.failedCueKeys.has(cacheKey) ||
      !this.decodedCueCache.tryStartInflight(cacheKey, foreground)
    ) {
      return;
    }
    void this.workerClient
      .decodePgsCue(trackId, cueIndex)
      .then((decoded) => {
        const shouldRepaint = this.decodedCueCache.finishInflight(cacheKey);
        if (this.disposed || !this.isTrackLoaded(trackId)) {
          disposeDecodedPgsCue(decoded);
          return;
        }
        this.decodedCueCache.put(cacheKey, { trackId, decoded });
        if (shouldRepaint) {
          this.ctx?.requestRepaint(true);
        }
      })
      .catch(() => {
        const shouldRepaint = this.decodedCueCache.finishInflight(cacheKey);
        if (!this.disposed && this.isTrackLoaded(trackId)) {
          this.failedCueKeys.add(cacheKey);
          if (shouldRepaint) {
            this.ctx?.requestRepaint(true);
          }
        }
      });
  }

  private recomputeNextRetryCheckAtMs(): void {
    let earliest = Number.POSITIVE_INFINITY;
    for (const [winIdx, failed] of this.failedWindows) {
      if (
        !failed.permanent &&
        !this.inflightWindows.has(winIdx) &&
        failed.nextRetryAtMs < earliest
      ) {
        earliest = failed.nextRetryAtMs;
      }
    }
    this.nextRetryCheckAtMs = earliest;
  }

  private recordFailedWindow(winIdx: number, permanent: boolean): void {
    const prev = this.failedWindows.get(winIdx);
    const attempts = (prev?.attempts ?? 0) + 1;
    if (permanent) {
      this.failedWindows.set(winIdx, {
        permanent: true,
        attempts,
        nextRetryAtMs: Number.POSITIVE_INFINITY,
      });
      this.recomputeNextRetryCheckAtMs();
      return;
    }
    const delayMs = Math.min(
      PGS_WINDOW_BACKOFF_MAX_MS,
      PGS_WINDOW_BACKOFF_BASE_MS * 2 ** (attempts - 1),
    );
    const nextRetryAtMs = this.now() + delayMs;
    this.failedWindows.set(winIdx, {
      permanent: false,
      attempts,
      nextRetryAtMs,
    });
    if (nextRetryAtMs < this.nextRetryCheckAtMs) {
      this.nextRetryCheckAtMs = nextRetryAtMs;
    }
  }

  private windowIndexForSec(timeSec: number): number {
    if (!this.manifest || this.manifest.window_ms <= 0) return 0;
    return Math.max(0, Math.floor((timeSec * 1000) / this.manifest.window_ms));
  }

  private isPastWindowMidpoint(timeSec: number, winIdx: number): boolean {
    if (!this.manifest || this.manifest.window_ms <= 0) return false;
    const offsetMs = timeSec * 1000 - winIdx * this.manifest.window_ms;
    return offsetMs >= this.manifest.window_ms * 0.5;
  }

  private clearSeekDebounceTimer(): void {
    if (this.seekDebounceTimer !== null) {
      clearTimeout(this.seekDebounceTimer);
      this.seekDebounceTimer = null;
    }
    this.pendingSeekTimeSec = null;
  }

  private scheduleWindowEnsure(timeSec: number): void {
    const curWin = this.windowIndexForSec(timeSec);
    const keepMin = Math.max(0, curWin - 1);
    const keepMax = curWin + 1;
    // Immediately cancel stale in-flight fetches outside the new seek neighborhood.
    for (const [winIdx, ac] of this.inflightWindows) {
      if (winIdx < keepMin || winIdx > keepMax) {
        ac.abort();
        this.inflightWindows.delete(winIdx);
      }
    }
    this.pendingSeekTimeSec = timeSec;
    if (this.seekDebounceTimer !== null) {
      clearTimeout(this.seekDebounceTimer);
    }
    this.seekDebounceTimer = setTimeout(() => {
      this.seekDebounceTimer = null;
      const targetSec = this.pendingSeekTimeSec;
      this.pendingSeekTimeSec = null;
      if (this.disposed || targetSec === null) return;
      void this.ensureWindowsForTime(targetSec, false, false);
    }, this.seekDebounceMs);
  }

  private async ensureWindowsForTime(
    timeSec: number,
    awaitCurrent: boolean,
    includeNext: boolean,
  ): Promise<void> {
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
    // Clear transient retry backoffs outside the active window span; keep permanent tombstones.
    for (const [winIdx, failed] of this.failedWindows) {
      if (!failed.permanent && (winIdx < keepMin || winIdx > keepMax)) {
        this.failedWindows.delete(winIdx);
      }
    }

    const nowMs = this.now();
    const targets = includeNext ? [curWin, curWin + 1] : [curWin];
    let curPromise: Promise<void> | null = null;
    for (const winIdx of targets) {
      if (!this.manifestWindowSet.has(winIdx)) continue;
      if (this.loadedWindows.has(winIdx) || this.inflightWindows.has(winIdx)) continue;
      const failed = this.failedWindows.get(winIdx);
      if (failed && (failed.permanent || nowMs < failed.nextRetryAtMs)) continue;
      const p = this.fetchAndLoadWindow(winIdx);
      if (winIdx === curWin) {
        curPromise = p;
      }
    }

    if (awaitCurrent && curPromise) {
      await curPromise;
    }
    this.recomputeNextRetryCheckAtMs();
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
        if (!this.disposed && !ac.signal.aborted && !ctx.signal.aborted) {
          const isPermanent = resp.status === 401 || resp.status === 403 || resp.status === 404;
          this.recordFailedWindow(winIdx, isPermanent);
        }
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
      this.failedWindows.delete(winIdx);
      this.recomputeNextRetryCheckAtMs();
      this.loadedWindows.set(winIdx, parsed);
      if (winIdx === this.lastCheckedWinIdx) {
        ctx.requestRepaint(true);
      }
    } catch {
      if (!this.disposed && !ac.signal.aborted && !ctx.signal.aborted) {
        this.recordFailedWindow(winIdx, false);
      }
    } finally {
      ctx.signal.removeEventListener('abort', onMasterAbort);
      if (this.inflightWindows.get(winIdx) === ac) {
        this.inflightWindows.delete(winIdx);
      }
      this.recomputeNextRetryCheckAtMs();
    }
  }
}

export interface PgsCanvasRendererOptions {
  readonly video: HTMLVideoElement;
  readonly canvas: HTMLCanvasElement;
  readonly url: string;
  readonly manifestUrl?: string;
  readonly resolveWindowUrl?: (rawUrl: string) => string;
  readonly initialTimeSec?: number;
  readonly seekDebounceMs?: number;
  readonly timeOffsetMs?: number;
  readonly videoFit?: SubtitleVideoFitMode;
  readonly brightness?: number;
}

export class PgsCanvasRenderer {
  private readonly source: PgsTrackSource;
  private readonly overlay: BitmapSubtitleOverlayRenderer;

  constructor(options: PgsCanvasRendererOptions) {
    this.source = new PgsTrackSource({
      url: options.url,
      manifestUrl: options.manifestUrl,
      resolveWindowUrl: options.resolveWindowUrl,
      seekDebounceMs: options.seekDebounceMs,
    });
    this.overlay = new BitmapSubtitleOverlayRenderer({
      video: options.video,
      canvas: options.canvas,
      source: this.source,
      initialTimeSec: options.initialTimeSec,
      timeOffsetMs: options.timeOffsetMs,
      videoFit: options.videoFit,
      brightness: options.brightness,
    });
  }

  get backend(): GpuCompositorBackend | null {
    return this.overlay.backend;
  }

  updateSource(next: PgsTrackSourceUpdate): void {
    this.source.updateSource(next);
  }

  updateWindowTemplate(template: string): void {
    this.source.updateWindowTemplate(template);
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
