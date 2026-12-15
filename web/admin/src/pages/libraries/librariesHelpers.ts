import { formatBytes } from '../../api/adminClient.ts';
import type {
  BackgroundJob,
  JobState,
  LibraryKind,
  OrderingScheme,
  ScanLibraryResponse,
} from '../../api/adminClient.ts';

export type LibrariesTab = 'libraries' | 'jobs' | 'webhooks';

export interface ScanHistoryEntry extends ScanLibraryResponse {
  requestedAt: string;
  force: boolean;
}

export interface LibraryJobStatus {
  running: number;
  queued: number;
  failed: number;
}

export interface JobStateCounts {
  all: number;
  running: number;
  queued: number;
  failed: number;
  done: number;
}

export const JOB_STATE_PILLS: ReadonlyArray<{ value: '' | JobState; label: string }> = [
  { value: '', label: 'All' },
  { value: 'running', label: 'Running' },
  { value: 'queued', label: 'Queued' },
  { value: 'failed', label: 'Failed' },
  { value: 'done', label: 'Done' },
];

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
  'subtitle_extract',
  'build_media_index',
  'media_analysis',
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

function normalizeJobLifecycleBucket(state: string): 'running' | 'queued' | 'failed' | 'done' {
  switch (state.toLowerCase()) {
    case 'completed':
    case 'succeeded':
    case 'done':
      return 'done';
    case 'running':
    case 'claimed':
    case 'in_progress':
      return 'running';
    case 'failed':
    case 'dead':
    case 'error':
      return 'failed';
    default:
      return 'queued';
  }
}

export function extractJobLibraryId(
  job: Pick<BackgroundJob, 'resource_key' | 'payload'>,
): number | null {
  const rawPayloadId = job.payload?.library_id;
  if (typeof rawPayloadId === 'number' && Number.isSafeInteger(rawPayloadId) && rawPayloadId > 0) {
    return rawPayloadId;
  }
  if (typeof rawPayloadId === 'string' && /^\d+$/.test(rawPayloadId.trim())) {
    const parsed = Number.parseInt(rawPayloadId.trim(), 10);
    if (Number.isSafeInteger(parsed) && parsed > 0) {
      return parsed;
    }
  }
  if (typeof job.resource_key === 'string') {
    const match = /^library:(\d+)(?:$|:)/i.exec(job.resource_key.trim());
    if (match) {
      const parsed = Number.parseInt(match[1], 10);
      if (Number.isSafeInteger(parsed) && parsed > 0) {
        return parsed;
      }
    }
  }
  return null;
}

export function summarizeLibraryJobStatuses(
  jobs: ReadonlyArray<Pick<BackgroundJob, 'state' | 'resource_key' | 'payload'>>,
): Record<number, LibraryJobStatus> {
  const result: Record<number, LibraryJobStatus> = {};
  for (const job of jobs) {
    const libId = extractJobLibraryId(job);
    if (libId === null) {
      continue;
    }
    const bucket = normalizeJobLifecycleBucket(job.state);
    if (bucket === 'done') {
      continue;
    }
    const entry = result[libId] ?? { running: 0, queued: 0, failed: 0 };
    entry[bucket] += 1;
    result[libId] = entry;
  }
  return result;
}

export function countJobsByState(
  jobs: ReadonlyArray<Pick<BackgroundJob, 'state' | 'kind'>>,
  kindFilter = '',
): JobStateCounts {
  const counts: JobStateCounts = {
    all: 0,
    running: 0,
    queued: 0,
    failed: 0,
    done: 0,
  };
  const trimmedKind = kindFilter.trim();
  for (const job of jobs) {
    if (trimmedKind && job.kind !== trimmedKind) {
      continue;
    }
    counts.all += 1;
    const bucket = normalizeJobLifecycleBucket(job.state);
    counts[bucket] += 1;
  }
  return counts;
}

export function formatScanAllSummary(
  enqueued: number,
  deduplicated: number,
  failed: number,
): { tone: 'ok' | 'warn' | 'err'; message: string } {
  const succeeded = enqueued + deduplicated;
  if (failed > 0 && succeeded === 0) {
    return {
      tone: 'err',
      message: `Scan All failed for all ${failed} librar${failed === 1 ? 'y' : 'ies'}.`,
    };
  }
  const parts: string[] = [];
  if (enqueued > 0) {
    parts.push(`${enqueued} enqueued`);
  }
  if (deduplicated > 0) {
    parts.push(`${deduplicated} already queued`);
  }
  if (failed > 0) {
    parts.push(`${failed} failed`);
    return {
      tone: 'warn',
      message: `Scan All finished with errors: ${parts.join(', ')}.`,
    };
  }
  return {
    tone: 'ok',
    message: `Scan All triggered: ${parts.join(', ') || '0 libraries'}.`,
  };
}
