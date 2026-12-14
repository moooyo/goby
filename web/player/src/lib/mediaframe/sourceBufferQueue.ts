import {
  bufferedAheadSec,
  computeDisjointRangesToEvict,
  computeRewindTargetSec,
} from './seekCoordinator.ts';

export type SourceBufferOp =
  | { kind: 'abort' }
  | { kind: 'remove'; start: number; end: number }
  | { kind: 'changeType'; mimeType: string }
  | { kind: 'append'; data: Uint8Array; isInit?: boolean };

export const MAX_QUOTA_RETRIES = 6;
export const QUOTA_RETRY_DELAY_MS = 250;
export const SIBLING_EVICT_RETRY_DELAY_MS = 50;

export function isQuotaExceededError(err: unknown): boolean {
  if (typeof DOMException !== 'undefined' && err instanceof DOMException) {
    return err.name === 'QuotaExceededError';
  }
  return (
    typeof err === 'object' &&
    err !== null &&
    (err as { name?: unknown }).name === 'QuotaExceededError'
  );
}

/**
 * Returns the backing ArrayBuffer directly without copying when `data` spans
 * its entire ArrayBuffer; slices only when `data` is a sub-view or non-ArrayBuffer.
 */
export function toAppendArrayBuffer(data: Uint8Array): ArrayBuffer {
  return data.byteOffset === 0 &&
    data.byteLength === data.buffer.byteLength &&
    data.buffer instanceof ArrayBuffer
    ? data.buffer
    : (data.buffer.slice(
        data.byteOffset,
        data.byteOffset + data.byteLength,
      ) as ArrayBuffer);
}

export interface BufferBudgetConfig {
  readonly evictBehindSec?: number;
  readonly bufferAheadSec?: number;
  readonly resumeBufferAheadSec?: number;
}

/**
 * Shared dynamic buffer window shared across sibling SourceBuffers in a player
 * instance. ManagedMediaSource (iOS Safari) starts with tighter bounds, and
 * `bufferAheadSec` shrinks dynamically under `QuotaExceededError` pressure.
 */
export class BufferBudget {
  readonly evictBehindSec: number;
  bufferAheadSec: number;
  resumeBufferAheadSec: number;

  constructor(engineKind: 'managed' | 'standard', overrides?: BufferBudgetConfig) {
    if (engineKind === 'managed') {
      this.evictBehindSec = overrides?.evictBehindSec ?? 15;
      this.bufferAheadSec = overrides?.bufferAheadSec ?? 24;
      this.resumeBufferAheadSec = overrides?.resumeBufferAheadSec ?? 12;
    } else {
      this.evictBehindSec = overrides?.evictBehindSec ?? 30;
      this.bufferAheadSec = overrides?.bufferAheadSec ?? 45;
      this.resumeBufferAheadSec = overrides?.resumeBufferAheadSec ?? 20;
    }
  }

  shrinkOnQuotaExceeded(): void {
    this.bufferAheadSec = Math.max(8, Math.floor(this.bufferAheadSec * 0.6));
    this.resumeBufferAheadSec = Math.min(
      this.resumeBufferAheadSec,
      Math.max(4, Math.floor(this.bufferAheadSec * 0.5)),
    );
  }
}

export interface SourceBufferQueueHost {
  readonly budget: BufferBudget;
  isDestroyed(): boolean;
  getMediaSourceReadyState(): ReadyState | null;
  getCurrentTime(): number;
  isStreamingAllowed(): boolean;
  evictSiblingTracksBehind(
    exclude: SourceBufferQueue,
    nowSec: number,
    behindWindow: number,
  ): boolean;
  /**
   * Invoked synchronously when QuotaExceededError triggers forward eviction
   * so the host can abort any in-flight segment pull immediately.
   */
  onForwardEvictionStarted(queue: SourceBufferQueue): void;
  /**
   * Invoked on `updateend` once the forward eviction `remove()` completes so
   * the host can rewind segment pulling to `cutoffSec`.
   */
  onForwardEvictionRewind(queue: SourceBufferQueue, cutoffSec: number): void;
  onAfterUpdateEnd(queue: SourceBufferQueue): void;
  onFatalError(message: string): void;
}

export interface SourceBufferQueueOptions {
  readonly kind: 'video' | 'audio';
  readonly mimeType: string;
  readonly sourceBuffer: SourceBuffer;
  readonly host: SourceBufferQueueHost;
  readonly maxQuotaRetries?: number;
  readonly quotaRetryDelayMs?: number;
  readonly siblingEvictRetryDelayMs?: number;
}

export interface ResetForRestartOptions {
  readonly nextMimeType: string;
  readonly trackChanged: boolean;
  readonly removeForwardFromSec: number | null;
  readonly removeForwardEndSec: number;
  readonly evictDisjointAroundSec: number | null;
}

