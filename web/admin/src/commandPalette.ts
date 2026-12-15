import type { CatalogSearchItem, LibrarySummary } from './api/adminClient';
import type { AdminSection, DiagnosticsRouteCategory } from './router';

export type CommandAction =
  | { readonly kind: 'section'; readonly section: AdminSection }
  | { readonly kind: 'diagnostics'; readonly category: DiagnosticsRouteCategory }
  | { readonly kind: 'metadata_item'; readonly itemId: number }
  | { readonly kind: 'scan_library'; readonly libraryId: number; readonly libraryName: string }
  | { readonly kind: 'open_failed_jobs' }
  | { readonly kind: 'toggle_theme' };

export interface CommandPaletteItem {
  readonly id: string;
  readonly label: string;
  readonly hint: string;
  readonly group: 'Navigate' | 'Catalog' | 'Media Health' | 'Actions';
  readonly keywords: readonly string[];
  readonly action: CommandAction;
}

export function buildAdminCommands(
  theme: 'dark' | 'light',
  libraries: readonly Pick<LibrarySummary, 'id' | 'name' | 'kind'>[] = [],
): readonly CommandPaletteItem[] {
  const base: CommandPaletteItem[] = [
    {
      id: 'nav:overview',
      label: 'Server Overview',
      hint: 'Server health, engine KPIs & OpenMetrics',
      group: 'Navigate',
      keywords: ['home', 'dashboard', 'server', 'cluster', 'healthz', 'metrics', 'prometheus'],
      action: { kind: 'section', section: 'overview' },
    },
    {
      id: 'nav:users',
      label: 'Users & RBAC',
      hint: 'Accounts, allow_transcode, quotas & sessions',
      group: 'Navigate',
      keywords: ['rbac', 'user', 'password', 'session', 'policy', 'transcode'],
      action: { kind: 'section', section: 'users' },
    },
    {
      id: 'nav:libraries',
      label: 'Libraries',
      hint: 'Media roots, scans & background jobs',
      group: 'Navigate',
      keywords: ['library', 'scan', 'ingest', 'jobs', 'storage', 'nas'],
      action: { kind: 'section', section: 'libraries' },
    },
    {
      id: 'nav:metadata',
      label: 'Metadata',
      hint: 'Edit items, artwork, providers & goby.meta.v1',
      group: 'Navigate',
      keywords: ['tmdb', 'artwork', 'poster', 'nfo', 'backup', 'export'],
      action: { kind: 'section', section: 'metadata' },
    },
    {
      id: 'nav:diagnostics',
      label: 'Media Health',
      hint: 'Unmatched items, missing files & probes',
      group: 'Navigate',
      keywords: ['diagnostics', 'health', 'issues', 'broken'],
      action: { kind: 'section', section: 'diagnostics' },
    },
    {
      id: 'nav:playback',
      label: 'Active Playback',
      hint: 'Live streams, tiers & stream termination',
      group: 'Navigate',
      keywords: ['streams', 'live', 'watching', 'remux', 'transcode', 'stop'],
      action: { kind: 'section', section: 'playback' },
    },
    {
      id: 'diag:unmatched',
      label: 'Media Health: Unmatched Items',
      hint: 'Items missing TMDB/IMDb external IDs',
      group: 'Media Health',
      keywords: ['unmatched', 'match', 'tmdb', 'identify'],
      action: { kind: 'diagnostics', category: 'unmatched' },
    },
    {
      id: 'diag:missing_files',
      label: 'Media Health: Missing Files',
      hint: 'Assets whose storage path is missing',
      group: 'Media Health',
      keywords: ['missing', 'deleted', 'offline', 'file'],
      action: { kind: 'diagnostics', category: 'missing_files' },
    },
    {
      id: 'diag:probe_failed',
      label: 'Media Health: Failed Probes',
      hint: 'Assets that failed Rust media probing',
      group: 'Media Health',
      keywords: ['probe', 'failed', 'corrupt', 'reprobe'],
      action: { kind: 'diagnostics', category: 'probe_failed' },
    },
    {
      id: 'diag:duplicates',
      label: 'Media Health: Duplicate Groups',
      hint: 'Potential duplicate movies or episodes',
      group: 'Media Health',
      keywords: ['duplicate', 'merge', 'version'],
      action: { kind: 'diagnostics', category: 'duplicates' },
    },
    {
      id: 'action:failed-jobs',
      label: 'Inspect Failed Background Jobs',
      hint: 'Open background job queue filtered to failed jobs',
      group: 'Actions',
      keywords: ['jobs', 'failed', 'error', 'queue', 'background', 'retry'],
      action: { kind: 'open_failed_jobs' },
    },
  ];

  for (const lib of libraries) {
    base.push({
      id: `action:scan:${lib.id}`,
      label: `Scan Library: ${lib.name}`,
      hint: `Enqueue scan for ${lib.kind} library #${lib.id}`,
      group: 'Actions',
      keywords: ['scan', 'library', 'refresh', 'ingest', lib.name.toLowerCase(), lib.kind],
      action: { kind: 'scan_library', libraryId: lib.id, libraryName: lib.name },
    });
  }

  base.push({
    id: 'action:theme',
    label: theme === 'dark' ? 'Switch to Light Theme' : 'Switch to Dark Theme',
    hint: 'Toggle admin console color theme',
    group: 'Actions',
    keywords: ['theme', 'dark', 'light', 'appearance', 'color'],
    action: { kind: 'toggle_theme' },
  });

  return base;
}

export function buildCatalogSearchCommands(
  items: readonly Pick<CatalogSearchItem, 'id' | 'title' | 'kind' | 'release_year'>[],
): CommandPaletteItem[] {
  return items.map((item) => ({
    id: `catalog:${item.id}`,
    label: item.title,
    hint: `${item.kind}${item.release_year ? ` · ${item.release_year}` : ''} · Metadata #${item.id}`,
    group: 'Catalog',
    keywords: [item.title.toLowerCase(), item.kind, String(item.id)],
    action: { kind: 'metadata_item', itemId: item.id },
  }));
}

export function filterAdminCommands(
  commands: readonly CommandPaletteItem[],
  query: string,
): CommandPaletteItem[] {
  const tokens = query
    .toLowerCase()
    .trim()
    .split(/\s+/)
    .filter(Boolean);
  if (tokens.length === 0) {
    return [...commands];
  }
  return commands.filter((cmd) => {
    const haystack = `${cmd.label} ${cmd.hint} ${cmd.group} ${cmd.keywords.join(' ')}`.toLowerCase();
    return tokens.every((tok) => haystack.includes(tok));
  });
}
