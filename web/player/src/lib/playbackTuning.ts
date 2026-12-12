/**
 * Pure state machine for timeline scrubbing:
 * - While a pointer drag is active, handleChange() updates only the visual preview
 *   target (slider thumb + timestamp + BIF thumbnail) without triggering intermediate seeks.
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
