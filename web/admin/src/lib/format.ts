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

export function formatCountZh(value: number): string {
  if (!Number.isFinite(value)) {
    return '0';
  }
  return Math.trunc(value).toLocaleString('zh-CN');
}

function padTwo(n: number): string {
  return n < 10 ? `0${n}` : String(n);
}

/**
 * Format an ISO timestamp or epoch milliseconds into concise Simplified Chinese
 * relative / calendar time (e.g. "刚刚", "5 分钟前", "今天 10:17", "昨天 21:05", "3月12日 09:30").
 */
export function formatRelativeTimeZh(
  input: string | number | null | undefined,
  nowMs: number = Date.now(),
): string {
  if (input === null || input === undefined || input === '') {
    return '—';
  }
  const ts = typeof input === 'number' ? input : Date.parse(input);
  if (!Number.isFinite(ts)) {
    return typeof input === 'string' ? input : '—';
  }

  const diffMs = nowMs - ts;
  if (diffMs >= 0 && diffMs < 60_000) {
    return '刚刚';
  }
  if (diffMs >= 60_000 && diffMs < 3_600_000) {
    return `${Math.floor(diffMs / 60_000)} 分钟前`;
  }

  const date = new Date(ts);
  const now = new Date(nowMs);
  const hm = `${padTwo(date.getHours())}:${padTwo(date.getMinutes())}`;

  const sameDay =
    date.getFullYear() === now.getFullYear() &&
    date.getMonth() === now.getMonth() &&
    date.getDate() === now.getDate();
  if (sameDay) {
    return `今天 ${hm}`;
  }

  const yesterday = new Date(now.getFullYear(), now.getMonth(), now.getDate() - 1);
  const isYesterday =
    date.getFullYear() === yesterday.getFullYear() &&
    date.getMonth() === yesterday.getMonth() &&
    date.getDate() === yesterday.getDate();
  if (isYesterday) {
    return `昨天 ${hm}`;
  }

  if (date.getFullYear() === now.getFullYear()) {
    return `${date.getMonth() + 1}月${date.getDate()}日 ${hm}`;
  }

  return `${date.getFullYear()}/${date.getMonth() + 1}/${date.getDate()}`;
}
