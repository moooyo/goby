// Count bytes as they enter playback, not when ordered appends drain the queue.
// Account for all overlapping media requests over the same wall-clock window.
const BUCKET_MS = 250;
const BUCKETS = 8;

export class DownloadMeter {
  private readonly bytes = new Float64Array(BUCKETS);
  private readonly ticks = new Float64Array(BUCKETS);
  private readonly start: number;
  private readonly now: () => number;
  private measurable = false;

  constructor(now: () => number = () => performance.now()) {
    this.now = now;
    this.start = now();
  }

  readonly record = (count: number): void => {
    if (count <= 0 || !Number.isFinite(count)) return;
    this.measurable = true;
    const tick = Math.floor(this.now() / BUCKET_MS);
    const slot = tick % BUCKETS;
    if (this.ticks[slot] !== tick) {
      this.ticks[slot] = tick;
      this.bytes[slot] = 0;
    }
    this.bytes[slot] += count;
  };

  bytesPerSecond(): number | null {
    if (!this.measurable) return null;
    const now = this.now();
    const oldest = Math.floor(now / BUCKET_MS) - BUCKETS + 1;
    let total = 0;
    for (let i = 0; i < BUCKETS; i++) {
      if (this.ticks[i]! >= oldest) total += this.bytes[i]!;
    }
    return total * 1000 / Math.max(BUCKET_MS, now - Math.max(this.start, oldest * BUCKET_MS));
  }

  label(): string {
    const rate = this.bytesPerSecond();
    if (rate === null) return '—';
    if (rate < 1000) return `${Math.round(rate)} B/s`;
    if (rate < 1_000_000) return `${(rate / 1000).toFixed(1)} kB/s`;
    return `${(rate / 1_000_000).toFixed(2)} MB/s`;
  }
}

export function effectiveDownloads(preference: number, limit?: number): number {
  if (limit === undefined || !Number.isInteger(limit) || limit < 1 || limit > 4 || !Number.isInteger(preference)) return 1;
  return Math.min(limit, Math.max(1, preference));
}
