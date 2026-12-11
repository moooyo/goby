export type AdminSection =
  | 'overview'
  | 'users'
  | 'libraries'
  | 'metadata'
  | 'playback'
  | 'workers';

export const DEFAULT_ADMIN_SECTION: AdminSection = 'overview';

export const ADMIN_SECTIONS: readonly AdminSection[] = [
  'overview',
  'users',
  'libraries',
  'metadata',
  'playback',
  'workers',
] as const;

const ADMIN_SECTION_SET: ReadonlySet<string> = new Set<string>(ADMIN_SECTIONS);

export function isAdminSection(value: string): value is AdminSection {
  return ADMIN_SECTION_SET.has(value);
}

/**
 * Parse a browser location hash (e.g. "#/libraries", "#workers", "#/users?tab=1")
 * into a validated AdminSection, defaulting to "overview".
 */
export function parseAdminHash(hash: string): AdminSection {
  const withoutHash = hash.replace(/^#/, '');
  const withoutQuery = withoutHash.split('?')[0] ?? '';
  const trimmed = withoutQuery.replace(/^\/+|\/+$/g, '');
  const firstSegment = (trimmed.split('/')[0] ?? '').toLowerCase();
  if (isAdminSection(firstSegment)) {
    return firstSegment;
  }
  return DEFAULT_ADMIN_SECTION;
}

/**
 * Format an AdminSection into its canonical hash route (e.g. "#/libraries").
 */
export function formatAdminHash(section: AdminSection): string {
  return `#/${section}`;
}
