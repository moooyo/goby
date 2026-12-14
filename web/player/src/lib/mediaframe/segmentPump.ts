import type {
  NativeStreamManifestDTO,
  NativeStreamTrackDTO,
} from '../../../../shared/nativeSdk.ts';
import { CmafFrameError, CmafFragmentFramer } from './cmafFramer.ts';
import { buildSegmentUrl, computeInitialPullPosition } from './seekCoordinator.ts';
import type { WasmAudioDecoder } from './wasmAudioClient.ts';

export const MAX_SEGMENT_RETRIES = 3;
export const SEGMENT_RETRY_BACKOFF_MS: readonly number[] = [250, 750, 1500];
export const ONLINE_WAIT_TIMEOUT_MS = 30_000;

export function isNonRetryableHttpStatus(status: number): boolean {
  return (
    status === 400 ||
    status === 401 ||
    status === 403 ||
    status === 404 ||
    status === 410 ||
    status === 422
  );
}

export function parseNonNegativeHeaderInt(raw: string | null | undefined): number | null {
  if (!raw) return null;
  const trimmed = raw.trim();
  if (!trimmed) return null;
  const n = Number(trimmed);
  if (!Number.isInteger(n) || n < 0) return null;
  return n;
}

export interface SegmentResponseMeta {
  readonly cached: boolean;
  readonly segIdx: number | null;
  readonly segCount: number | null;
}

export function parseSegmentResponseHeaders(
  headers: Headers | null | undefined,
): SegmentResponseMeta {
  return {
    cached: (headers?.get('X-Goby-Cache') ?? '').toUpperCase() === 'HIT',
    segIdx: parseNonNegativeHeaderInt(headers?.get('X-Goby-Seg-Index')),
    segCount: parseNonNegativeHeaderInt(headers?.get('X-Goby-Seg-Count')),
  };
}

export class RetryableSegmentError extends Error {
  constructor(message: string) {
    super(message);
    this.name = 'RetryableSegmentError';
  }
}

interface PrefetchedFetch {
  readonly controller: AbortController;
  readonly promise: Promise<Response>;
}

/**
 * Manages cached `init.mp4` byte payloads and in-flight speculative startup
 * prefetches (init + first media segment overlapped with `MediaSource` `sourceopen`).
 */
export class SegmentFetchStore {
  private readonly initCache = new Map<string, Uint8Array>();
  private readonly prefetchedInit = new Map<string, PrefetchedFetch>();
  private readonly prefetchedSeg = new Map<string, PrefetchedFetch>();

  getCachedInit(url: string): Uint8Array | undefined {
    return this.initCache.get(url);
  }

  setCachedInit(url: string, data: Uint8Array): void {
    this.initCache.set(url, data);
  }

  prefetchInit(url: string): void {
    if (this.initCache.has(url)) return;
    this.startPrefetch(this.prefetchedInit, url);
  }

  prefetchSegment(url: string): void {
    this.startPrefetch(this.prefetchedSeg, url);
  }

  fetchInit(url: string, signal: AbortSignal): Promise<Response> {
    return this.fetchWithPrefetch(this.prefetchedInit, url, signal);
  }

  fetchSegment(url: string, signal: AbortSignal): Promise<Response> {
    return this.fetchWithPrefetch(this.prefetchedSeg, url, signal);
  }

  abortAllPrefetches(): void {
    for (const entry of this.prefetchedInit.values()) {
      entry.controller.abort();
    }
    this.prefetchedInit.clear();
    for (const entry of this.prefetchedSeg.values()) {
      entry.controller.abort();
    }
    this.prefetchedSeg.clear();
  }

  private startPrefetch(cache: Map<string, PrefetchedFetch>, url: string): void {
    if (cache.has(url)) return;
    const controller = new AbortController();
    const promise = fetch(url, { signal: controller.signal, credentials: 'omit' });
    // Prevent unhandled rejection if destroyed or aborted before consumption.
    promise.catch(() => undefined);
    cache.set(url, { controller, promise });
  }

