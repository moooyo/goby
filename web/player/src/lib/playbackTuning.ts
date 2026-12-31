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

export interface RangeReleaseTarget {
  disabled: boolean;
  blur?: () => void;
}

export interface RangeReleaseWindowLike {
  addEventListener(
    type: string,
    listener: (event: unknown) => void,
    options?: boolean | AddEventListenerOptions,
  ): void;
  removeEventListener(
    type: string,
    listener: (event: unknown) => void,
    options?: boolean | EventListenerOptions,
  ): void;
}

export interface WatchRangePointerReleaseOptions {
  readonly input: RangeReleaseTarget | null;
  readonly pointerId?: number;
  readonly pointerType?: string;
  readonly onRelease: () => void;
  readonly win?: RangeReleaseWindowLike | null;
}

function resetNativeRangeDrag(input: RangeReleaseTarget | null): void {
  if (!input || input.disabled) return;
  // Toggling disabled forces WebKit's native SliderThumbElement::stopDragging()
  // when a release occurred outside the window or was dropped by the OS.
  input.disabled = true;
  input.disabled = false;
}

/**
 * Watches for the end of a native `<input type="range">` pointer interaction
 * without calling `setPointerCapture` on the host element. Calling
 * `setPointerCapture` on a range input redirects release events away from
 * WebKit's shadow-DOM `SliderThumbElement`, leaving the native thumb stuck in
 * drag mode so subsequent cursor movement continues seeking.
 */
export function watchRangePointerRelease({
  input,
  pointerId,
  pointerType,
  onRelease,
  win = typeof window !== 'undefined' ? (window as unknown as RangeReleaseWindowLike) : null,
}: WatchRangePointerReleaseOptions): () => void {
  if (!win) {
    return () => {};
  }

  let active = true;
  const isTouch = pointerType === 'touch';

  const cleanup = () => {
    if (!active) return;
    active = false;
    win.removeEventListener('pointerup', handlePointerEnd, true);
    win.removeEventListener('pointercancel', handlePointerEnd, true);
    if (!isTouch) {
      win.removeEventListener('mouseup', handleMouseUp, true);
      win.removeEventListener('pointermove', handlePointerMove, true);
    }
    win.removeEventListener('blur', handleWindowBlur);
  };

  const finish = (resetNative: boolean) => {
    if (!active) return;
    cleanup();
    if (resetNative) {
      resetNativeRangeDrag(input);
    }
    onRelease();
    input?.blur?.();
  };

  const handlePointerEnd = (raw: unknown) => {
    const event = raw as { readonly pointerId?: number } | null;
    if (
      pointerId !== undefined &&
      event?.pointerId !== undefined &&
      event.pointerId !== pointerId
    ) {
      return;
    }
    finish(false);
  };

  const handleMouseUp = () => {
    finish(false);
  };

  const handlePointerMove = (raw: unknown) => {
    const event = raw as {
      readonly pointerId?: number;
      readonly pointerType?: string;
      readonly buttons?: number;
    } | null;
    if (event?.pointerType === 'touch') return;
    if (
      pointerId !== undefined &&
      event?.pointerId !== undefined &&
      event.pointerId !== pointerId
    ) {
      return;
    }
    if (event?.buttons === 0) {
      finish(true);
    }
  };

  const handleWindowBlur = () => {
    finish(true);
  };

  win.addEventListener('pointerup', handlePointerEnd, true);
  win.addEventListener('pointercancel', handlePointerEnd, true);
  if (!isTouch) {
    win.addEventListener('mouseup', handleMouseUp, true);
    win.addEventListener('pointermove', handlePointerMove, true);
  }
  win.addEventListener('blur', handleWindowBlur);

  return cleanup;
}
