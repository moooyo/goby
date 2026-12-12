import type { NativeStreamVideoVariantDTO } from '../../../../shared/nativeSdk.ts';

export interface AbrControllerConfig {
  readonly ewmaAlpha?: number;
  readonly upgradeCooldownMs?: number;
  readonly lowBufferSec?: number;
  readonly safeUpgradeBufferSec?: number;
  readonly downgradeSafetyFactor?: number;
  readonly upgradeSafetyFactor?: number;
  readonly minSampleMs?: number;
}

export interface AbrSampleOptions {
  /**
   * True when the transfer was served from warm cache (MediaFrameFlag.Cached)
   * or unthrottled remux I/O. False when paced by a cold real-time server
   * encoder whose elapsed wall-clock time does not reflect network bandwidth.
   */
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
  private readonly lowBufferSec: number;
  private readonly safeUpgradeBufferSec: number;
  private readonly downgradeSafetyFactor: number;
  private readonly upgradeSafetyFactor: number;
  private readonly minSampleMs: number;

  private ewmaBps = 0;
  private samples = 0;
  private lowThroughputStreak = 0;
  private lastSwitchMs = -Infinity;

  constructor(cfg: AbrControllerConfig = {}) {
    this.alpha = cfg.ewmaAlpha ?? 0.35;
    this.upgradeCooldownMs = cfg.upgradeCooldownMs ?? 8_000;
    this.lowBufferSec = cfg.lowBufferSec ?? 3.5;
    this.safeUpgradeBufferSec = cfg.safeUpgradeBufferSec ?? 10;
    this.downgradeSafetyFactor = cfg.downgradeSafetyFactor ?? 0.85;
    this.upgradeSafetyFactor = cfg.upgradeSafetyFactor ?? 1.35;
    this.minSampleMs = cfg.minSampleMs ?? 25;
  }

  recordSample(bytes: number, elapsedMs: number, opts?: AbrSampleOptions): void {
    if (bytes < 4096 || elapsedMs < this.minSampleMs) return;
    const instantBps = (bytes * 8 * 1000) / elapsedMs;
    if (!Number.isFinite(instantBps) || instantBps <= 0) return;

    const cached = opts?.cached ?? true;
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
    this.lowThroughputStreak = 0;
  }

  reset(): void {
    this.ewmaBps = 0;
    this.samples = 0;
    this.lowThroughputStreak = 0;
    this.lastSwitchMs = -Infinity;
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
  ): number {
    if (variants.length <= 1 || currentIndex < 0 || currentIndex >= variants.length) {
      return currentIndex;
    }
    if (this.samples < 2 || this.ewmaBps <= 0) {
      return currentIndex;
    }

    const current = variants[currentIndex]!;
    const lowestIdx = variants.length - 1;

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