/**
 * Serializes all mutating `SourceBuffer` operations (`abort`, `changeType`,
 * `remove`, `appendBuffer`) for a single track, manages behind/forward/disjoint
 * eviction and `QuotaExceededError` shrink/retry recovery, and exposes
 * promise-based forward-buffer & queue-depth backpressure.
 */
export class SourceBufferQueue {
  readonly kind: 'video' | 'audio';
  readonly sourceBuffer: SourceBuffer;

  private readonly host: SourceBufferQueueHost;
  private readonly maxQuotaRetries: number;
  private readonly quotaRetryDelayMs: number;
  private readonly siblingEvictRetryDelayMs: number;

  private mimeType: string;
  private ops: SourceBufferOp[] = [];
  private generation = 0;
  private initAppended = false;
  private pendingRewindSec: number | null = null;
  private quotaRetries = 0;
  private quotaRetryTimer: ReturnType<typeof setTimeout> | null = null;
  private pausedForForwardBuffer = false;
  private backpressureWake: Array<() => void> = [];

  constructor(opts: SourceBufferQueueOptions) {
    this.kind = opts.kind;
    this.mimeType = opts.mimeType;
    this.sourceBuffer = opts.sourceBuffer;
    this.host = opts.host;
    this.maxQuotaRetries = opts.maxQuotaRetries ?? MAX_QUOTA_RETRIES;
    this.quotaRetryDelayMs = opts.quotaRetryDelayMs ?? QUOTA_RETRY_DELAY_MS;
    this.siblingEvictRetryDelayMs =
      opts.siblingEvictRetryDelayMs ?? SIBLING_EVICT_RETRY_DELAY_MS;

    this.sourceBuffer.mode = 'segments';
    this.sourceBuffer.addEventListener('updateend', this.handleUpdateEnd);
    this.sourceBuffer.addEventListener('error', this.handleError);
  }

  getMimeType(): string {
    return this.mimeType;
  }

  hasInitAppended(): boolean {
    return this.initAppended;
  }

  getPendingOpCount(): number {
    return this.ops.length;
  }

  isIdle(): boolean {
    return this.ops.length === 0 && !this.sourceBuffer.updating;
  }

  canChangeType(nextMimeType: string): boolean {
    return (
      nextMimeType === this.mimeType ||
      typeof this.sourceBuffer.changeType === 'function'
    );
  }

  getBufferedAheadSec(): number {
    return bufferedAheadSec(this.sourceBuffer.buffered, this.host.getCurrentTime());
  }

  enqueueAppend(data: Uint8Array, isInit = false): void {
    this.ops.push({ kind: 'append', data, isInit });
    this.drain();
  }

  /**
   * Resets the operation queue for a track restart (seek, quality switch, or
   * audio track hot-switch), queuing optional `abort`, disjoint island eviction,
   * forward replacement removal, and `changeType` operations in strict order.
   */
  resetForRestart(opts: ResetForRestartOptions): void {
    this.generation += 1;
    this.pendingRewindSec = null;
    this.clearQuotaRetryTimer();
    this.quotaRetries = 0;
    this.ops.length = 0;
    if (opts.trackChanged) {
      this.initAppended = false;
    }
    this.pausedForForwardBuffer = false;
    this.wakeBackpressure();

    if (this.host.getMediaSourceReadyState() === 'open') {
      if (!this.sourceBuffer.updating) {
        try {
          this.sourceBuffer.abort();
        } catch {
          // Safe to ignore when SourceBuffer has no active append.
        }
      } else {
        // Queue abort so stale segment-parser state is flushed as soon as the
        // in-progress SourceBuffer update finishes (critical on Safari MSE).
        this.ops.push({ kind: 'abort' });
      }
    }

    if (opts.evictDisjointAroundSec !== null) {
      const disjoint = computeDisjointRangesToEvict(
        this.sourceBuffer.buffered,
        opts.evictDisjointAroundSec,
        this.host.budget.evictBehindSec,
        this.host.budget.bufferAheadSec,
      );
      for (const span of disjoint) {
        this.ops.push({ kind: 'remove', start: span.start, end: span.end });
      }
    }

    if (opts.removeForwardFromSec !== null) {
      this.ops.push({
        kind: 'remove',
        start: opts.removeForwardFromSec,
        end: opts.removeForwardEndSec,
      });
    }

    if (opts.nextMimeType !== this.mimeType) {
      this.ops.push({ kind: 'changeType', mimeType: opts.nextMimeType });
      this.mimeType = opts.nextMimeType;
    }

    this.drain();
  }

