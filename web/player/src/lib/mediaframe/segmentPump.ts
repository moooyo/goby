import type { NativeStreamTrackDTO } from '../../../../shared/nativeSdk.ts';
import { DownloadWindow, MediaFetch } from './downloadWindow.ts';
import { CmafFrameError, CmafFragmentFramer } from './cmafFramer.ts';
import {
  buildSegmentUrl,
  computeInitialPullPosition,
  type PullPositionManifest,
} from './seekCoordinator.ts';
import type { WasmAudioDecoder } from './wasmAudioClient.ts';

export const MAX_SEGMENT_RETRIES = 3;
export const SEGMENT_RETRY_BACKOFF_MS: readonly number[] = [250, 750, 1500];
export const ONLINE_WAIT_TIMEOUT_MS = 30_000;
const SHORT_TAIL_EOS_TOLERANCE_MS = 250;

export function isNonRetryableHttpStatus(status: number): boolean {
  return (
    status === 400 ||
    status === 401 ||
    status === 403 ||
    status === 404 ||
    status === 409 ||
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
  readonly segEndMs: number | null;
}

export function parseSegmentResponseHeaders(
  headers: Headers | null | undefined,
): SegmentResponseMeta {
  return {
    cached: (headers?.get('X-Goby-Cache') ?? '').toUpperCase() === 'HIT',
    segIdx: parseNonNegativeHeaderInt(headers?.get('X-Goby-Seg-Index')),
    segCount: parseNonNegativeHeaderInt(headers?.get('X-Goby-Seg-Count')),
    segEndMs: parseNonNegativeHeaderInt(headers?.get('X-Goby-Seg-End-MS')),
  };
}

export class RetryableSegmentError extends Error {
  constructor(message: string) {
    super(message);
    this.name = 'RetryableSegmentError';
  }
}

interface ConsumerHandle {
  readonly kind: 'prefetch' | 'caller';
  readonly cleanup?: () => void;
  response?: Response;
}

interface InflightEntry {
  readonly url: string;
  readonly controller: AbortController;
  readonly promise: Promise<Response>;
  readonly consumers: Set<ConsumerHandle>;
  prefetchToken: ConsumerHandle | null;
}

/**
 * Manages cached `init.mp4` byte payloads and a single ref-counted in-flight
 * fetch table (`url -> InflightEntry`) for speculative startup prefetches and
 * caller-driven pulls, preserving cancellation from prefetch handoff all the
 * way through response-body consumption.
 */
export class SegmentFetchStore {
  readonly media = new MediaFetch();
  private readonly initCache = new Map<string, Uint8Array>();
  private readonly inflight = new Map<string, InflightEntry>();

  getCachedInit(url: string): Uint8Array | undefined {
    return this.initCache.get(url);
  }

  setCachedInit(url: string, data: Uint8Array): void {
    this.initCache.set(url, data);
  }

  prefetchInit(url: string): void {
    if (this.initCache.has(url)) return;
    this.startPrefetch(url);
  }

  prefetchSegment(url: string): void {
    this.startPrefetch(url);
  }

  fetchInit(url: string, signal: AbortSignal): Promise<Response> {
    return this.fetchOrAttach(url, signal);
  }

  fetchSegment(url: string, signal: AbortSignal): Promise<Response> {
    return this.fetchOrAttach(url, signal);
  }

  /**
   * Releases a consumer cleanly after its response body has been fully
   * consumed or closed without aborting the underlying fetch controller.
   */
  releaseResponse(resp: Response | null | undefined): void {
    if (!resp) return;
    const match = this.findConsumerByResponse(resp);
    if (!match) return;
    this.detachConsumer(match.entry, match.consumer, false);
  }

  /**
   * Detaches a consumer whose body reading stopped early or failed, aborting
   * the underlying fetch controller once zero consumers remain.
   */
  abortResponse(resp: Response | null | undefined): void {
    if (!resp) return;
    const match = this.findConsumerByResponse(resp);
    if (!match) return;
    this.detachConsumer(match.entry, match.consumer, true);
  }

  /**
   * Aborts every in-flight fetch (unclaimed prefetches and active consumers)
   * and clears the inflight table.
   */
  abortAll(): void {
    for (const entry of this.inflight.values()) {
      for (const consumer of entry.consumers) {
        consumer.cleanup?.();
      }
      entry.consumers.clear();
      entry.prefetchToken = null;
      entry.controller.abort();
    }
    this.inflight.clear();
  }

  abortAllPrefetches(): void {
    this.abortAll();
  }

  private startPrefetch(url: string): void {
    if (this.inflight.has(url)) return;
    const controller = new AbortController();
    const promise = this.media.get(url, controller.signal);
    const prefetchToken: ConsumerHandle = { kind: 'prefetch' };
    const entry: InflightEntry = {
      url,
      controller,
      promise,
      consumers: new Set([prefetchToken]),
      prefetchToken,
    };
    this.inflight.set(url, entry);

    // Prevent unhandled rejections if destroyed/aborted before consumption, and
    // evict a failed unclaimed prefetch so a subsequent pull starts fresh.
    promise.then(
      () => undefined,
      () => {
        if (
          entry.prefetchToken === prefetchToken &&
          entry.consumers.size === 1 &&
          entry.consumers.has(prefetchToken)
        ) {
          this.detachConsumer(entry, prefetchToken, false);
        }
      },
    );
  }

  private fetchOrAttach(url: string, signal: AbortSignal): Promise<Response> {
    const existing = this.inflight.get(url);
    if (existing && existing.prefetchToken) {
      if (signal.aborted) {
        this.detachConsumer(existing, existing.prefetchToken, true);
        return Promise.reject(new DOMException('Aborted', 'AbortError'));
      }
      return this.attachConsumer(existing, signal);
    }

    if (signal.aborted) {
      return Promise.reject(new DOMException('Aborted', 'AbortError'));
    }

    if (existing) {
      return this.media.get(url, signal);
    }

    const controller = new AbortController();
    const promise = this.media.get(url, controller.signal);
    promise.catch(() => undefined);
    const entry: InflightEntry = {
      url,
      controller,
      promise,
      consumers: new Set(),
      prefetchToken: null,
    };
    this.inflight.set(url, entry);
    return this.attachConsumer(entry, signal);
  }

  private attachConsumer(entry: InflightEntry, signal: AbortSignal): Promise<Response> {
    return new Promise<Response>((resolve, reject) => {
      let settled = false;
      const onAbort = () => {
        this.detachConsumer(entry, consumer, true);
        if (!settled) {
          settled = true;
          reject(new DOMException('Aborted', 'AbortError'));
        }
      };
      const consumer: ConsumerHandle = {
        kind: 'caller',
        cleanup: () => {
          signal.removeEventListener('abort', onAbort);
        },
      };

      // Attach caller before removing the prefetch token so the ref-count never
      // dips to zero during handoff.
      entry.consumers.add(consumer);
      if (entry.prefetchToken) {
        this.detachConsumer(entry, entry.prefetchToken, false);
      }
      signal.addEventListener('abort', onAbort, { once: true });

      entry.promise.then(
        (resp) => {
          if (settled || signal.aborted || !entry.consumers.has(consumer)) {
            this.detachConsumer(entry, consumer, true);
            if (entry.consumers.size === 0) {
              void resp.body?.cancel().catch(() => undefined);
            }
            if (!settled) {
              settled = true;
              reject(new DOMException('Aborted', 'AbortError'));
            }
            return;
          }
          consumer.response = resp;
          settled = true;
          resolve(resp);
        },
        (err) => {
          this.detachConsumer(entry, consumer, false);
          if (!settled) {
            settled = true;
            reject(err);
          }
        },
      );
    });
  }

  private detachConsumer(
    entry: InflightEntry,
    consumer: ConsumerHandle,
    abortIfLast: boolean,
  ): void {
    if (!entry.consumers.delete(consumer)) return;
    consumer.cleanup?.();
    if (entry.prefetchToken === consumer) {
      entry.prefetchToken = null;
    }
    if (entry.consumers.size === 0) {
      if (this.inflight.get(entry.url) === entry) {
        this.inflight.delete(entry.url);
      }
      if (abortIfLast) {
        entry.controller.abort();
      }
    }
  }

  private findConsumerByResponse(
    resp: Response,
  ): { readonly entry: InflightEntry; readonly consumer: ConsumerHandle } | null {
    for (const entry of this.inflight.values()) {
      for (const consumer of entry.consumers) {
        if (consumer.response === resp) {
          return { entry, consumer };
        }
      }
    }
    return null;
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
  readonly totalMs?: number;
  readonly segmentDurationMs?: number;
  readonly segEndMs?: number | null;
}

export interface SegmentPumpErrorDetail {
  readonly httpStatus?: number;
  readonly code?: string;
  readonly deterministic?: boolean;
}

export interface SegmentCompletedInfo {
  readonly segIdx: number;
  readonly segCount: number | null;
  readonly segEndMs: number | null;
}

export interface SegmentPumpContext {
  readonly manifest: PullPositionManifest;
  readonly track: NativeStreamTrackDTO;
  readonly fromMs: number;
  readonly signal: AbortSignal;
  readonly store: SegmentFetchStore;
  readonly resolveUrl: (rawPath: string) => string;
  readonly isActive: () => boolean;
  readonly isInitSent: () => boolean;
  readonly markInitSent: () => void;
  readonly waitForBufferBudget: (signal: AbortSignal) => Promise<void>;
  readonly waitForQueueHeadroom?: (signal: AbortSignal) => Promise<void>;
  readonly enqueueAppend: (data: Uint8Array, isInit?: boolean) => void;
  readonly getWasmAudioDecoder: () => WasmAudioDecoder;
  /** Optional authoritative segment count learned earlier on this track. */
  readonly knownSegmentCount?: number | null;
  /** Includes the current segment. Only enabled for independent video remux requests. */
  readonly downloadWidth?: () => number;
  readonly onBytes?: (bytes: number) => void;
  /**
   * Invoked after each non-WASM segment finishes reading with `bytes > 0`.
   * Return `true` when ABR triggered a variant switch and this pump should exit.
   */
  readonly onSegmentSample?: (sample: SegmentPumpSample) => boolean;
  readonly onSegmentCompleted?: (info: SegmentCompletedInfo) => void;
  readonly onEndOfStream: () => void;
  readonly onFatalError: (reason: string, detail?: SegmentPumpErrorDetail) => void;
  readonly maxSegmentRetries?: number;
  readonly retryBackoffMs?: readonly number[];
  readonly onlineWaitTimeoutMs?: number;
}

function createLinkedAbortController(parent: AbortSignal): {
  readonly controller: AbortController;
  readonly detach: () => void;
} {
  const controller = new AbortController();
  if (parent.aborted) {
    controller.abort();
    return { controller, detach: () => {} };
  }
  const onParentAbort = () => controller.abort();
  parent.addEventListener('abort', onParentAbort, { once: true });
  return {
    controller,
    detach: () => {
      parent.removeEventListener('abort', onParentAbort);
    },
  };
}

/**
 * Reads a full response body into an owned `Uint8Array` (full-buffer `ArrayBuffer`
 * view suitable for zero-copy Worker transfer) while actively cancelling the
 * underlying reader when `signal` aborts.
 */
async function readResponseBytesAbortable(
  resp: Response,
  signal: AbortSignal,
  onBytes?: (bytes: number) => void,
): Promise<Uint8Array> {
  if (signal.aborted) {
    void resp.body?.cancel().catch(() => undefined);
    throw new DOMException('Aborted', 'AbortError');
  }
  if (!resp.body) {
    const ab = await resp.arrayBuffer();
    if (signal.aborted) {
      throw new DOMException('Aborted', 'AbortError');
    }
    onBytes?.(ab.byteLength);
    return new Uint8Array(ab);
  }

  const reader = resp.body.getReader();
  const onAbort = () => {
    void reader.cancel().catch(() => undefined);
  };
  signal.addEventListener('abort', onAbort, { once: true });

  const chunks: Uint8Array[] = [];
  let totalBytes = 0;
  let completed = false;
  try {
    while (!signal.aborted) {
      const { done, value } = await reader.read();
      if (done) {
        completed = !signal.aborted;
        break;
      }
      if (value && value.byteLength > 0) {
        onBytes?.(value.byteLength);
        chunks.push(value);
        totalBytes += value.byteLength;
      }
    }
  } finally {
    signal.removeEventListener('abort', onAbort);
    if (!completed) {
      await reader.cancel().catch(() => undefined);
    }
    try {
      reader.releaseLock();
    } catch {
      // Ignore if lock was already released.
    }
  }

  if (signal.aborted) {
    throw new DOMException('Aborted', 'AbortError');
  }
  if (totalBytes === 0) {
    return new Uint8Array(0);
  }
  if (chunks.length === 1) {
    const single = chunks[0]!;
    if (
      single.byteOffset === 0 &&
      single.byteLength === single.buffer.byteLength &&
      single.buffer instanceof ArrayBuffer
    ) {
      return single;
    }
  }
  const out = new Uint8Array(totalBytes);
  let offset = 0;
  for (const c of chunks) {
    out.set(c, offset);
    offset += c.byteLength;
  }
  return out;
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

  const { controller: initAc, detach } = createLinkedAbortController(ctx.signal);
  let resp: Response | null = null;
  let consumed = false;
  try {
    resp = await ctx.store.fetchInit(initUrl, initAc.signal);
    if (!ctx.isActive() || ctx.signal.aborted) {
      initAc.abort();
      void resp.body?.cancel().catch(() => undefined);
      ctx.store.abortResponse(resp);
      return false;
    }
    if (!resp.ok) {
      void resp.body?.cancel().catch(() => undefined);
      ctx.store.releaseResponse(resp);
      consumed = true;
      if (isNonRetryableHttpStatus(resp.status)) {
        ctx.onFatalError(`CMAF init HTTP ${resp.status}`, { httpStatus: resp.status });
        return false;
      }
      throw new RetryableSegmentError(`CMAF init HTTP ${resp.status}`);
    }
    const buf = await readResponseBytesAbortable(resp, initAc.signal, ctx.store.media.fromBrowserCache(resp) ? undefined : ctx.onBytes);
    ctx.store.releaseResponse(resp);
    consumed = true;
    if (!ctx.isActive() || ctx.signal.aborted) return false;
    if (buf.byteLength === 0) {
      throw new RetryableSegmentError('CMAF init empty response body');
    }
    ctx.store.setCachedInit(initUrl, buf);
    ctx.markInitSent();
    ctx.enqueueAppend(buf, true);
    return true;
  } finally {
    detach();
    if (resp && !consumed) {
      initAc.abort();
      ctx.store.abortResponse(resp);
    }
  }
}

/**
 * Pulls progressive CMAF segments (or `.gbra` raw audio segments via
 * `WasmAudioDecoder`) sequentially for a single track epoch with parallel
 * `init.mp4` overlapping, incremental box framing, `X-Goby-Cache` ABR sampling,
 * bounded retry backoff, deterministic error short-circuiting, verified EOS,
 * and offline wait recovery.
 */
export async function pumpTrackSegments(ctx: SegmentPumpContext): Promise<void> {
  const ahead = ctx.downloadWidth && !ctx.track.wasm_raw &&
    typeof TransformStream === 'function' && typeof ByteLengthQueuingStrategy === 'function'
    ? new DownloadWindow(ctx.signal, ctx.store.media, ctx.onBytes) : undefined;
  try {
    await runSegmentPump(ctx, ahead);
  } finally {
    ahead?.close();
  }
}

async function runSegmentPump(ctx: SegmentPumpContext, ahead?: DownloadWindow): Promise<void> {
  const initPos = computeInitialPullPosition(
    ctx.manifest,
    ctx.track,
    ctx.fromMs,
    ctx.knownSegmentCount,
  );
  const maxRetries = ctx.maxSegmentRetries ?? MAX_SEGMENT_RETRIES;
  const retryBackoff = ctx.retryBackoffMs ?? SEGMENT_RETRY_BACKOFF_MS;
  const onlineWaitTimeoutMs = ctx.onlineWaitTimeoutMs ?? ONLINE_WAIT_TIMEOUT_MS;

  let authoritativeTotalSegs: number | null =
    typeof ctx.knownSegmentCount === 'number' &&
    Number.isInteger(ctx.knownSegmentCount) &&
    ctx.knownSegmentCount > 0
      ? ctx.knownSegmentCount
      : typeof ctx.manifest.segment_count === 'number' &&
          Number.isInteger(ctx.manifest.segment_count) &&
          ctx.manifest.segment_count > 0
        ? ctx.manifest.segment_count
        : null;
  let knownTotalSegs = initPos.knownTotalSegs;
  let segIdx = initPos.segIdx;
  let pendingSeekMs: number | null = initPos.pendingSeekMs;
  let segRetries = 0;
  let parallelFailed = false;
  let wasmFirstInEpoch = true;
  let hasReceivedAnySegment = false;
  let lastSegEndMs: number | null = null;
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

    const { controller: segAc, detach: detachSegAbort } = createLinkedAbortController(
      ctx.signal,
    );
    let activeResp: Response | null = null;
    let respReleased = false;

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
      const fetchStartedAt = performance.now();
      const initPromise = ensureTrackInit(ctx);
      const queued = pendingSeekMs === null ? ahead?.take(segIdx, segAc.signal) : undefined;
      const segPromise = queued ?? ctx.store.fetchSegment(url, segAc.signal);
      segPromise.catch(() => undefined);

      const initReady = await initPromise;
      if (!initReady || !ctx.isActive() || ctx.signal.aborted) {
        segAc.abort();
        void segPromise
          .then((r) => {
            ctx.store.abortResponse(r);
            return r.body?.cancel().catch(() => undefined);
          })
          .catch(() => undefined);
        return;
      }

      framer.reset();
      const resp = await segPromise;
      activeResp = resp;
      if (!ctx.isActive() || ctx.signal.aborted) {
        segAc.abort();
        ctx.store.abortResponse(resp);
        respReleased = true;
        void resp.body?.cancel().catch(() => undefined);
        return;
      }

      if (!resp.ok) {
        void resp.body?.cancel().catch(() => undefined);
        ctx.store.releaseResponse(resp);
        respReleased = true;
        if (resp.status === 404) {
          // Never infer EOS from an in-range 404. Only treat 404 as clean EOS
          // when past a verified authoritative segment count, past a verified
          // final segment end timestamp, or on an unknown-duration stream after
          // receiving at least one segment.
          const isVerifiedPastEnd =
            pendingSeekMs === null &&
            segIdx > 0 &&
            hasReceivedAnySegment &&
            (authoritativeTotalSegs !== null
              ? segIdx >= authoritativeTotalSegs
              : ctx.manifest.duration_ms > 0
                ? lastSegEndMs !== null &&
                  lastSegEndMs >= ctx.manifest.duration_ms - SHORT_TAIL_EOS_TOLERANCE_MS
                : true);
          if (isVerifiedPastEnd) {
            ctx.onEndOfStream();
            return;
          }
          ctx.onFatalError('CMAF segment HTTP 404', { httpStatus: 404 });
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

      const local = ctx.store.media.fromBrowserCache(resp);
      const countBytes = queued || local ? undefined : ctx.onBytes;
      ahead?.observePolicy(resp);
      const meta = parseSegmentResponseHeaders(resp.headers);
      if (meta.segCount !== null && meta.segCount > 0) {
        authoritativeTotalSegs = meta.segCount;
        knownTotalSegs = meta.segCount;
      }

      if (ahead && ctx.downloadWidth && authoritativeTotalSegs !== null && meta.segIdx !== null) {
        // The time-based alias may resolve to a different index than the grid estimate.
        // Never speculate past an unknown end or trust a mismatched numbered response.
        if ((pendingSeekMs === null && meta.segIdx !== segIdx) || meta.segIdx >= authoritativeTotalSegs) {
          ctx.onFatalError('Unexpected CMAF segment index', { deterministic: true });
          return;
        }
        const width = parallelFailed ? 1 : Math.min(4, Math.max(1, Math.floor(ctx.downloadWidth())));
        ahead.fill(meta.segIdx, authoritativeTotalSegs, width, (index) =>
          buildSegmentUrl(ctx.track, index, null, ctx.resolveUrl),
        );
      }
      if (ctx.track.wasm_raw) {
        const rawBuf = await readResponseBytesAbortable(resp, segAc.signal, countBytes);
        ctx.store.releaseResponse(resp);
        respReleased = true;
        if (!ctx.isActive() || ctx.signal.aborted) return;
        if (rawBuf.byteLength === 0) {
          throw new RetryableSegmentError('CMAF segment empty response body');
        }
        const resolvedIdx = meta.segIdx !== null ? meta.segIdx : segIdx;
        const isLastSeg =
          Number.isFinite(knownTotalSegs) && resolvedIdx + 1 >= knownTotalSegs;
        let decoded;
        try {
          decoded = await ctx.getWasmAudioDecoder().transcode(rawBuf, {
            sequenceNumber: resolvedIdx + 1,
            targetChannels: ctx.track.channels ?? 2,
            reset: wasmFirstInEpoch,
            flushEof: isLastSeg,
            needInit: !ctx.isInitSent(),
            transferInput: true,
          });
        } catch (werr) {
          if (!ctx.isActive() || ctx.signal.aborted) return;
          const msg = werr instanceof Error ? werr.message : 'WASM audio decode failed';
          ctx.onFatalError(msg, { code: 'wasm_decode_failed', deterministic: true });
          return;
        }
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
        if (decoded.mediaSegment?.byteLength) {
          ctx.enqueueAppend(decoded.mediaSegment);
          hasReceivedAnySegment = true;
        } else if (isLastSeg && !hasReceivedAnySegment) {
          ctx.onFatalError('WASM audio decoder produced no frames', { code: 'wasm_decode_failed', deterministic: true });
          return;
        }
        if (meta.segEndMs !== null) {
          lastSegEndMs = meta.segEndMs;
        }
        ctx.onSegmentCompleted?.({
          segIdx: resolvedIdx,
          segCount: authoritativeTotalSegs,
          segEndMs: meta.segEndMs,
        });
        segRetries = 0;
        pendingSeekMs = null;
        segIdx = resolvedIdx + 1;
        if (Number.isFinite(knownTotalSegs) && segIdx >= knownTotalSegs) {
          ctx.onEndOfStream();
          return;
        }
        continue;
      }

      if (!resp.body) {
        ctx.store.releaseResponse(resp);
        respReleased = true;
        throw new RetryableSegmentError('CMAF segment empty response body');
      }

      const reader = resp.body.getReader();
      const onSegAbort = () => {
        void reader.cancel().catch(() => undefined);
      };
      segAc.signal.addEventListener('abort', onSegAbort, { once: true });

      const respReceivedAt = performance.now();
      let firstChunkAt: number | null = null;
      let lastChunkAt = respReceivedAt;
      let segBytes = 0;
      let bodyCompleted = false;

      try {
        while (ctx.isActive() && !segAc.signal.aborted) {
          const { done, value } = await reader.read();
          const readEnd = performance.now();
          if (done) {
            bodyCompleted = ctx.isActive() && !segAc.signal.aborted;
            break;
          }
          if (!value || value.byteLength === 0) continue;

          if (firstChunkAt === null) {
            firstChunkAt = readEnd;
          }
          lastChunkAt = readEnd;
          countBytes?.(value.byteLength);
          segBytes += value.byteLength;

          let fragments: Uint8Array[];
          try {
            fragments = framer.push(value);
          } catch (ferr) {
            if (ferr instanceof CmafFrameError) {
              if (!ferr.retryable) {
                segAc.abort();
                await reader.cancel().catch(() => undefined);
                ctx.store.abortResponse(resp);
                respReleased = true;
                ctx.onFatalError(ferr.message, {
                  code: ferr.code,
                  deterministic: true,
                });
                return;
              }
              throw new RetryableSegmentError(ferr.message);
            }
            throw ferr;
          }
          for (const frag of fragments) {
            if (ctx.waitForQueueHeadroom) {
              await ctx.waitForQueueHeadroom(segAc.signal);
            }
            if (!ctx.isActive() || segAc.signal.aborted) return;
            ctx.enqueueAppend(frag);
          }
        }
      } finally {
        segAc.signal.removeEventListener('abort', onSegAbort);
        if (!bodyCompleted) {
          segAc.abort();
          await reader.cancel().catch(() => undefined);
          if (!respReleased) {
            ctx.store.abortResponse(resp);
            respReleased = true;
          }
        } else if (!respReleased) {
          ctx.store.releaseResponse(resp);
          respReleased = true;
        }
        try {
          reader.releaseLock();
        } catch {
          // Ignore if lock was already released.
        }
      }

      if (!ctx.isActive() || ctx.signal.aborted) return;

      if (segBytes === 0) {
        throw new RetryableSegmentError('CMAF segment empty response body');
      }

      let trailing: Uint8Array[];
      try {
        trailing = framer.finish();
      } catch (ferr) {
        if (ferr instanceof CmafFrameError) {
          if (!ferr.retryable) {
            ctx.onFatalError(ferr.message, {
              code: ferr.code,
              deterministic: true,
            });
            return;
          }
          throw new RetryableSegmentError(ferr.message);
        }
        throw ferr;
      }
      for (const frag of trailing) {
        if (!ctx.isActive()) return;
        ctx.enqueueAppend(frag);
      }

      const prevSegEndMs = lastSegEndMs;
      hasReceivedAnySegment = true;
      if (meta.segEndMs !== null) {
        lastSegEndMs = meta.segEndMs;
      }
      const resolvedIdx = meta.segIdx !== null ? meta.segIdx : segIdx;
      ctx.onSegmentCompleted?.({
        segIdx: resolvedIdx,
        segCount: authoritativeTotalSegs,
        segEndMs: meta.segEndMs,
      });

      const transferMs = meta.cached
        ? lastChunkAt - respReceivedAt
        : firstChunkAt !== null
          ? lastChunkAt - firstChunkAt
          : 0;
      const totalMs = Math.max(0, lastChunkAt - fetchStartedAt);
      const segmentDurationMs =
        meta.segEndMs !== null && prevSegEndMs !== null && meta.segEndMs > prevSegEndMs
          ? meta.segEndMs - prevSegEndMs
          : ctx.manifest.grid_duration_ms > 0
            ? ctx.manifest.grid_duration_ms
            : undefined;
      // Draining an already buffered response is not a network throughput sample.
      const switched = !local && !queued && ctx.onSegmentSample?.({
        bytes: segBytes,
        transferMs,
        cached: meta.cached,
        nowMs: lastChunkAt,
        totalMs,
        segmentDurationMs,
        segEndMs: meta.segEndMs,
      });
      if (switched) return;

      segRetries = 0;
      pendingSeekMs = null;
      segIdx = resolvedIdx + 1;

      if (Number.isFinite(knownTotalSegs) && segIdx >= knownTotalSegs) {
        ctx.onEndOfStream();
        return;
      }
    } catch (err) {
      // A proxy that dislikes concurrent requests must not trigger a retry
      // storm. Resume sequentially until a new seek or track epoch.
      parallelFailed = true;
      ahead?.cancel();
      segAc.abort();
      if (activeResp && !respReleased) {
        ctx.store.abortResponse(activeResp);
        respReleased = true;
      }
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
    } finally {
      detachSegAbort();
      if (!respReleased) segAc.abort();
      if (activeResp && !respReleased) {
        ctx.store.abortResponse(activeResp);
      }
    }
  }
}
