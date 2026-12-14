import { formatBytes } from '../../api/adminClient.ts';
import type {
  BackgroundJob,
  JobState,
  LibraryKind,
  MetadataFormat,
  OrderingScheme,
  ScanLibraryResponse,
} from '../../api/adminClient.ts';

export interface ScanHistoryEntry extends ScanLibraryResponse {
  requestedAt: string;
  force: boolean;
}

export const LIBRARY_KINDS: ReadonlyArray<{ value: LibraryKind; label: string }> = [
  { value: 'movie', label: 'movie' },
  { value: 'tv', label: 'tv' },
  { value: 'music', label: 'music' },
  { value: 'mixed', label: 'mixed' },
];

export const ORDERING_SCHEMES: ReadonlyArray<{ value: '' | OrderingScheme; label: string }> = [
  { value: '', label: 'Default (unchanged)' },
  { value: 'aired', label: 'aired' },
  { value: 'dvd', label: 'dvd' },
  { value: 'absolute', label: 'absolute' },
  { value: 'custom', label: 'custom' },
];

export const EXPORT_CODECS: ReadonlyArray<{ value: MetadataFormat; label: string }> = [
  { value: 'goby', label: 'goby (JSON)' },
  { value: 'emby_nfo', label: 'emby_nfo (XML)' },
  { value: 'plex', label: 'plex (JSON)' },
];

export const JOB_STATES: ReadonlyArray<{ value: '' | JobState; label: string }> = [
  { value: '', label: 'All states' },
  { value: 'queued', label: 'queued' },
  { value: 'running', label: 'running' },
  { value: 'done', label: 'done' },
  { value: 'failed', label: 'failed' },
];

export const STANDARD_JOB_KINDS: readonly string[] = [
  'library_scan',
  'sidecar_import',
  'metadata_scrape',
  'metadata_export',
  'subtitle_extract',
  'build_media_index',
  'media_analysis',
  'blob_gc',
];

export function jobStateBadgeClass(state: string): string {
  switch (state.toLowerCase()) {
    case 'completed':
    case 'succeeded':
    case 'done':
      return 'badge-ok';
    case 'running':
    case 'claimed':
    case 'in_progress':
      return 'badge-acc';
    case 'failed':
    case 'dead':
    case 'error':
      return 'badge-err';
    default:
      return 'badge-warn';
  }
}

export function formatJobTimestamp(iso: string): string {
  if (!iso) {
    return '—';
  }
  const parsed = Date.parse(iso);
  if (!Number.isFinite(parsed)) {
    return iso;
  }
  return new Date(parsed).toLocaleTimeString();
}

export function extractExportBlobKey(job: BackgroundJob): string | null {
  if (job.kind !== 'metadata_export' || job.state !== 'done') {
    return null;
  }
  const raw = job.payload?.blob_key;
  if (typeof raw === 'string' && raw.trim().length > 0) {
    return raw.trim();
  }
  return null;
}

export function summarizeJobPayload(payload?: Record<string, unknown>): string[] {
  if (!payload || typeof payload !== 'object') {
    return [];
  }
  const parts: string[] = [];
  if (typeof payload.library_id === 'number' && payload.library_id > 0) {
    parts.push(`lib:#${payload.library_id}`);
  }
  if (typeof payload.prefix === 'string' && payload.prefix.trim()) {
    parts.push(`prefix:${payload.prefix.trim()}`);
  }
  if (payload.force === true) {
    parts.push('force');
  }
  if (typeof payload.codec === 'string' && payload.codec.trim()) {
    parts.push(`codec:${payload.codec.trim()}`);
  }
  if (typeof payload.size_bytes === 'number' && payload.size_bytes > 0) {
    parts.push(formatBytes(payload.size_bytes));
  }
  if (typeof payload.blob_key === 'string' && payload.blob_key.trim()) {
    parts.push(`blob:${payload.blob_key.trim().slice(0, 12)}…`);
  }
  return parts;
}

export function collectAvailableJobKinds(jobs: ReadonlyArray<Pick<BackgroundJob, 'kind'>>): string[] {
  const set = new Set<string>(STANDARD_JOB_KINDS);
  for (const job of jobs) {
    if (job.kind) {
      set.add(job.kind);
    }
  }
  return Array.from(set).sort();
}

export function parseWebhookPaths(raw: string): string[] {
  return raw
    .split(/\r?\n/)
    .map((line) => line.trim())
    .filter((line) => line.length > 0);
}

export function buildWebhookEndpointSnippet(endpointUrl: string, sampleLibraryId: number): string {
  return [
    `POST ${endpointUrl}`,
    'Content-Type: application/json',
    '# Auth (choose one):',
    'X-Webhook-Token: <GOBY_WEBHOOK_TOKEN>',
    'X-Api-Key: <GOBY_WEBHOOK_TOKEN>',
    'Authorization: Bearer <GOBY_WEBHOOK_TOKEN or Admin Token>',
    '',
    '# Native targeted payload:',
    JSON.stringify(
      {
        library_id: sampleLibraryId,
        paths: ['Movies/Dune (2021)/Dune.mkv'],
      },
      null,
      2,
    ),
    '',
    '# Radarr / Sonarr / Lidarr: point Custom Webhook URL directly',
    '# to the endpoint above (supports Download / Upgrade / Rename / Test).',
  ].join('\n');
}
