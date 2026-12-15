import type {
  NativeStreamManifestDTO,
  NativeStreamTrackDTO,
} from '../../../../shared/nativeSdk.ts';
import {
  MSE_DEFAULT_RAPID_SEEK_DEBOUNCE_MS,
  MSE_RAPID_SEEK_BURST_WINDOW_MS,
} from './mseFsm.ts';

export const MAX_GAP_JUMP_SEC = 1.5;
export const GAP_JUMP_NUDGE_SEC = 0.01;
export const GAP_JUMP_COOLDOWN_MS = 500;
export const RAPID_SEEK_BURST_WINDOW_MS = MSE_RAPID_SEEK_BURST_WINDOW_MS;
export const DEFAULT_RAPID_SEEK_DEBOUNCE_MS = MSE_DEFAULT_RAPID_SEEK_DEBOUNCE_MS;

export interface InitialPullPosition {
  readonly segIdx: number;
  readonly pendingSeekMs: number | null;
  readonly knownTotalSegs: number;
}

export interface TimeRangeSpan {
  readonly start: number;
  readonly end: number;
}

export interface GapJumpOptions {
  readonly maxGapSec?: number;
  readonly nudgeSec?: number;
}

/**
 * Returns the specific contiguous buffered range covering `targetSec` (or
 * beginning within `leadToleranceSec` ahead of `targetSec`), or null when
 * `targetSec` does not fall inside any range. Never returns an unrelated
 * distant buffer island.
 */
export function findContiguousBufferedRange(
  buffered: TimeRanges,
  targetSec: number,
  leadToleranceSec = 0,
): TimeRangeSpan | null {
  for (let i = 0; i < buffered.length; i += 1) {
    const start = buffered.start(i);
    const end = buffered.end(i);
    if (targetSec >= start - leadToleranceSec && targetSec <= end) {
      return { start, end };
    }
  }
  return null;
}

/**
 * Returns the end timestamp (in seconds) of the contiguous buffered range
 * covering `targetSec`, or null when `targetSec` is unbuffered.
 */
export function findContiguousBufferedEndSec(
  buffered: TimeRanges,
  targetSec: number,
  leadToleranceSec = 0,
): number | null {
  const span = findContiguousBufferedRange(buffered, targetSec, leadToleranceSec);
  return span ? span.end : null;
}

/**
 * Returns how many seconds are buffered ahead of `nowSec` in the active
 * buffered range covering (or within 0.5s ahead of) `nowSec`.
 */
export function bufferedAheadSec(buffered: TimeRanges, nowSec: number): number {
  const span = findContiguousBufferedRange(buffered, nowSec, 0.5);
  return span ? Math.max(0, span.end - nowSec) : 0;
}

/**
 * Returns true if `targetSec` falls safely inside a buffered range of `buffered`.
 * Never treats `targetSec < buffered.start(0)` as buffered.
 */
export function isTimeBuffered(buffered: TimeRanges, targetSec: number): boolean {
  for (let i = 0; i < buffered.length; i += 1) {
    const start = buffered.start(i);
    const end = buffered.end(i);
    if (end - start < 0.2) {
      if (targetSec >= start && targetSec < end) {
        return true;
      }
    } else if (targetSec >= start && targetSec <= end - 0.15) {
      return true;
    }
  }
  return false;
}

/**
 * Returns true only when at least one track exists and `targetSec` is buffered
 * across every active track's SourceBuffer.
 */
export function isTimeBufferedAcross(
  buffers: readonly TimeRanges[],
  targetSec: number,
): boolean {
  if (buffers.length === 0) return false;
  for (const br of buffers) {
    if (!isTimeBuffered(br, targetSec)) {
      return false;
    }
  }
  return true;
}

/**
 * Identifies buffered islands completely outside `[centerSec - behindSec, centerSec + aheadSec]`
 * (with a 0.5s margin) so long-video seeks do not accumulate disjoint SourceBuffer fragments.
 */
export function computeDisjointRangesToEvict(
  buffered: TimeRanges,
  centerSec: number,
  behindSec: number,
  aheadSec: number,
): TimeRangeSpan[] {
  const keepStart = Math.max(0, centerSec - behindSec);
  const keepEnd = centerSec + aheadSec;
  const out: TimeRangeSpan[] = [];
  for (let i = 0; i < buffered.length; i += 1) {
    const rs = buffered.start(i);
    const re = buffered.end(i);
    if (re < keepStart - 0.5 || rs > keepEnd + 0.5) {
      out.push({ start: rs, end: re });
    }
  }
  return out;
}

/**
 * Computes the segment pull rewind position after a QuotaExceededError forward
 * eviction, clamped to the active buffered range covering `nowSec`.
 */