  /**
   * Prepares the queue for rewinding after forward eviction has finished,
   * preserving any pending `changeType` op and returning the clamped rewind time.
   */
  prepareForRewind(rewindSec: number): number {
    this.generation += 1;
    this.clearQuotaRetryTimer();
    this.ops = this.ops.filter((op) => op.kind === 'changeType');
    this.pausedForForwardBuffer = false;
    this.wakeBackpressure();

    if (
      this.host.getMediaSourceReadyState() === 'open' &&
      !this.sourceBuffer.updating
    ) {
      try {
        this.sourceBuffer.abort();
      } catch {
        // Safe to ignore when SourceBuffer has no active segment parser state.
      }
    }

    const nowSec = Math.max(0, this.host.getCurrentTime());
    return computeRewindTargetSec(this.sourceBuffer.buffered, nowSec, rewindSec);
  }

  onTimeUpdate(nowSec: number): void {
    this.evictBehind(nowSec);
    if (
      this.host.isStreamingAllowed() &&
      this.ops.length < 4 &&
      this.getBufferedAheadSec() < this.host.budget.resumeBufferAheadSec
    ) {
      this.pausedForForwardBuffer = false;
      this.wakeBackpressure();
    }
  }

  /**
   * Waits until ManagedMediaSource streaming is allowed, the pending op queue
   * has headroom, and forward buffer hysteresis allows pulling the next segment.
   */
  async waitForBudget(isStale: () => boolean, signal: AbortSignal): Promise<void> {
    while (!this.host.isDestroyed() && !isStale() && !signal.aborted) {
      const ahead = this.getBufferedAheadSec();
      if (ahead >= this.host.budget.bufferAheadSec) {
        this.pausedForForwardBuffer = true;
      } else if (
        this.pausedForForwardBuffer &&
        ahead < this.host.budget.resumeBufferAheadSec
      ) {
        this.pausedForForwardBuffer = false;
      }
      if (
        this.host.isStreamingAllowed() &&
        this.ops.length < 6 &&
        !this.pausedForForwardBuffer
      ) {
        return;
      }
      await new Promise<void>((resolve) => {
        const onAbort = () => resolve();
        signal.addEventListener('abort', onAbort, { once: true });
        this.backpressureWake.push(() => {
          signal.removeEventListener('abort', onAbort);
          resolve();
        });
      });
    }
  }

  wakeBackpressure(): void {
    if (this.backpressureWake.length === 0) return;
    const callbacks = this.backpressureWake.splice(0, this.backpressureWake.length);
    for (const cb of callbacks) cb();
  }

  evictBehind(
    nowSec: number,
    behindWindow = this.host.budget.evictBehindSec,
  ): boolean {
    if (this.host.isDestroyed() || !this.isMediaSourceWritable()) return false;
    if (this.sourceBuffer.updating) return false;
    const br = this.sourceBuffer.buffered;
    if (br.length === 0) return false;
    const start = br.start(0);
    const removeEnd = nowSec - behindWindow;
    const minSpan = behindWindow <= 1 ? 0.25 : 2;
    if (removeEnd > start + minSpan) {
      try {
        this.sourceBuffer.remove(start, removeEnd);
        return true;
      } catch {
        // Ignore concurrent remove errors.
      }
    }
    return false;
  }

  evictForward(nowSec: number, keepAheadSec = 6): number | null {
    if (this.host.isDestroyed() || !this.isMediaSourceWritable()) return null;
    if (this.sourceBuffer.updating) return null;
    const br = this.sourceBuffer.buffered;
    if (br.length === 0) return null;
    const lastIdx = br.length - 1;
    const rangeStart = br.start(lastIdx);
    const rangeEnd = br.end(lastIdx);
    const removeStart = Math.max(nowSec + keepAheadSec, rangeStart);
    if (rangeEnd > removeStart + 0.5) {
      try {
        this.sourceBuffer.remove(removeStart, rangeEnd);
        return removeStart;
      } catch {
        // Ignore concurrent remove errors.
      }
    }
    return null;
  }

