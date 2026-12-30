// Shared retry, backoff, offline wait, response header parsing, and verified EOS
// harness for CMAF and WASM raw-audio segment pumps.

import type { NativeStreamTrackDTO } from '@goby/shared/nativeSdk';
import {
  computeInitialPullPosition,
  type PullPositionManifest,
} from './seekCoordinator.ts';
import { MediaTransport } from './mediaTransport.ts';
import type { WasmAudioDecoder } from './wasmAudioClient.ts';
import { pumpCmafTrack } from './cmafSegmentPump.ts';
import { pumpWasmAudioTrack } from './wasmAudioSegmentPump.ts';

export { MediaTransport, MediaTransport as SegmentFetchStore };

export const MAX_SEGMENT_RETRIES = 3;
export const SEGMENT_RETRY_BACKOFF_MS: readonly number[] = [250, 750, 1500];
export const ONLINE_WAIT_TIMEOUT_MS = 30_000;
const SHORT_TAIL_EOS_TOLERANCE_MS = 250;
const PARALLEL_RECOVERY_SEGMENTS = 2;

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

export function createLinkedAbortController(parent: AbortSignal): {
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
export async function readResponseBytesAbortable(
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
  readonly store: MediaTransport;
  readonly resolveUrl: (rawPath: string) => string;
  readonly isActive: () => boolean;
  readonly isInitSent: () => boolean;
  readonly markInitSent: () => void;
  readonly waitForBufferBudget: (signal: AbortSignal) => Promise<void>;
  /** Optional lookahead pre-check so WASM lookahead skips speculative fetches that would park over budget. */
  readonly hasLookaheadBudget?: (curSegDurSec?: number) => boolean;
  readonly waitForQueueHeadroom?: (signal: AbortSignal) => Promise<void>;
  readonly enqueueAppend: (
    data: Uint8Array,
    isInit?: boolean,
    range?: { readonly startSec?: number; readonly endSec?: number },
  ) => void;
  readonly getWasmAudioDecoder: () => WasmAudioDecoder;
  /** When true, stream HTTP GBRA chunks progressively to `WasmAudioDecoder.transcodeStream`. */
  readonly streamWasmAudio?: () => boolean;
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

export interface TrackPumpLoopState {
  authoritativeTotalSegs: number | null;
  knownTotalSegs: number;
  segIdx: number;
  pendingSeekMs: number | null;
  parallelCooldownSegs: number;
  hasReceivedAnySegment: boolean;
  lastSegEndMs: number | null;
}

export type SegmentStepOutcome = 'continue' | 'stop';

/**
 * Classifies a non-OK HTTP segment response, handling verified past-end 404 as
 * clean EOS, deterministic 4xx as fatal errors, and transient 5xx as retryable.
 * Returns `'stop'` if the loop should exit immediately.
 */
export function handleHttpErrorStatus(
  ctx: SegmentPumpContext,
  state: TrackPumpLoopState,
  status: number,
): SegmentStepOutcome {
  if (status === 404) {
    const isVerifiedPastEnd =
      state.pendingSeekMs === null &&
      state.segIdx > 0 &&
      state.hasReceivedAnySegment &&
      (state.authoritativeTotalSegs !== null
        ? state.segIdx >= state.authoritativeTotalSegs
        : ctx.manifest.duration_ms > 0
          ? state.lastSegEndMs !== null &&
            state.lastSegEndMs >= ctx.manifest.duration_ms - SHORT_TAIL_EOS_TOLERANCE_MS
          : true);
    if (isVerifiedPastEnd) {
      ctx.onEndOfStream();
      return 'stop';
    }
    ctx.onFatalError('CMAF segment HTTP 404', { httpStatus: 404 });
    return 'stop';
  }
  if (isNonRetryableHttpStatus(status)) {
    ctx.onFatalError(`CMAF segment HTTP ${status}`, { httpStatus: status });
    return 'stop';
  }
  throw new RetryableSegmentError(`CMAF segment HTTP ${status}`);
}

/**
 * Shared sequential track pump harness managing initial pull position, EOS
 * termination, parallel-cooldown recovery, offline wait, and bounded retry backoff.
 */
export async function runTrackPumpHarness(
  ctx: SegmentPumpContext,
  hooks: {
    readonly step: (state: TrackPumpLoopState) => Promise<SegmentStepOutcome>;
    readonly onTransientError?: () => void;
    readonly onCleanup?: () => void;
  },
): Promise<void> {
  const initPos = computeInitialPullPosition(
    ctx.manifest,
    ctx.track,
    ctx.fromMs,
    ctx.knownSegmentCount,
  );
  const maxRetries = ctx.maxSegmentRetries ?? MAX_SEGMENT_RETRIES;
  const retryBackoff = ctx.retryBackoffMs ?? SEGMENT_RETRY_BACKOFF_MS;
  const onlineWaitTimeoutMs = ctx.onlineWaitTimeoutMs ?? ONLINE_WAIT_TIMEOUT_MS;

  const state: TrackPumpLoopState = {
    authoritativeTotalSegs:
      typeof ctx.knownSegmentCount === 'number' &&
      Number.isInteger(ctx.knownSegmentCount) &&
      ctx.knownSegmentCount > 0
        ? ctx.knownSegmentCount
        : null,
    knownTotalSegs: initPos.knownTotalSegs,
    segIdx: initPos.segIdx,
    pendingSeekMs: initPos.pendingSeekMs,
    // Wait until the first segment body of a startup/seek epoch settles before
    // opening speculative lookahead requests so rapid scene-hunting seeks never
    // waste 3 speculative segments per intermediate jump.
    parallelCooldownSegs: 1,
    hasReceivedAnySegment: false,
    lastSegEndMs: null,
  };

  let segRetries = 0;

  try {
    while (ctx.isActive() && !ctx.signal.aborted) {
      if (
        state.pendingSeekMs === null &&
        Number.isFinite(state.knownTotalSegs) &&
        state.segIdx >= state.knownTotalSegs
      ) {
        ctx.onEndOfStream();
        return;
      }

      try {
        const outcome = await hooks.step(state);
        if (outcome === 'stop') return;
        segRetries = 0;
        if (state.parallelCooldownSegs > 0) state.parallelCooldownSegs -= 1;
        if (
          state.pendingSeekMs === null &&
          Number.isFinite(state.knownTotalSegs) &&
          state.segIdx >= state.knownTotalSegs
        ) {
          ctx.onEndOfStream();
          return;
        }
      } catch (err) {
        state.parallelCooldownSegs = PARALLEL_RECOVERY_SEGMENTS;
        hooks.onTransientError?.();
        if (ctx.signal.aborted || !ctx.isActive()) return;
        if (err instanceof Error && err.name === 'AbortError') return;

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
  } finally {
    hooks.onCleanup?.();
  }
}

/**
 * Pulls progressive CMAF segments (or `.gbra` raw audio segments via
 * `WasmAudioDecoder`) sequentially for a single track epoch.
 */
export function pumpTrackSegments(ctx: SegmentPumpContext): Promise<void> {
  return ctx.track.wasm_raw ? pumpWasmAudioTrack(ctx) : pumpCmafTrack(ctx);
}