export function computeRewindTargetSec(
  buffered: TimeRanges,
  nowSec: number,
  rewindSec: number,
): number {
  let bufferedEnd: number | null = null;
  for (let i = 0; i < buffered.length; i += 1) {
    if (buffered.start(i) <= nowSec + 0.5 && buffered.end(i) >= nowSec) {
      bufferedEnd = buffered.end(i);
      break;
    }
  }
  return bufferedEnd !== null
    ? Math.max(nowSec, Math.min(rewindSec, bufferedEnd))
    : nowSec;
}

interface TrackRangeInspection {
  readonly inRange: boolean;
  readonly start: number;
  readonly end: number;
}

function inspectTrackBufferAt(
  buffered: TimeRanges,
  nowSec: number,
  maxGapSec: number,
): TrackRangeInspection | null {
  for (let i = 0; i < buffered.length; i += 1) {
    const s = buffered.start(i);
    const e = buffered.end(i);
    if (nowSec >= s && nowSec < e - 0.02) {
      return { inRange: true, start: s, end: e };
    }
    if (nowSec >= s && nowSec <= e) {
      // Sitting right at the end of range i; check for a subsequent range within maxGapSec.
      if (i + 1 < buffered.length) {
        const ns = buffered.start(i + 1);
        const ne = buffered.end(i + 1);
        if (ns > nowSec && ns - nowSec <= maxGapSec) {
          return { inRange: false, start: ns, end: ne };
        }
      }
      return { inRange: true, start: s, end: e };
    }
    if (s > nowSec) {
      if (s - nowSec <= maxGapSec) {
        return { inRange: false, start: s, end: e };
      }
      return null;
    }
  }
  return null;
}

/**
 * Inspects buffered ranges across all active tracks and computes a safe target
 * timestamp across small gaps (<= maxGapSec) such as non-zero MKV initial PTS
 * or minor IDR seams. Returns null when no gap jump is needed or safe.
 */
export function findBufferGapTarget(
  buffers: readonly TimeRanges[],
  nowSec: number,
  opts?: GapJumpOptions,
): number | null {
  if (buffers.length === 0) return null;
  const maxGapSec = opts?.maxGapSec ?? MAX_GAP_JUMP_SEC;
  const nudgeSec = opts?.nudgeSec ?? GAP_JUMP_NUDGE_SEC;

  let anyGap = false;
  let candidateStart = nowSec;

  for (const br of buffers) {
    const info = inspectTrackBufferAt(br, nowSec, maxGapSec);
    if (!info) {
      // Track has no data covering or within maxGapSec ahead; wait for appends.
      return null;
    }
    if (!info.inRange) {
      anyGap = true;
      if (info.start > candidateStart) {
        candidateStart = info.start;
      }
    }
  }

  if (!anyGap || candidateStart <= nowSec) {
    return null;
  }
  if (candidateStart - nowSec > maxGapSec) {
    return null;
  }

  // Confirm candidateStart falls within a buffered range on EVERY track.
  let minEnd = Number.POSITIVE_INFINITY;
  for (const br of buffers) {
    let coveredEnd: number | null = null;
    for (let i = 0; i < br.length; i += 1) {
      const rs = br.start(i);
      const re = br.end(i);
      if (rs <= candidateStart + 0.001 && re > candidateStart) {
        coveredEnd = re;
        break;
      }
    }
    if (coveredEnd === null) {
      return null;
    }
    if (coveredEnd < minEnd) {
      minEnd = coveredEnd;
    }
  }

  const span = minEnd - candidateStart;
  if (span <= 0) return null;
  const target =
    span > 0.02
      ? candidateStart + nudgeSec
      : candidateStart + span * 0.5;
  return target > nowSec ? target : null;
}

export type PullPositionManifest = Pick<
  NativeStreamManifestDTO,
  'grid_duration_ms' | 'duration_ms'
> & {
  readonly segment_count?: number;
};

/**
 * Computes the starting segment index, optional time-based seek timestamp,
 * and known segment count for a track pull beginning at logical `fromMs`.
 *
 * When `track.seek_url_template` is present, any non-zero `fromMs` delegates
 * authoritative lookup (including variable GOPs and short-tail grids) to the
 * server's time-based route instead of assuming a browser-side ceiling.
 */
