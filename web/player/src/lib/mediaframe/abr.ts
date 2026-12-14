import type { NativeStreamVideoVariantDTO } from '../../../../shared/nativeSdk.ts';

export interface AbrControllerConfig {
  readonly ewmaAlpha?: number;
  readonly upgradeCooldownMs?: number;
  readonly coldDowngradeCooldownMs?: number;
  readonly lowBufferSec?: number;
  readonly safeUpgradeBufferSec?: number;
  readonly downgradeSafetyFactor?: number;
  readonly upgradeSafetyFactor?: number;
  readonly minSampleMs?: number;
}

const MAX_FAST_SAMPLE_BPS = 200_000_000; // 200 Mbps conservative cap for fast-LAN bursts
const FAST_BATCH_MIN_BYTES = 2 * 1024 * 1024;
const PERSISTED_ABR_KEY = 'goby.player.abr.ewma.v1';
const PERSISTED_ABR_HALF_LIFE_MS = 15 * 60_000;
const PERSISTED_ABR_MAX_AGE_MS = 60 * 60_000;

let memoryPersistedAbr: { bps: number; savedAtMs: number } | null = null;

export function savePersistedAbrBandwidthBps(bps: number, nowMs = Date.now()): void {
  if (!Number.isFinite(bps) || bps <= 0) return;
  const clamped = Math.min(MAX_FAST_SAMPLE_BPS, Math.round(bps));
  memoryPersistedAbr = { bps: clamped, savedAtMs: nowMs };
  if (typeof sessionStorage === 'undefined') return;
  try {
    sessionStorage.setItem(
      PERSISTED_ABR_KEY,
      JSON.stringify({ bps: clamped, savedAtMs: nowMs }),
    );
  } catch {
    // Ignore restricted/private-mode storage errors.
  }
}

export function loadPersistedAbrBandwidthBps(nowMs = Date.now()): number {
  let entry = memoryPersistedAbr;
  if (!entry && typeof sessionStorage !== 'undefined') {
    try {
      const raw = sessionStorage.getItem(PERSISTED_ABR_KEY);
      if (raw) {
        const parsed = JSON.parse(raw) as { bps?: unknown; savedAtMs?: unknown };
        if (
          typeof parsed.bps === 'number' &&
          Number.isFinite(parsed.bps) &&
          parsed.bps > 0 &&
          typeof parsed.savedAtMs === 'number' &&
          Number.isFinite(parsed.savedAtMs)
        ) {
          entry = { bps: parsed.bps, savedAtMs: parsed.savedAtMs };
          memoryPersistedAbr = entry;
        }
      }
    } catch {
      // Ignore malformed storage payload.
    }
  }
  if (!entry) return 0;
  const ageMs = Math.max(0, nowMs - entry.savedAtMs);
  if (ageMs > PERSISTED_ABR_MAX_AGE_MS) return 0;
  // Exponentially decay stale estimates slightly toward a conservative floor.
  const decay = Math.pow(0.85, ageMs / PERSISTED_ABR_HALF_LIFE_MS);
  return Math.round(entry.bps * decay);
}

export function clearPersistedAbrBandwidth(): void {
  memoryPersistedAbr = null;
  if (typeof sessionStorage === 'undefined') return;
  try {
    sessionStorage.removeItem(PERSISTED_ABR_KEY);
  } catch {
    // Ignore storage errors.
  }
}

export interface AbrSampleOptions {
  /**
   * True when the transfer was served from warm cache (MediaFrameFlag.Cached)
   * or unthrottled remux I/O. False when paced by a cold real-time server
   * encoder whose elapsed wall-clock time does not reflect network bandwidth.
   */
  readonly cached?: boolean;
  /**
   * Total wall-clock elapsed ms for the segment (queue wait + production + transfer),
   * used separately from network EWMA to detect sustained slower-than-realtime cold starvation.
   */
  readonly totalMs?: number;
  /** Nominal playback duration of the completed segment in ms. */
  readonly segmentDurationMs?: number;
}

export interface AbrChooseOptions {
  readonly cached?: boolean;
}

/**
 * Lightweight EWMA throughput-and-buffer ABR selector for Goby's native MSE
 * mediaframe.v1 player. Expects variants sorted descending by bitrate_bps
 * (index 0 = highest quality, last index = lowest quality).
 */
