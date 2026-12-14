import type { AdminSection, DiagnosticsRouteCategory } from './router';

export type CommandAction =
  | { readonly kind: 'section'; readonly section: AdminSection }
  | { readonly kind: 'diagnostics'; readonly category: DiagnosticsRouteCategory }
  | { readonly kind: 'toggle_theme' };

export interface CommandPaletteItem {
  readonly id: string;
  readonly label: string;
  readonly hint: string;
  readonly group: 'Navigate' | 'Media Health' | 'Actions';
  readonly keywords: readonly string[];
  readonly action: CommandAction;
}

export function buildAdminCommands(theme: 'dark' | 'light'): readonly CommandPaletteItem[] {
  return [
    {
      id: 'nav:overview',
      label: 'Cluster Overview',
      hint: 'Node health, KPIs & OpenMetrics',
      group: 'Navigate',
      keywords: ['home', 'dashboard', 'healthz', 'metrics', 'prometheus'],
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
      id: 'nav:workers',
      label: 'Compute Workers',
      hint: 'Remote GPU fleet, slots & drain mode',
      group: 'Navigate',
      keywords: ['gpu', 'worker', 'cluster', 'drain', 'vaapi', 'nvenc'],
      action: { kind: 'section', section: 'workers' },
    },
    {
      id: 'nav:recovery',
      label: 'Backup & Offline Restore',
      hint: 'Coordinated PG17 + CAS CLI runbooks & rollback',
      group: 'Navigate',
      keywords: ['backup', 'restore', 'recovery', 'snapshot', 'rollback', 'offline', 'cli', 'archive'],
      action: { kind: 'section', section: 'recovery' },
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
      id: 'action:theme',
      label: theme === 'dark' ? 'Switch to Light Theme' : 'Switch to Dark Theme',
      hint: 'Toggle admin console color theme',
      group: 'Actions',
      keywords: ['theme', 'dark', 'light', 'appearance', 'color'],
      action: { kind: 'toggle_theme' },
    },
  ];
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