  drain(): void {
    // Allow readyState === 'ended' because MSE transitions 'ended' -> 'open'
    // when appendBuffer()/remove() runs (e.g. seeking backward after playback ends).
    if (this.host.isDestroyed() || !this.isMediaSourceWritable()) return;
    while (!this.sourceBuffer.updating && this.ops.length > 0) {
      const next = this.ops[0]!;
      if (next.kind === 'abort') {
        this.ops.shift();
        if (this.host.getMediaSourceReadyState() === 'open') {
          try {
            this.sourceBuffer.abort();
          } catch {
            // Safe to ignore when SourceBuffer has no active segment parser state.
          }
        }
        continue;
      }

      if (next.kind === 'changeType') {
        this.ops.shift();
        try {
          this.sourceBuffer.changeType?.(next.mimeType);
        } catch (err) {
          this.host.onFatalError(
            err instanceof Error ? err.message : 'SourceBuffer.changeType failed',
          );
          return;
        }
        continue;
      }

      if (next.kind === 'remove') {
        this.ops.shift();
        const br = this.sourceBuffer.buffered;
        if (br.length === 0) continue;
        const maxEnd = br.end(br.length - 1);
        const start = Math.max(br.start(0), next.start);
        const end = Math.min(maxEnd + 0.1, next.end);
        if (end > start + 0.05) {
          try {
            this.sourceBuffer.remove(start, end);
            return; // Wait for updateend before next op.
          } catch {
            continue;
          }
        }
        continue;
      }

      try {
        const ab = toAppendArrayBuffer(next.data);
        this.sourceBuffer.appendBuffer(ab);
        if (next.isInit) {
          this.initAppended = true;
        }
        this.quotaRetries = 0;
        this.ops.shift();
        return; // Wait for updateend.
      } catch (err) {
        if (isQuotaExceededError(err)) {
          this.handleQuotaExceeded();
          return;
        }
        this.host.onFatalError(
          err instanceof Error ? err.message : 'SourceBuffer append failed',
        );
        return;
      }
    }
  }

  destroy(): void {
    this.generation += 1;
    this.pendingRewindSec = null;
    this.clearQuotaRetryTimer();
    this.ops.length = 0;
    this.wakeBackpressure();
    this.sourceBuffer.removeEventListener('updateend', this.handleUpdateEnd);
    this.sourceBuffer.removeEventListener('error', this.handleError);
  }

  private isMediaSourceWritable(): boolean {
    const state = this.host.getMediaSourceReadyState();
    return state === 'open' || state === 'ended';
  }

  private clearQuotaRetryTimer(): void {
    if (this.quotaRetryTimer !== null) {
      clearTimeout(this.quotaRetryTimer);
      this.quotaRetryTimer = null;
    }
  }

  private scheduleQuotaRetry(delayMs: number): void {
    const retryGen = this.generation;
    this.clearQuotaRetryTimer();
    this.quotaRetryTimer = setTimeout(() => {
      this.quotaRetryTimer = null;
      if (this.host.isDestroyed() || this.generation !== retryGen) return;
      this.drain();
    }, delayMs);
  }

  private handleQuotaExceeded(): void {
    this.quotaRetries += 1;
    if (this.quotaRetries > this.maxQuotaRetries) {
      this.host.onFatalError('SourceBuffer quota exceeded');
      return;
    }
    this.host.budget.shrinkOnQuotaExceeded();
    const nowSec = this.host.getCurrentTime();
    if (this.evictBehind(nowSec, 1)) {
      return; // Wait for updateend from remove().
    }
    // On iOS ManagedMediaSource, video and audio share a single memory pool:
    // if the failing track has nothing behind to evict, trim sibling tracks too.
    if (this.host.evictSiblingTracksBehind(this, nowSec, 1)) {
      this.scheduleQuotaRetry(this.siblingEvictRetryDelayMs);
      return;
    }
    const forwardEvictCutoff = this.evictForward(nowSec, 6);
    if (forwardEvictCutoff !== null) {
      // Forward eviction deleted [forwardEvictCutoff, rangeEnd]. Drop
      // stale queued appends and abort the active pull immediately so
      // updateend rewinds this track cleanly to forwardEvictCutoff
      // instead of appending future segments across an unbuffered hole.
      this.host.onForwardEvictionStarted(this);
      this.ops = this.ops.filter((op) => op.kind === 'changeType');
      this.pendingRewindSec = forwardEvictCutoff;
      return; // Wait for updateend from remove().
    }
    this.scheduleQuotaRetry(this.quotaRetryDelayMs);
  }

  private handleUpdateEnd = (): void => {
    if (this.host.isDestroyed()) return;
    if (this.pendingRewindSec !== null && !this.sourceBuffer.updating) {
      const rewindSec = this.pendingRewindSec;
      this.pendingRewindSec = null;
      this.host.onForwardEvictionRewind(this, rewindSec);
    }
    this.drain();
    // Wake per-track backpressure as soon as ops drain below threshold so
    // paused pre-buffering never stalls waiting for timeupdate events.
    if (
      this.host.isStreamingAllowed() &&
      !this.pausedForForwardBuffer &&
      this.ops.length < 4 &&
      this.getBufferedAheadSec() < this.host.budget.bufferAheadSec
    ) {
      this.wakeBackpressure();
    }
    this.host.onAfterUpdateEnd(this);
  };

  private handleError = (): void => {
    this.host.onFatalError(`SourceBuffer error on ${this.kind} track`);
  };
}
