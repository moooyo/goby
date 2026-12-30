import {
  bufferedAheadSec,
  computeDisjointRangesToEvict,
  computeRewindTargetSec,
} from './seekCoordinator.ts';

export interface AppendTimeRange {
  readonly startSec?: number;
  readonly endSec?: number;
}

export type SourceBufferOp =
  | { kind: 'abort' }
  | { kind: 'remove'; start: number; end: number }
  | { kind: 'changeType'; mimeType: string }
  | { kind: 'append'; data: Uint8Array; isInit?: boolean; startSec?: number; endSec?: number };

export const MAX_QUOTA_RETRIES = 6;
export const QUOTA_RETRY_DELAY_MS = 250;
export const SIBLING_EVICT_RETRY_DELAY_MS = 50;
export const MAX_PENDING_QUEUE_OPS = 6;
export const RESUME_PENDING_QUEUE_OPS = 4;
export const MAX_PENDING_QUEUE_BYTES = 32 * 1024 * 1024;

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
  evictSiblingTracksForward?(
    exclude: SourceBufferQueue,
    nowSec: number,
    keepAheadSec: number,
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
  /** Optional signed S->M timestampOffset in seconds for windowed timelines. */
  readonly timestampOffsetSec?: number;
  /** Optional SourceBuffer.appendWindowEnd in element seconds (restored after abort/changeType). */
  readonly appendWindowEndSec?: number | null;
  /** Optional cap on pending append bytes (defaults to 32 MiB; always admits one legal fragment). */
  readonly maxPendingBytes?: number;
}

export interface ResetForRestartOptions {
  readonly nextMimeType: string;
  readonly trackChanged: boolean;
  readonly removeForwardFromSec: number | null;
  readonly removeForwardEndSec: number;
  readonly evictDisjointAroundSec: number | null;
  readonly nextTimestampOffsetSec?: number;
  readonly appendWindowEndSec?: number | null;
}

/**
 * Serializes all mutating `SourceBuffer` operations (`abort`, `changeType`,
 * `remove`, `appendBuffer`) for a single track, manages behind/forward/disjoint
 * eviction and `QuotaExceededError` shrink/retry recovery, restores timeline
 * constraints (`timestampOffset`, `appendWindowEnd`) after `abort`/`changeType`,
 * and exposes promise-based forward-buffer & byte/op queue-depth backpressure.
 */
export class SourceBufferQueue {
  readonly kind: 'video' | 'audio';
  readonly sourceBuffer: SourceBuffer;

  private readonly host: SourceBufferQueueHost;
  private readonly maxQuotaRetries: number;
  private readonly quotaRetryDelayMs: number;
  private readonly siblingEvictRetryDelayMs: number;
  private readonly maxPendingBytes: number;

  private mimeType: string;
  private appliedMimeType: string;
  private timestampOffsetSec: number;
  private appendWindowEndSec: number | null;
  private ops: SourceBufferOp[] = [];
  private inFlightAppend: AppendTimeRange | null = null;
  private pendingBytes = 0;
  private generation = 0;
  private pendingRewindSec: number | null = null;
  private quotaRetries = 0;
  private quotaRetryTimer: ReturnType<typeof setTimeout> | null = null;
  private pausedForForwardBuffer = false;
  private backpressureWake: Array<() => void> = [];
  private queueHeadroomWake: Array<() => void> = [];

  constructor(opts: SourceBufferQueueOptions) {
    this.kind = opts.kind;
    this.mimeType = opts.mimeType;
    this.appliedMimeType = opts.mimeType;
    this.timestampOffsetSec =
      typeof opts.timestampOffsetSec === 'number' && Number.isFinite(opts.timestampOffsetSec)
        ? opts.timestampOffsetSec
        : 0;
    this.appendWindowEndSec =
      typeof opts.appendWindowEndSec === 'number' &&
      Number.isFinite(opts.appendWindowEndSec) &&
      opts.appendWindowEndSec > 0
        ? opts.appendWindowEndSec
        : null;
    this.sourceBuffer = opts.sourceBuffer;
    this.host = opts.host;
    this.maxQuotaRetries = opts.maxQuotaRetries ?? MAX_QUOTA_RETRIES;
    this.quotaRetryDelayMs = opts.quotaRetryDelayMs ?? QUOTA_RETRY_DELAY_MS;
    this.siblingEvictRetryDelayMs =
      opts.siblingEvictRetryDelayMs ?? SIBLING_EVICT_RETRY_DELAY_MS;
    this.maxPendingBytes = Math.max(1, opts.maxPendingBytes ?? MAX_PENDING_QUEUE_BYTES);

    this.sourceBuffer.mode = 'segments';
    this.applyTimelineConstraints();
    this.sourceBuffer.addEventListener('updateend', this.handleUpdateEnd);
    this.sourceBuffer.addEventListener('error', this.handleError);
  }