  private fetchWithPrefetch(
    cache: Map<string, PrefetchedFetch>,
    url: string,
    signal: AbortSignal,
  ): Promise<Response> {
    const prefetched = cache.get(url);
    if (!prefetched) {
      return fetch(url, { signal, credentials: 'omit' });
    }
    cache.delete(url);
    if (signal.aborted) {
      prefetched.controller.abort();
      return Promise.reject(new DOMException('Aborted', 'AbortError'));
    }
    const forwardAbort = () => prefetched.controller.abort();
    signal.addEventListener('abort', forwardAbort, { once: true });
    return prefetched.promise.finally(() => {
      signal.removeEventListener('abort', forwardAbort);
    });
  }
}

export function sleepAbortable(ms: number, signal: AbortSignal): Promise<void> {
  if (signal.aborted || ms <= 0) return Promise.resolve();
  return new Promise<void>((resolve) => {
    const onAbort = () => {
      clearTimeout(timer);
      resolve();
    };
    const timer = setTimeout(() => {
      signal.removeEventListener('abort', onAbort);
      resolve();
    }, ms);
    signal.addEventListener('abort', onAbort, { once: true });
  });
}

export function waitForOnline(
  signal: AbortSignal,
  timeoutMs = ONLINE_WAIT_TIMEOUT_MS,
): Promise<void> {
  if (
    signal.aborted ||
    typeof window === 'undefined' ||
    typeof navigator === 'undefined' ||
    navigator.onLine !== false
  ) {
    return Promise.resolve();
  }
  return new Promise<void>((resolve) => {
    const cleanup = () => {
      clearTimeout(timer);
      window.removeEventListener('online', onOnline);
      signal.removeEventListener('abort', onAbort);
    };
    const onOnline = () => {
      cleanup();
      resolve();
    };
    const onAbort = () => {
      cleanup();
      resolve();
    };
    const timer = setTimeout(() => {
      cleanup();
      resolve();
    }, timeoutMs);
    window.addEventListener('online', onOnline, { once: true });
    signal.addEventListener('abort', onAbort, { once: true });
  });
}

export interface SegmentPumpSample {
  readonly bytes: number;
  readonly transferMs: number;
  readonly cached: boolean;
  readonly nowMs: number;
}

export interface SegmentPumpErrorDetail {
  readonly httpStatus?: number;
}

export interface SegmentPumpContext {
  readonly manifest: Pick<NativeStreamManifestDTO, 'grid_duration_ms' | 'duration_ms'>;
  readonly track: NativeStreamTrackDTO;
  readonly fromMs: number;
  readonly signal: AbortSignal;
  readonly store: SegmentFetchStore;
  readonly resolveUrl: (rawPath: string) => string;
  readonly isActive: () => boolean;
  readonly isInitSent: () => boolean;
  readonly markInitSent: () => void;
  readonly waitForBufferBudget: (signal: AbortSignal) => Promise<void>;
  readonly enqueueAppend: (data: Uint8Array, isInit?: boolean) => void;
  readonly getWasmAudioDecoder: () => WasmAudioDecoder;
  /**
   * Invoked after each non-WASM segment finishes reading with `bytes > 0`.
   * Return `true` when ABR triggered a variant switch and this pump should exit.
   */
  readonly onSegmentSample?: (sample: SegmentPumpSample) => boolean;
  readonly onEndOfStream: () => void;
  readonly onFatalError: (reason: string, detail?: SegmentPumpErrorDetail) => void;
  readonly maxSegmentRetries?: number;
  readonly retryBackoffMs?: readonly number[];
  readonly onlineWaitTimeoutMs?: number;
}

async function ensureTrackInit(ctx: SegmentPumpContext): Promise<boolean> {
  if (ctx.isInitSent() || ctx.track.wasm_raw) return true;
  const initUrl = ctx.resolveUrl(ctx.track.init_url);
  const cached = ctx.store.getCachedInit(initUrl);
  if (cached) {
    ctx.markInitSent();
    ctx.enqueueAppend(cached, true);
    return true;
  }

  const resp = await ctx.store.fetchInit(initUrl, ctx.signal);
  if (!ctx.isActive() || ctx.signal.aborted) return false;
  if (!resp.ok) {
    if (isNonRetryableHttpStatus(resp.status)) {
      ctx.onFatalError(`CMAF init HTTP ${resp.status}`, { httpStatus: resp.status });
      return false;
    }
    throw new RetryableSegmentError(`CMAF init HTTP ${resp.status}`);
  }
  const buf = new Uint8Array(await resp.arrayBuffer());
  if (!ctx.isActive() || ctx.signal.aborted) return false;
  if (buf.byteLength === 0) {
    throw new RetryableSegmentError('CMAF init empty response body');
  }
  ctx.store.setCachedInit(initUrl, buf);
  ctx.markInitSent();
  ctx.enqueueAppend(buf, true);
  return true;
}

