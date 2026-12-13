export type AdminSection =
  | 'overview'
  | 'users'
  | 'libraries'
  | 'metadata'
  | 'diagnostics'
  | 'playback'
  | 'workers';

export interface AdminRoute {
  section: AdminSection;
  itemId?: number;
}

export const DEFAULT_ADMIN_SECTION: AdminSection = 'overview';

export const ADMIN_SECTIONS: readonly AdminSection[] = [
  'overview',
  'users',
  'libraries',
  'metadata',
  'diagnostics',
  'playback',
  'workers',
] as const;

const ADMIN_SECTION_SET: ReadonlySet<string> = new Set<string>(ADMIN_SECTIONS);

const ADMIN_SECTION_ALIASES: Readonly<Record<string, AdminSection>> = {
  health: 'diagnostics',
  'media-health': 'diagnostics',
};

export function isAdminSection(value: string): value is AdminSection {
  return ADMIN_SECTION_SET.has(value);
}

/**
 * Parse a browser location hash (e.g. "#/libraries", "#/metadata/42", "#/health", "#workers?tab=1")
 * into a validated AdminRoute (section plus optional deep-linked metadata itemId).
 */
export function parseAdminRoute(hash: string): AdminRoute {
  const withoutHash = hash.replace(/^#/, '');
  const withoutQuery = withoutHash.split('?')[0] ?? '';
  const trimmed = withoutQuery.replace(/^\/+|\/+$/g, '');
  const segments = trimmed ? trimmed.split('/') : [];
  const rawFirst = (segments[0] ?? '').toLowerCase();
  const resolvedSection = ADMIN_SECTION_ALIASES[rawFirst] ?? rawFirst;
  if (!isAdminSection(resolvedSection)) {
    return { section: DEFAULT_ADMIN_SECTION };
  }
  if (resolvedSection === 'metadata' && segments.length >= 2) {
    const rawId = segments[1] ?? '';
    if (/^\d+$/.test(rawId)) {
      const parsed = Number.parseInt(rawId, 10);
      if (Number.isSafeInteger(parsed) && parsed > 0) {
        return { section: 'metadata', itemId: parsed };
      }
    }
  }
  return { section: resolvedSection };
}

/**
 * Parse a browser location hash (e.g. "#/libraries", "#workers", "#/users?tab=1")
 * into a validated AdminSection, defaulting to "overview".
 */
export function parseAdminHash(hash: string): AdminSection {
  return parseAdminRoute(hash).section;
}

/**
 * Format an AdminSection (and optional metadata itemId) into its canonical hash route
 * (e.g. "#/libraries" or "#/metadata/42").
 */
export function formatAdminHash(section: AdminSection, itemId?: number): string {
  if (section === 'metadata' && itemId !== undefined && Number.isSafeInteger(itemId) && itemId > 0) {
    return `#/metadata/${itemId}`;
  }
  return `#/${section}`;
}
