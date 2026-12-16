// Admin console display formatters backed by @goby/shared/format.

import {
  formatBitrate as formatBitrateShared,
  formatBytes,
  formatTimestampMs,
} from '@goby/shared/format';

export { formatBytes };

export function formatDurationMs(ms: number): string {
  return formatTimestampMs(ms, { padHours: true });
}

export function formatBitrate(bps: number): string {
  return formatBitrateShared(bps, {
    zeroLabel: 'Unlimited',
    trimWholeMbps: true,
    kbpsUnit: 'Kbps',
    includeBps: true,
  });
}