/**
 * Pulls progressive CMAF segments (or `.gbra` raw audio segments via
 * `WasmAudioDecoder`) sequentially for a single track epoch with parallel
 * `init.mp4` overlapping, incremental box framing, `X-Goby-Cache` ABR sampling,
 * bounded retry backoff, and offline wait recovery.
 */
export async function pumpTrackSegments(ctx: SegmentPumpContext): Promise<void> {
  const initPos = computeInitialPullPosition(ctx.manifest, ctx.track, ctx.fromMs);
  const maxRetries = ctx.maxSegmentRetries ?? MAX_SEGMENT_RETRIES;
  const retryBackoff = ctx.retryBackoffMs ?? SEGMENT_RETRY_BACKOFF_MS;
  const onlineWaitTimeoutMs = ctx.onlineWaitTimeoutMs ?? ONLINE_WAIT_TIMEOUT_MS;

  let knownTotalSegs = initPos.knownTotalSegs;
  let segIdx = initPos.segIdx;
  let pendingSeekMs: number | null = initPos.pendingSeekMs;
  let segRetries = 0;
  let wasmFirstInEpoch = true;
  const framer = new CmafFragmentFramer();

  while (ctx.isActive() && !ctx.signal.aborted) {
    if (
      pendingSeekMs === null &&
      Number.isFinite(knownTotalSegs) &&
      segIdx >= knownTotalSegs
    ) {
      ctx.onEndOfStream();
      return;
    }

    // Wait for buffer budget BEFORE opening the next segment request so
    // pausing or filling the forward buffer holds ZERO open HTTP connections.
    await ctx.waitForBufferBudget(ctx.signal);
    if (!ctx.isActive() || ctx.signal.aborted) return;

    try {
      let url: string;
      try {
        url = buildSegmentUrl(ctx.track, segIdx, pendingSeekMs, ctx.resolveUrl);
      } catch (err) {
        ctx.onFatalError(
          err instanceof Error ? err.message : 'Invalid CMAF segment URL',
        );
        return;
      }

      // Launch init.mp4 and the first media segment in parallel on the wire,
      // while keeping SourceBuffer.appendBuffer strictly ordered (init first).
      const initPromise = ensureTrackInit(ctx);
      const segPromise = ctx.store.fetchSegment(url, ctx.signal);
      segPromise.catch(() => undefined);

      const initReady = await initPromise;
      if (!initReady || !ctx.isActive() || ctx.signal.aborted) {
        void segPromise
          .then((r) => r.body?.cancel().catch(() => undefined))
          .catch(() => undefined);
        return;
      }

      framer.reset();
      const resp = await segPromise;
      if (!ctx.isActive() || ctx.signal.aborted) return;
      if (!resp.ok) {
        // Past-the-end 404 on sequential pull signals clean end-of-stream.
        if (resp.status === 404 && pendingSeekMs === null && segIdx > 0) {
          ctx.onEndOfStream();
          return;
        }
        if (isNonRetryableHttpStatus(resp.status)) {
          ctx.onFatalError(`CMAF segment HTTP ${resp.status}`, {
            httpStatus: resp.status,
          });
          return;
        }
        throw new RetryableSegmentError(`CMAF segment HTTP ${resp.status}`);
      }

      const meta = parseSegmentResponseHeaders(resp.headers);
      if (meta.segCount !== null && meta.segCount > 0) {
        knownTotalSegs = meta.segCount;
      }

      if (ctx.track.wasm_raw) {
        const rawBuf = new Uint8Array(await resp.arrayBuffer());
        if (!ctx.isActive() || ctx.signal.aborted) return;
        const resolvedIdx = meta.segIdx !== null ? meta.segIdx : segIdx;
        const isLastSeg =
          Number.isFinite(knownTotalSegs) && resolvedIdx + 1 >= knownTotalSegs;
        const decoded = await ctx.getWasmAudioDecoder().transcode(rawBuf, {
          sequenceNumber: resolvedIdx + 1,
          targetChannels: ctx.track.channels ?? 2,
          reset: wasmFirstInEpoch,
          flushEof: isLastSeg,
          needInit: !ctx.isInitSent(),
          transferInput: true,
        });
        wasmFirstInEpoch = false;
        if (!ctx.isActive() || ctx.signal.aborted) return;
        if (
          !ctx.isInitSent() &&
          decoded.initSegment &&
          decoded.initSegment.byteLength > 0
        ) {
          ctx.markInitSent();
          ctx.enqueueAppend(decoded.initSegment, true);
        }
        if (decoded.mediaSegment && decoded.mediaSegment.byteLength > 0) {
          ctx.enqueueAppend(decoded.mediaSegment);
        }
        segRetries = 0;
        pendingSeekMs = null;
        segIdx = resolvedIdx + 1;
        continue;
      }

      if (!resp.body) {
        throw new RetryableSegmentError('CMAF segment empty response body');
      }

      const reader = resp.body.getReader();
      const respReceivedAt = performance.now();
      let firstChunkAt: number | null = null;
      let lastChunkAt = respReceivedAt;
      let segBytes = 0;

      try {
        while (ctx.isActive() && !ctx.signal.aborted) {
          const { done, value } = await reader.read();
          const readEnd = performance.now();
          if (done) break;
          if (!value || value.byteLength === 0) continue;

          if (firstChunkAt === null) {
            firstChunkAt = readEnd;
          }
          lastChunkAt = readEnd;
          segBytes += value.byteLength;

          let fragments: Uint8Array[];
          try {
            fragments = framer.push(value);
          } catch (ferr) {
            if (ferr instanceof CmafFrameError) {
              throw new RetryableSegmentError(ferr.message);
            }
            throw ferr;
          }
          for (const frag of fragments) {
            if (!ctx.isActive()) return;
            ctx.enqueueAppend(frag);
          }
        }
      } finally {
        try {
          reader.releaseLock();
        } catch {
          // Ignore if lock was already released.
        }
      }

      if (!ctx.isActive() || ctx.signal.aborted) return;

      let trailing: Uint8Array[];
      try {
        trailing = framer.finish();
      } catch (ferr) {
        if (ferr instanceof CmafFrameError) {
          throw new RetryableSegmentError(ferr.message);
        }
        throw ferr;
      }
      for (const frag of trailing) {
        if (!ctx.isActive()) return;
        ctx.enqueueAppend(frag);
      }

      if (segBytes > 0) {
        const transferMs = meta.cached
          ? lastChunkAt - respReceivedAt
          : firstChunkAt !== null
            ? lastChunkAt - firstChunkAt
            : 0;
        const switched = ctx.onSegmentSample?.({
          bytes: segBytes,
          transferMs,
          cached: meta.cached,
          nowMs: lastChunkAt,
        });
        if (switched) return;
      }

      segRetries = 0;
      pendingSeekMs = null;
      const resolvedIdx = meta.segIdx !== null ? meta.segIdx : segIdx;
      segIdx = resolvedIdx + 1;

      if (Number.isFinite(knownTotalSegs) && segIdx >= knownTotalSegs) {
        ctx.onEndOfStream();
        return;
      }
    } catch (err) {
      if (ctx.signal.aborted || !ctx.isActive()) return;
      if (err instanceof Error && err.name === 'AbortError') return;

      // If the browser reports offline (brief Wi-Fi/cellular handoff), wait for
      // the 'online' event before burning the bounded retry budget.
      if (typeof navigator !== 'undefined' && navigator.onLine === false) {
        await waitForOnline(ctx.signal, onlineWaitTimeoutMs);
        if (ctx.signal.aborted || !ctx.isActive()) return;
        continue;
      }

      segRetries += 1;
      const msg = err instanceof Error ? err.message : 'CMAF stream read failed';
      if (segRetries > maxRetries) {
        ctx.onFatalError(msg);
        return;
      }
      const delayMs =
        retryBackoff[segRetries - 1] ?? retryBackoff[retryBackoff.length - 1] ?? 250;
      await sleepAbortable(delayMs, ctx.signal);
    }
  }
}
