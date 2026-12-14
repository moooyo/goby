/**
 * Lightweight imperative clock for playback position updates.
 *
 * Keeps 4Hz `<video onTimeUpdate>` ticks out of `PlayerPage` React state so
 * steady-state playback does not reconcile the entire player UI tree.
 * Components and hooks subscribe selectively and only trigger React state
 * updates when their derived value actually changes (or while visible).
 */
export class PlaybackClock {
  private positionMs = 0;
  private readonly listeners = new Set<(positionMs: number) => void>();

  getPositionMs(): number {
    return this.positionMs;
  }

  emit(nextMs: number): void {
    const safe = Number.isFinite(nextMs) ? Math.max(0, Math.round(nextMs)) : 0;
    if (safe === this.positionMs) return;
    this.positionMs = safe;
    for (const listener of this.listeners) {
      listener(safe);
    }
  }

  reset(nextMs = 0): void {
    const safe = Number.isFinite(nextMs) ? Math.max(0, Math.round(nextMs)) : 0;
    this.positionMs = safe;
    for (const listener of this.listeners) {
      listener(safe);
    }
  }

  subscribe(listener: (positionMs: number) => void): () => void {
    this.listeners.add(listener);
    return () => {
      this.listeners.delete(listener);
    };
  }
}