  getMimeType(): string {
    return this.mimeType;
  }

  hasPendingInitOrChangeType(): boolean {
    if (this.mimeType !== this.appliedMimeType) {
      return true;
    }
    return this.ops.some(
      (op) => op.kind === 'changeType' || (op.kind === 'append' && Boolean(op.isInit)),
    );
  }

  getPendingOpCount(): number {
    return this.ops.length;
  }

  getPendingBytes(): number {
    return this.pendingBytes;
  }

  isIdle(): boolean {
    return this.ops.length === 0 && !this.sourceBuffer.updating;
  }

  hasPending(): boolean {
    return (
      this.inFlightAppend !== null ||
      this.ops.some((op) => op.kind === 'append' && !op.isInit)
    );
  }

  /**
   * Returns the highest end timestamp (in element seconds) among currently
   * in-flight and queued media append operations, or null when none carry one.
   */
  getPendingEndSec(): number | null {
    let maxEnd: number | null = null;
    if (
      this.inFlightAppend?.endSec !== undefined &&
      Number.isFinite(this.inFlightAppend.endSec)
    ) {
      maxEnd = this.inFlightAppend.endSec;
    }
    for (const op of this.ops) {
      if (op.kind === 'append' && !op.isInit && op.endSec !== undefined && Number.isFinite(op.endSec)) {
        maxEnd = maxEnd === null ? op.endSec : Math.max(maxEnd, op.endSec);
      }
    }
    return maxEnd;
  }

  /**
   * Extends a contiguous `SourceBuffer.buffered` end timestamp across any
   * pending in-flight or queued append ops that attach contiguously to it,
   * ignoring appends destined for disjoint buffer islands.
   */
  getContiguousPendingEndSec(spanEndSec: number): number {
    let cursor = spanEndSec;
    const consider = (range: AppendTimeRange | null | undefined): void => {
      if (!range || range.endSec === undefined || !Number.isFinite(range.endSec)) return;
      if (range.endSec <= cursor) return;
      if (
        range.startSec !== undefined &&
        Number.isFinite(range.startSec) &&
        range.startSec > cursor + 1.0
      ) {
        return;
      }
      cursor = range.endSec;
    };
    consider(this.inFlightAppend);
    for (const op of this.ops) {
      if (op.kind === 'append' && !op.isInit) {
        consider(op);
      }
    }
    return cursor;
  }

  canChangeType(nextMimeType: string): boolean {
    return (
      (nextMimeType === this.appliedMimeType && nextMimeType === this.mimeType) ||
      typeof this.sourceBuffer.changeType === 'function'
    );
  }

  getBufferedAheadSec(): number {
    return bufferedAheadSec(this.sourceBuffer.buffered, this.host.getCurrentTime());
  }

  enqueueAppend(data: Uint8Array, isInit = false, range?: AppendTimeRange): void {
    this.ops.push({
      kind: 'append',
      data,
      isInit,
      ...(range?.startSec !== undefined ? { startSec: range.startSec } : {}),
      ...(range?.endSec !== undefined ? { endSec: range.endSec } : {}),
    });
    this.pendingBytes += data.byteLength;
    this.drain();
  }