export function computeInitialPullPosition(
  manifest: PullPositionManifest,
  track: NativeStreamTrackDTO,
  fromMs: number,
  knownSegmentCount?: number | null,
): InitialPullPosition {
  const gridMs = manifest.grid_duration_ms > 0 ? manifest.grid_duration_ms : 4000;
  const durationMs = manifest.duration_ms > 0 ? manifest.duration_ms : 0;
  const authoritativeSegCount =
    typeof knownSegmentCount === 'number' &&
    Number.isInteger(knownSegmentCount) &&
    knownSegmentCount > 0
      ? knownSegmentCount
      : typeof manifest.segment_count === 'number' &&
          Number.isInteger(manifest.segment_count) &&
          manifest.segment_count > 0
        ? manifest.segment_count
        : null;
  const defaultTotalSegs =
    durationMs > 0 ? Math.max(1, Math.ceil(durationMs / gridMs)) : Number.POSITIVE_INFINITY;
  const hasTimeSeek = Boolean(track.seek_url_template);
  const knownTotalSegs =
    authoritativeSegCount !== null
      ? authoritativeSegCount
      : hasTimeSeek
        ? Number.POSITIVE_INFINITY
        : defaultTotalSegs;
  let segIdx = Math.max(0, Math.floor(fromMs / gridMs));
  if (!hasTimeSeek && Number.isFinite(knownTotalSegs) && segIdx >= knownTotalSegs) {
    segIdx = knownTotalSegs - 1;
  }
  const pendingSeekMs = fromMs > 0 && hasTimeSeek ? Math.floor(fromMs) : null;
  return { segIdx, pendingSeekMs, knownTotalSegs };
}

/**
 * Resolves either the variable-GOP `at.m4s?from_ms=` seek URL or the immutable
 * grid-indexed `{index}.m4s` segment URL for a track.
 */
export function buildSegmentUrl(
  track: NativeStreamTrackDTO,
  segIdx: number,
  seekFromMs: number | null,
  resolveUrl: (rawPath: string) => string,
): string {
  if (seekFromMs !== null && seekFromMs > 0 && track.seek_url_template) {
    return resolveUrl(
      track.seek_url_template.replace('{ms}', String(Math.max(0, Math.floor(seekFromMs)))),
    );
  }
  return resolveUrl(
    track.segment_url_template.replace('{index}', String(Math.max(0, Math.floor(segIdx)))),
  );
}

export interface SeekCoordinatorOptions {
  readonly rapidSeekDebounceMs?: number;
  readonly nowMs?: () => number;
}

export type SeekHandlingOutcome =
  | 'ignored_initial'
  | 'ignored_gap_jump'
  | 'buffered'
  | 'debounced'
  | 'committed';

export interface SeekHandlingCallbacks {
  readonly isBuffered: (targetSec: number) => boolean;
  readonly onAbortInFlight: () => void;
  readonly onCommitSeek: (targetSec: number, seekEpoch: number) => void;
  /**
   * Invoked when a seek (or the landing target of a debounced rapid seek burst)
   * falls inside an already-buffered range so the caller can verify active
   * forward supply on every track without re-downloading buffered data.
   */
  readonly onBufferedSeek?: (targetSec: number, hadPendingAbort: boolean) => void;
}

/**
 * Coordinates monotonic seek epochs, startup initial-seek deduplication,
 * rapid-seek coalescing/debounce, and PTS/IDR buffer-gap jump cooldowns.
 */
export class SeekCoordinator {
  private readonly rapidSeekDebounceMs: number;
  private readonly nowMs: () => number;

  private destroyed = false;
  private seekEpoch = 0;
  private pendingInitialSeekSec: number | null = null;
  private lastGapJumpTarget: number | null = null;
  private lastGapJumpAtMs = -Infinity;
  private stallPendingGapCheck = false;
  private lastUnbufferedSeekAtMs = -Infinity;
  private seekDebounceTimer: ReturnType<typeof setTimeout> | null = null;
  private pendingDebouncedSeekSec: number | null = null;

  constructor(opts: SeekCoordinatorOptions = {}) {
    this.rapidSeekDebounceMs = Math.max(
      0,
      opts.rapidSeekDebounceMs ?? DEFAULT_RAPID_SEEK_DEBOUNCE_MS,
    );
    this.nowMs = opts.nowMs ?? (() => performance.now());
  }

  getSeekEpoch(): number {
    return this.seekEpoch;
  }

  setPendingInitialSeek(sec: number | null): void {
    this.pendingInitialSeekSec = sec;
  }

  markStallPendingGapCheck(pending: boolean): void {
    this.stallPendingGapCheck = pending;
  }

  isStallPendingGapCheck(): boolean {
    return this.stallPendingGapCheck;
  }

  onPlaying(currentTime: number): void {
    this.pendingInitialSeekSec = null;
    this.stallPendingGapCheck = false;
    if (
      this.lastGapJumpTarget !== null &&
      Math.abs(currentTime - this.lastGapJumpTarget) > 0.25
    ) {
      this.lastGapJumpTarget = null;
    }
  }

