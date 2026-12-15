// Shared protocol-neutral formatting helpers for Goby web frontends.

export function msToSeconds(ms: number | undefined): number {
  if (typeof ms !== 'number' || !Number.isFinite(ms) || ms <= 0) {
    return 0;
  }
  return ms / 1000;
}

export function secondsToMs(seconds: number | undefined): number {
  if (typeof seconds !== 'number' || !Number.isFinite(seconds) || seconds <= 0) {
    return 0;
  }
  return Math.round(seconds * 1000);
}

/**
 * Formats a compact human-readable duration (e.g. `45s`, `45m`, `1h 30m`, `2h`).
 * Returns an empty string for non-positive or non-finite inputs.
 */
export function formatDurationMs(ms: number | undefined): string {
  if (typeof ms !== 'number' || !Number.isFinite(ms) || ms <= 0) {
    return '';
  }
  if (ms < 60_000) {
    return `${Math.max(1, Math.round(ms / 1000))}s`;
  }
  const totalMinutes = Math.round(ms / 60_000);
  const hours = Math.floor(totalMinutes / 60);
  const minutes = totalMinutes % 60;
  if (hours > 0) {
    return minutes > 0 ? `${hours}h ${minutes}m` : `${hours}h`;
  }
  return `${minutes}m`;
}

export interface FormatTimestampOptions {
  /** Pad hours to 2 digits (`01:02:05`) instead of unpadded (`1:02:05`). */
  readonly padHours?: boolean;
}

/**
 * Formats a millisecond timestamp as `MM:SS` or `(H)H:MM:SS`.
 */
export function formatTimestampMs(
  ms: number | undefined,
  options: FormatTimestampOptions = {},
): string {
  const safeMs = typeof ms === 'number' && Number.isFinite(ms) && ms > 0 ? ms : 0;
  const totalSeconds = Math.floor(safeMs / 1000);
  const hours = Math.floor(totalSeconds / 3600);
  const minutes = Math.floor((totalSeconds % 3600) / 60);
  const seconds = totalSeconds % 60;
  const pad = (n: number) => String(n).padStart(2, '0');
  if (hours > 0) {
    const hh = options.padHours ? pad(hours) : String(hours);
    return `${hh}:${pad(minutes)}:${pad(seconds)}`;
  }
  return `${pad(minutes)}:${pad(seconds)}`;
}

export interface FormatBitrateOptions {
  /** Label returned when `bps` is missing, zero, or negative (default: `''`). */
  readonly zeroLabel?: string;
  /** Omit `.0` for whole-number Mbps values (default: `false`). */
  readonly trimWholeMbps?: boolean;
  /** Unit suffix for kilobits/sec (default: `'kbps'`). */
  readonly kbpsUnit?: 'kbps' | 'Kbps';
  /** Format sub-1000 values as `<n> bps` instead of rounding to kbps (default: `false`). */
  readonly includeBps?: boolean;
}

/**
 * Formats a bitrate in bits per second into a human-readable string.
 */
export function formatBitrate(
  bps: number | undefined,
  options: FormatBitrateOptions = {},
): string {
  const {
    zeroLabel = '',
    trimWholeMbps = false,
    kbpsUnit = 'kbps',
    includeBps = false,
  } = options;
  if (typeof bps !== 'number' || !Number.isFinite(bps) || bps <= 0) {
    return zeroLabel;
  }
  if (bps >= 1_000_000) {
    const decimals = trimWholeMbps && bps % 1_000_000 === 0 ? 0 : 1;
    return `${(bps / 1_000_000).toFixed(decimals)} Mbps`;
  }
  if (!includeBps || bps >= 1_000) {
    return `${Math.round(bps / 1_000)} ${kbpsUnit}`;
  }
  return `${bps} bps`;
}

/**
 * Formats a byte count using binary IEC prefixes (`B`, `KiB`, `MiB`, `GiB`, `TiB`).
 */
export function formatBytes(bytes: number | undefined): string {
  if (typeof bytes !== 'number' || !Number.isFinite(bytes) || bytes <= 0) {
    return '0 B';
  }
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB'];
  let idx = 0;
  let value = bytes;
  while (value >= 1024 && idx < units.length - 1) {
    value /= 1024;
    idx += 1;
  }
  return `${value >= 10 || idx === 0 ? value.toFixed(0) : value.toFixed(1)} ${units[idx]}`;
}
