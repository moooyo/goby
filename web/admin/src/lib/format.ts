// Admin console display formatters backed by web/shared/format.ts.

import {
  formatBitrate as formatBitrateShared,
  formatBytes,
  formatTimestampMs,
} from '../../../shared/format.ts';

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