  /**
   * Resets the operation queue for a track restart (seek, quality switch, or
   * audio track hot-switch), queuing optional `abort`, disjoint island eviction,
   * forward replacement removal, and `changeType` operations in strict order.
   * Preserves any unapplied `changeType` until `SourceBuffer.changeType()` runs.
   */
  resetForRestart(opts: ResetForRestartOptions): void {
    this.generation += 1;
    this.pendingRewindSec = null;
    this.clearQuotaRetryTimer();
    this.quotaRetries = 0;
    this.ops.length = 0;
    this.inFlightAppend = null;
    this.pendingBytes = 0;
    this.mimeType = opts.nextMimeType;
    if (
      opts.nextTimestampOffsetSec !== undefined &&
      Number.isFinite(opts.nextTimestampOffsetSec)
    ) {
      this.timestampOffsetSec = opts.nextTimestampOffsetSec;
    }
    if (opts.appendWindowEndSec !== undefined) {
      this.appendWindowEndSec =
        opts.appendWindowEndSec !== null &&
        Number.isFinite(opts.appendWindowEndSec) &&
        opts.appendWindowEndSec > 0
          ? opts.appendWindowEndSec
          : null;
    }
    const needsChangeType = opts.nextMimeType !== this.appliedMimeType;
    this.pausedForForwardBuffer = false;
    this.wakeBackpressure();
    this.wakeQueueHeadroom();

    if (this.host.getMediaSourceReadyState() === 'open') {
      if (!this.sourceBuffer.updating) {
        try {
          this.sourceBuffer.abort();
        } catch {
          // Safe to ignore when SourceBuffer has no active append.
        }
        this.applyTimelineConstraints();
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

    if (needsChangeType) {
      this.ops.push({ kind: 'changeType', mimeType: opts.nextMimeType });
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
    this.inFlightAppend = null;
    this.pendingBytes = 0;
    if (
      this.mimeType !== this.appliedMimeType &&
      !this.ops.some((op) => op.kind === 'changeType')
    ) {
      this.ops.push({ kind: 'changeType', mimeType: this.mimeType });
    }
    this.pausedForForwardBuffer = false;
    this.wakeBackpressure();
    this.wakeQueueHeadroom();

    if (
      this.host.getMediaSourceReadyState() === 'open' &&
      !this.sourceBuffer.updating
    ) {
      try {
        this.sourceBuffer.abort();
      } catch {
        // Safe to ignore when SourceBuffer has no active segment parser state.
      }
      this.applyTimelineConstraints();
    }

    const nowSec = Math.max(0, this.host.getCurrentTime());
    return computeRewindTargetSec(this.sourceBuffer.buffered, nowSec, rewindSec);
  }

  onTimeUpdate(nowSec: number): void {
    this.evictBehind(nowSec);
    if (
      this.host.isStreamingAllowed() &&
      this.hasQueueHeadroom(RESUME_PENDING_QUEUE_OPS, this.maxPendingBytes / 2) &&
      this.getBufferedAheadSec() < this.host.budget.resumeBufferAheadSec
    ) {
      this.pausedForForwardBuffer = false;
      this.wakeBackpressure();
    }
  }

  /**
   * Waits during response body consumption when pending queue ops or pending
   * bytes reach their bound. Always allows at least one complete legal fragment
   * when the queue is empty so streaming never deadlocks even while paused.
   */
  async waitForQueueHeadroom(isStale: () => boolean, signal: AbortSignal): Promise<void> {
    while (!this.host.isDestroyed() && !isStale() && !signal.aborted) {
      if (this.hasQueueHeadroom(MAX_PENDING_QUEUE_OPS, this.maxPendingBytes)) {
        return;
      }
      await new Promise<void>((resolve) => {
        const wake = () => {
          signal.removeEventListener('abort', onAbort);
          resolve();
        };
        const onAbort = () => {
          const idx = this.queueHeadroomWake.indexOf(wake);
          if (idx !== -1) {
            this.queueHeadroomWake.splice(idx, 1);
          }
          resolve();
        };
        signal.addEventListener('abort', onAbort, { once: true });
        this.queueHeadroomWake.push(wake);
      });
    }
  }

  /**
   * Waits until ManagedMediaSource streaming is allowed, the pending op/byte
   * queue has headroom, and forward buffer hysteresis allows pulling the next segment.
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
        this.hasQueueHeadroom(MAX_PENDING_QUEUE_OPS, this.maxPendingBytes) &&
        !this.pausedForForwardBuffer
      ) {
        return;
      }
      await new Promise<void>((resolve) => {
        const wake = () => {
          signal.removeEventListener('abort', onAbort);
          resolve();
        };
        const onAbort = () => {
          const idx = this.backpressureWake.indexOf(wake);
          if (idx !== -1) {
            this.backpressureWake.splice(idx, 1);
          }
          resolve();
        };
        signal.addEventListener('abort', onAbort, { once: true });
        this.backpressureWake.push(wake);
      });
    }
  }

  wakeBackpressure(): void {
    if (this.backpressureWake.length === 0) return;
    const callbacks = this.backpressureWake.splice(0, this.backpressureWake.length);
    for (const cb of callbacks) cb();
  }

  private wakeQueueHeadroom(): void {
    if (this.queueHeadroomWake.length === 0) return;
    const callbacks = this.queueHeadroomWake.splice(0, this.queueHeadroomWake.length);
    for (const cb of callbacks) cb();
  }

  private hasQueueHeadroom(maxOps: number, maxBytes: number): boolean {
    if (this.ops.length === 0) return true;
    return this.ops.length < maxOps && this.pendingBytes < maxBytes;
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
          this.applyTimelineConstraints();
        }
        continue;
      }

      if (next.kind === 'changeType') {
        this.ops.shift();
        try {
          this.sourceBuffer.changeType?.(next.mimeType);
          this.appliedMimeType = next.mimeType;
          this.applyTimelineConstraints();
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
        this.applyTimelineConstraints({ allowReopen: true });
        const ab = toAppendArrayBuffer(next.data);
        this.sourceBuffer.appendBuffer(ab);
        this.quotaRetries = 0;
        this.ops.shift();
        this.inFlightAppend = next.isInit
          ? null
          : { startSec: next.startSec, endSec: next.endSec };
        this.pendingBytes = Math.max(0, this.pendingBytes - next.data.byteLength);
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
    this.inFlightAppend = null;
    this.pendingBytes = 0;
    this.wakeBackpressure();
    this.wakeQueueHeadroom();
    this.sourceBuffer.removeEventListener('updateend', this.handleUpdateEnd);
    this.sourceBuffer.removeEventListener('error', this.handleError);
  }

  private applyTimelineConstraints(opts?: { allowReopen?: boolean }): void {
    if (this.host.isDestroyed() || this.sourceBuffer.updating) return;
    const state = this.host.getMediaSourceReadyState();
    if (state !== 'open' && !(opts?.allowReopen && state === 'ended')) {
      return;
    }

    const targetOffset = Number.isFinite(this.timestampOffsetSec)
      ? this.timestampOffsetSec
      : 0;
    const currentOffset = this.sourceBuffer.timestampOffset;
    if (
      (typeof currentOffset === 'number' && currentOffset !== targetOffset) ||
      (typeof currentOffset !== 'number' && targetOffset !== 0)
    ) {
      try {
        this.sourceBuffer.timestampOffset = targetOffset;
      } catch {
        // Ignore if SourceBuffer implementation rejects timestampOffset mutation.
      }
    }

    if (
      this.appendWindowEndSec !== null &&
      Number.isFinite(this.appendWindowEndSec) &&
      this.appendWindowEndSec > 0
    ) {
      const currentEnd = this.sourceBuffer.appendWindowEnd;
      if (currentEnd !== this.appendWindowEndSec) {
        try {
          if (
            typeof this.sourceBuffer.appendWindowStart === 'number' &&
            this.sourceBuffer.appendWindowStart >= this.appendWindowEndSec
          ) {
            this.sourceBuffer.appendWindowStart = 0;
          }
          this.sourceBuffer.appendWindowEnd = this.appendWindowEndSec;
        } catch {
          // Ignore if SourceBuffer implementation rejects appendWindowEnd mutation.
        }
      }
    }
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

  /**
   * Performs forward eviction beyond `nowSec + keepAheadSec` and coordinates
   * pump abort + updateend rewind so neither this track nor a sibling track
   * leaves an unbuffered hole under QuotaExceededError pressure.
   */
  evictForwardAndRewind(nowSec: number, keepAheadSec = 6): boolean {
    const forwardEvictCutoff = this.evictForward(nowSec, keepAheadSec);
    if (forwardEvictCutoff === null) {
      return false;
    }
    this.host.onForwardEvictionStarted(this);
    this.ops = this.ops.filter((op) => op.kind === 'changeType');
    this.inFlightAppend = null;
    this.pendingBytes = 0;
    this.wakeQueueHeadroom();
    this.pendingRewindSec = forwardEvictCutoff;
    return true;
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
    if (this.evictForwardAndRewind(nowSec, 6)) {
      return; // Wait for updateend from remove().
    }
    if (this.host.evictSiblingTracksForward?.(this, nowSec, 6)) {
      this.scheduleQuotaRetry(this.siblingEvictRetryDelayMs);
      return;
    }
    this.scheduleQuotaRetry(this.quotaRetryDelayMs);
  }

  private handleUpdateEnd = (): void => {
    if (this.host.isDestroyed()) return;
    this.inFlightAppend = null;
    if (this.pendingRewindSec !== null && !this.sourceBuffer.updating) {
      const rewindSec = this.pendingRewindSec;
      this.pendingRewindSec = null;
      this.host.onForwardEvictionRewind(this, rewindSec);
    }
    this.drain();
    if (this.hasQueueHeadroom(RESUME_PENDING_QUEUE_OPS, this.maxPendingBytes / 2)) {
      this.wakeQueueHeadroom();
    }
    // Wake per-track backpressure as soon as ops/bytes drain below threshold so
    // paused pre-buffering never stalls waiting for timeupdate events.
    if (
      this.host.isStreamingAllowed() &&
      !this.pausedForForwardBuffer &&
      this.hasQueueHeadroom(RESUME_PENDING_QUEUE_OPS, this.maxPendingBytes / 2) &&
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
