// Admin policy/metadata presets and pure input conversion helpers.

export const LOCKABLE_METADATA_FIELDS = [
  'title',
  'sort_title',
  'original_title',
  'overview',
  'tagline',
  'release_year',
  'premiere_date',
  'parental_rating',
  'community_rating',
  'genres',
  'tags',
  'studios',
  'external_ids',
  'ratings',
  'entities',
  'orderings',
  'artwork',
] as const;

export const BITRATE_PRESETS_MBPS: ReadonlyArray<{ label: string; mbps: string }> = [
  { label: 'Unlimited', mbps: '' },
  { label: '4 Mbps', mbps: '4' },
  { label: '8 Mbps', mbps: '8' },
  { label: '15 Mbps', mbps: '15' },
  { label: '25 Mbps', mbps: '25' },
];

/**
 * Convert a bps integer from the API into an editable Mbps string (0 => '' for Unlimited).
 */
export function bpsToMbpsInput(bps: number): string {
  if (!Number.isFinite(bps) || bps <= 0) {
    return '';
  }
  const mbps = bps / 1_000_000;
  return Number.isInteger(mbps) ? String(mbps) : String(Number(mbps.toFixed(2)));
}

/**
 * Convert a user-entered Mbps string (blank or '0' => 0 Unlimited) into an integer bps value.
 * Returns null if invalid or negative.
 */
export function mbpsInputToBps(raw: string): number | null {
  const trimmed = raw.trim();
  if (trimmed === '') {
    return 0;
  }
  const parsed = Number(trimmed);
  if (!Number.isFinite(parsed) || parsed < 0) {
    return null;
  }
  return Math.round(parsed * 1_000_000);
}

/**
 * Parental rating scale matching Goby's backend metadata/store.go certification mapping:
 * 0=G/TV-G/TV-Y, 7=TV-Y7, 10=PG/TV-PG, 13=PG-13, 14=TV-14, 17=R, 18=NC-17/TV-MA.
 */
export const PARENTAL_RATING_PRESETS: ReadonlyArray<{ label: string; value: string }> = [
  { label: 'Unlimited (Any)', value: '' },
  { label: 'G / All Ages (0)', value: '0' },
  { label: 'TV-Y7 (7)', value: '7' },
  { label: 'PG / TV-PG (10)', value: '10' },
  { label: 'PG-13 (13)', value: '13' },
  { label: 'TV-14 (14)', value: '14' },
  { label: 'R (17)', value: '17' },
  { label: 'NC-17 / TV-MA (18)', value: '18' },
];

const PARENTAL_LABEL_BY_SCORE: Readonly<Record<number, string>> = {
  0: 'G',
  7: 'TV-Y7',
  10: 'PG',
  13: 'PG-13',
  14: 'TV-14',
  17: 'R',
  18: 'NC-17',
};

export function formatParentalRatingLabel(rating?: number | null): string {
  if (rating === undefined || rating === null) {
    return 'Any';
  }
  const known = PARENTAL_LABEL_BY_SCORE[rating];
  return known ? `<= ${rating} (${known})` : `<= ${rating}`;
}

/**
 * Extract the parent folder path of a library-relative file path for targeted
 * folder rescan requests. Returns an empty string for root-level or blank paths.
 */
export function parentDirPrefix(relPath: string): string {
  const normalized = relPath
    .trim()
    .replace(/\\/g, '/')
    .replace(/^\/+|\/+$/g, '');
  if (!normalized) {
    return '';
  }
  const lastSlash = normalized.lastIndexOf('/');
  if (lastSlash <= 0) {
    return '';
  }
  return normalized.slice(0, lastSlash);
}