  /**
   * Attempts a cooldown- and deduplication-guarded gap jump across active track
   * buffers. Returns true when `applyCurrentTime` succeeded.
   */
  tryJumpBufferGap(
    buffers: readonly TimeRanges[],
    currentTime: number,
    applyCurrentTime: (targetSec: number) => void,
  ): boolean {
    if (this.destroyed || buffers.length === 0) return false;
    const now = this.nowMs();
    if (now - this.lastGapJumpAtMs < GAP_JUMP_COOLDOWN_MS) {
      return false;
    }
    const target = findBufferGapTarget(buffers, currentTime);
    if (target === null) {
      return false;
    }
    if (this.lastGapJumpTarget !== null && Math.abs(target - this.lastGapJumpTarget) < 0.02) {
      return false;
    }
    this.lastGapJumpTarget = target;
    this.lastGapJumpAtMs = now;
    this.stallPendingGapCheck = false;
    try {
      applyCurrentTime(target);
      return true;
    } catch {
      return false;
    }
  }

  /**
   * Returns `'ignored_initial'` or `'ignored_gap_jump'` when a `<video>`
   * `seeking` event is a self-triggered startup seek or PTS gap jump nudge;
   * otherwise clears pending startup/gap markers and returns `null`.
   */
  shouldIgnoreSeeking(targetSec: number): 'ignored_initial' | 'ignored_gap_jump' | null {
    if (
      this.pendingInitialSeekSec !== null &&
      Math.abs(targetSec - this.pendingInitialSeekSec) < 0.5
    ) {
      this.pendingInitialSeekSec = null;
      return 'ignored_initial';
    }
    this.pendingInitialSeekSec = null;

    if (
      this.lastGapJumpTarget !== null &&
      Math.abs(targetSec - this.lastGapJumpTarget) < 0.05 &&
      this.nowMs() - this.lastGapJumpAtMs < GAP_JUMP_COOLDOWN_MS
    ) {
      return 'ignored_gap_jump';
    }
    this.lastGapJumpTarget = null;
    this.stallPendingGapCheck = false;
    return null;
  }

  /**
   * Handles a `<video>` `seeking` event: suppresses duplicate startup seeks and
   * self-triggered gap jumps, skips buffered seeks, coalesces rapid unbuffered
   * seek bursts via `rapidSeekDebounceMs`, and commits isolated unbuffered seeks
   * immediately.
   */
  handleSeeking(
    targetSec: number,
    callbacks: SeekHandlingCallbacks,
  ): SeekHandlingOutcome {
    if (this.destroyed) return 'buffered';

    const ignored = this.shouldIgnoreSeeking(targetSec);
    if (ignored) {
      return ignored;
    }

    if (callbacks.isBuffered(targetSec)) {
      const hadPendingAbort = this.seekDebounceTimer !== null;
      this.clearDebounceTimer();
      if (hadPendingAbort) {
        this.seekEpoch += 1;
      }
      callbacks.onBufferedSeek?.(targetSec, hadPendingAbort);
      return 'buffered';
    }

    const now = this.nowMs();
    const isRapidBurst =
      this.rapidSeekDebounceMs > 0 &&
      (this.seekDebounceTimer !== null ||
        now - this.lastUnbufferedSeekAtMs < RAPID_SEEK_BURST_WINDOW_MS);
    this.lastUnbufferedSeekAtMs = now;

    if (isRapidBurst) {
      // Abort in-flight requests immediately so rapid keyboard/skip taps do not
      // pile up redundant server transcode/remux starts, then coalesce onto the final target.
      this.seekEpoch += 1;
      this.pendingDebouncedSeekSec = targetSec;
      callbacks.onAbortInFlight();
      if (this.seekDebounceTimer !== null) {
        clearTimeout(this.seekDebounceTimer);
      }
      this.seekDebounceTimer = setTimeout(() => {
        this.seekDebounceTimer = null;
        const finalTarget = this.pendingDebouncedSeekSec;
        this.pendingDebouncedSeekSec = null;
        if (this.destroyed || finalTarget === null) return;
        if (callbacks.isBuffered(finalTarget)) {
          callbacks.onBufferedSeek?.(finalTarget, true);
          return;
        }
        this.seekEpoch += 1;
        this.stallPendingGapCheck = true;
        callbacks.onCommitSeek(finalTarget, this.seekEpoch);
      }, this.rapidSeekDebounceMs);
      return 'debounced';
    }

    this.seekEpoch += 1;
    this.stallPendingGapCheck = true;
    callbacks.onCommitSeek(targetSec, this.seekEpoch);
    return 'committed';
  }

  destroy(): void {
    this.destroyed = true;
    this.pendingInitialSeekSec = null;
    this.lastGapJumpTarget = null;
    this.stallPendingGapCheck = false;
    this.clearDebounceTimer();
  }

  private clearDebounceTimer(): void {
    this.pendingDebouncedSeekSec = null;
    if (this.seekDebounceTimer !== null) {
      clearTimeout(this.seekDebounceTimer);
      this.seekDebounceTimer = null;
    }
  }
}