export class ThroughputAbrController {
  private readonly alpha: number;
  private readonly upgradeCooldownMs: number;
  private readonly coldDowngradeCooldownMs: number;
  private readonly lowBufferSec: number;
  private readonly safeUpgradeBufferSec: number;
  private readonly downgradeSafetyFactor: number;
  private readonly upgradeSafetyFactor: number;
  private readonly minSampleMs: number;

  private ewmaBps = 0;
  private samples = 0;
  private lowThroughputStreak = 0;
  private coldSlowStreak = 0;
  private lastSwitchMs = -Infinity;
  private lastColdSwitchMs = -Infinity;
  private fastBatchBytes = 0;
  private fastBatchMs = 0;
  private fastBatchCount = 0;

  constructor(cfg: AbrControllerConfig = {}) {
    this.alpha = cfg.ewmaAlpha ?? 0.35;
    this.upgradeCooldownMs = cfg.upgradeCooldownMs ?? 8_000;
    this.coldDowngradeCooldownMs = cfg.coldDowngradeCooldownMs ?? 15_000;
    this.lowBufferSec = cfg.lowBufferSec ?? 3.5;
    this.safeUpgradeBufferSec = cfg.safeUpgradeBufferSec ?? 10;
    this.downgradeSafetyFactor = cfg.downgradeSafetyFactor ?? 0.85;
    this.upgradeSafetyFactor = cfg.upgradeSafetyFactor ?? 1.35;
    this.minSampleMs = cfg.minSampleMs ?? 25;
  }

  /**
   * Seeds an initial bandwidth estimate (e.g. from a previous episode) while
   * keeping `samples = 1` so at least one live measurement is required before
   * switching variants.
   */
  seedBandwidthBps(bps: number): void {
    if (this.samples > 0 || !Number.isFinite(bps) || bps <= 0) return;
    this.ewmaBps = Math.min(MAX_FAST_SAMPLE_BPS, bps);
    this.samples = 1;
  }

  recordSample(bytes: number, elapsedMs: number, opts?: AbrSampleOptions): void {
    if (bytes < 4096 || elapsedMs <= 0) return;
    const cached = opts?.cached ?? true;

    if (!cached) {
      // Track cold production cadence separately from network bandwidth estimation.
      const segDurMs = opts?.segmentDurationMs ?? 0;
      if (segDurMs > 0) {
        const wallMs = opts?.totalMs ?? elapsedMs;
        if (wallMs >= segDurMs * 1.05) {
          this.coldSlowStreak += 1;
        } else if (wallMs < segDurMs * 0.9) {
          this.coldSlowStreak = 0;
        }
      }
    } else {
      this.coldSlowStreak = 0;
    }

    if (elapsedMs < this.minSampleMs) {
      // Aggregate sub-25ms fast-LAN hits across consecutive segments instead of
      // dropping them forever (so ABR can recover upward on fast local networks
      // while still rejecting isolated single-segment kernel-buffer spikes).
      if (!cached) return;
      this.fastBatchBytes += bytes;
      this.fastBatchMs += elapsedMs;
      this.fastBatchCount += 1;
      if (
        this.fastBatchMs >= this.minSampleMs ||
        (this.fastBatchCount >= 2 && this.fastBatchBytes >= FAST_BATCH_MIN_BYTES)
      ) {
        const aggBps = Math.min(
          MAX_FAST_SAMPLE_BPS,
          (this.fastBatchBytes * 8 * 1000) / Math.max(this.fastBatchMs, 1),
        );
        this.fastBatchBytes = 0;
        this.fastBatchMs = 0;
        this.fastBatchCount = 0;
        this.applyCachedSample(aggBps);
      }
      return;
    }

    this.fastBatchBytes = 0;
    this.fastBatchMs = 0;
    this.fastBatchCount = 0;

    const instantBps = (bytes * 8 * 1000) / elapsedMs;
    if (!Number.isFinite(instantBps) || instantBps <= 0) return;

    if (!cached) {
      // Cold server-side transcodes are paced by the encoder, not the client's
      // network link. Never seed or drag EWMA downward from encoder pacing;
      // only allow upward updates when even the cold rate beats our estimate.
      if (this.samples > 0 && instantBps > this.ewmaBps) {
        this.ewmaBps = this.alpha * instantBps + (1 - this.alpha) * this.ewmaBps;
        this.samples += 1;
      }
      return;
    }

    this.applyCachedSample(instantBps);
  }

