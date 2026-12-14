export type AdminSection =
  | 'overview'
  | 'users'
  | 'libraries'
  | 'metadata'
  | 'diagnostics'
  | 'playback'
  | 'workers'
  | 'recovery';

export type DiagnosticsRouteCategory =
  | 'unmatched'
  | 'missing_artwork'
  | 'probe_failed'
  | 'probe_pending'
  | 'missing_files'
  | 'duplicates';

export const DIAGNOSTICS_CATEGORIES: readonly DiagnosticsRouteCategory[] = [
  'unmatched',
  'missing_artwork',
  'probe_failed',
  'probe_pending',
  'missing_files',
  'duplicates',
] as const;

const DIAGNOSTICS_CATEGORY_SET: ReadonlySet<string> = new Set<string>(DIAGNOSTICS_CATEGORIES);

export function isDiagnosticsCategory(value: string): value is DiagnosticsRouteCategory {
  return DIAGNOSTICS_CATEGORY_SET.has(value);
}

export interface AdminRoute {
  section: AdminSection;
  itemId?: number;
  category?: DiagnosticsRouteCategory;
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
  'recovery',
] as const;

const ADMIN_SECTION_SET: ReadonlySet<string> = new Set<string>(ADMIN_SECTIONS);

const ADMIN_SECTION_ALIASES: Readonly<Record<string, AdminSection>> = {
  health: 'diagnostics',
  'media-health': 'diagnostics',
  backup: 'recovery',
  restore: 'recovery',
  'backup-restore': 'recovery',
};

export function isAdminSection(value: string): value is AdminSection {
  return ADMIN_SECTION_SET.has(value);
}

/**
 * Parse a browser location hash (e.g. "#/libraries", "#/metadata/42", "#/health",
 * "#/diagnostics?category=probe_failed", "#workers?tab=1") into a validated AdminRoute
 * (section plus optional deep-linked metadata itemId or diagnostics category).
 */
export function parseAdminRoute(hash: string): AdminRoute {
  const withoutHash = hash.replace(/^#/, '');
  const queryIdx = withoutHash.indexOf('?');
  const withoutQuery = queryIdx >= 0 ? withoutHash.slice(0, queryIdx) : withoutHash;
  const queryString = queryIdx >= 0 ? withoutHash.slice(queryIdx + 1) : '';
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
  if (resolvedSection === 'diagnostics' && queryString) {
    const params = new URLSearchParams(queryString);
    const rawCategory = (params.get('category') ?? '').trim().toLowerCase();
    if (isDiagnosticsCategory(rawCategory)) {
      return { section: 'diagnostics', category: rawCategory };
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
 * Format an AdminSection (and optional metadata itemId or diagnostics category) into
 * its canonical hash route (e.g. "#/libraries", "#/metadata/42", "#/diagnostics?category=probe_failed").
 */
export function formatAdminHash(
  section: AdminSection,
  target?: number | { itemId?: number; category?: DiagnosticsRouteCategory },
): string {
  const itemId = typeof target === 'number' ? target : target?.itemId;
  const category = typeof target === 'object' && target !== null ? target.category : undefined;
  if (section === 'metadata' && itemId !== undefined && Number.isSafeInteger(itemId) && itemId > 0) {
    return `#/metadata/${itemId}`;
  }
  if (section === 'diagnostics' && category && isDiagnosticsCategory(category)) {
    return `#/diagnostics?category=${encodeURIComponent(category)}`;
  }
  return `#/${section}`;
}
