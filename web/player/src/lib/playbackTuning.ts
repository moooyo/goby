import type { HlsConfig } from 'hls.js';

/**
 * Builds the hls.js configuration tuned for Goby's Step 4 stateful Rust CMAF
 * engine (0.4ms warm init.mp4, 250ms first moof+mdat chunk, 4s deterministic
 * grid, and 24s backend lookahead).
 */
export function buildLowLatencyHlsConfig(startSec: number): Partial<HlsConfig> {
  return {
    autoStartLoad: true,
    // Parse progressive chunked CMAF moof+mdat fragments over Fetch streaming
    // as soon as the first 250ms chunk arrives instead of waiting for a full 4s segment.
    progressive: true,
    // Fetch the initial media segment concurrently with init.mp4.
    startFragPrefetch: true,
    // Align client forward buffer with Goby's 24s lookahead to avoid wasted transcode work.
    maxBufferLength: 20,
    maxMaxBufferLength: 32,
    backBufferLength: 45,
    startPosition: startSec > 0 ? startSec : -1,
  };
}

/**
 * Pure state machine for timeline scrubbing:
 * - While a pointer drag is active, move() updates only the visual preview target
 *   (slider thumb + timestamp + BIF thumbnail) without triggering intermediate seeks.
 * - Releasing the pointer commits exactly one clean seek to the final target,
 *   hitting Goby's 0ms isolated-seek fast path.
 * - Non-pointer changes (keyboard arrows, assistive tech, automated fill) commit
 *   immediately for full accessibility parity.
 */
export class ScrubCommitTracker {
  private pointerActive = false;
  private pendingMs: number | null = null;

  beginPointerDrag(currentMs: number): void {
    this.pointerActive = true;
    this.pendingMs = Math.max(0, currentMs);
  }

  /**
   * Handles a slider value change. Returns the target ms to commit immediately
   * for non-pointer interactions, or null when deferring until pointer release.
   */
  handleChange(nextMs: number): number | null {
    const safeMs = Math.max(0, nextMs);
    if (this.pointerActive) {
      this.pendingMs = safeMs;
      return null;
    }
    return safeMs;
  }

  /**
   * Ends an active pointer drag and returns the single target ms to seek to,
   * or null if no drag was active.
   */
  commitPointerDrag(): number | null {
    if (!this.pointerActive) {
      return null;
    }
    this.pointerActive = false;
    const target = this.pendingMs;
    this.pendingMs = null;
    return target;
  }

  isDragging(): boolean {
    return this.pointerActive;
  }

  reset(): void {
    this.pointerActive = false;
    this.pendingMs = null;
  }
}