  private applyCachedSample(instantBps: number): void {
    if (this.samples === 0) {
      this.ewmaBps = instantBps;
    } else {
      this.ewmaBps = this.alpha * instantBps + (1 - this.alpha) * this.ewmaBps;
    }
    this.samples += 1;
  }

  getEstimatedBandwidthBps(): number {
    return this.ewmaBps;
  }

  markSwitched(nowMs: number): void {
    this.lastSwitchMs = nowMs;
    this.lastColdSwitchMs = nowMs;
    this.lowThroughputStreak = 0;
    this.coldSlowStreak = 0;
  }

  reset(): void {
    this.ewmaBps = 0;
    this.samples = 0;
    this.lowThroughputStreak = 0;
    this.coldSlowStreak = 0;
    this.lastSwitchMs = -Infinity;
    this.lastColdSwitchMs = -Infinity;
    this.fastBatchBytes = 0;
    this.fastBatchMs = 0;
    this.fastBatchCount = 0;
  }

  /**
   * Returns the target index into `variants` (sorted descending by bitrate).
   * Returns `currentIndex` when no switch should happen.
   */
  chooseVariant(
    variants: readonly NativeStreamVideoVariantDTO[],
    currentIndex: number,
    bufferAheadSec: number,
    nowMs: number,
    opts?: AbrChooseOptions,
  ): number {
    if (variants.length <= 1 || currentIndex < 0 || currentIndex >= variants.length) {
      return currentIndex;
    }

    const lowestIdx = variants.length - 1;
    if (bufferAheadSec >= this.safeUpgradeBufferSec) {
      this.coldSlowStreak = 0;
    }

    // 0. Bounded cold-only starvation prevention: when production cadence trails
    // realtime across consecutive segments and buffer is depleting, step down
    // one rung with a cooldown so slow software encoders do not stall forever
    // or spiral into repeated cold restarts.
    if (
      this.coldSlowStreak >= 2 &&
      bufferAheadSec < this.lowBufferSec &&
      currentIndex < lowestIdx &&
      nowMs - this.lastColdSwitchMs >= this.coldDowngradeCooldownMs
    ) {
      this.coldSlowStreak = 0;
      return currentIndex + 1;
    }

    if (opts?.cached === false) {
      return currentIndex;
    }

    if (this.samples < 2 || this.ewmaBps <= 0) {
      return currentIndex;
    }

    const current = variants[currentIndex]!;

    // 1. Emergency step-down when buffer is critically low and throughput trails bitrate.
    if (bufferAheadSec < this.lowBufferSec && currentIndex < lowestIdx) {
      if (current.bitrate_bps <= 0 || this.ewmaBps < current.bitrate_bps) {
        this.lowThroughputStreak = 0;
        return currentIndex + 1;
      }
    }

    // 2. Sustained throughput deficit: step down to highest rung fitting EWMA.
    if (current.bitrate_bps > 0 && this.ewmaBps < current.bitrate_bps * this.downgradeSafetyFactor) {
      this.lowThroughputStreak += 1;
      if (this.lowThroughputStreak >= 2 && currentIndex < lowestIdx) {
        this.lowThroughputStreak = 0;
        for (let i = currentIndex + 1; i < variants.length; i += 1) {
          if (variants[i]!.bitrate_bps <= this.ewmaBps * 0.95 || i === lowestIdx) {
            return i;
          }
        }
      }
      return currentIndex;
    }
    this.lowThroughputStreak = 0;

    // 3. Conservative step-up with cooldown hysteresis and healthy buffer cushion.
    if (
      currentIndex > 0 &&
      bufferAheadSec >= this.safeUpgradeBufferSec &&
      nowMs - this.lastSwitchMs >= this.upgradeCooldownMs
    ) {
      const nextHigher = variants[currentIndex - 1]!;
      if (nextHigher.bitrate_bps > 0 && this.ewmaBps >= nextHigher.bitrate_bps * this.upgradeSafetyFactor) {
        return currentIndex - 1;
      }
    }

    return currentIndex;
  }
}
