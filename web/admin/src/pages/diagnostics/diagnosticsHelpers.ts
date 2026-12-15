import type {
  BackgroundJob,
  MediaDiagnosticEntry,
  MediaDiagnosticsCategory,
  MediaDiagnosticsSummary,
  MediaDuplicateGroup,
  MediaDuplicateItem,
  ReprobeLibraryScope,
} from '../../api/adminClient.ts';

export const PAGE_LIMIT = 50;

export const KIND_OPTIONS: ReadonlyArray<{ value: string; label: string }> = [
  { value: '', label: 'All Kinds' },
  { value: 'movie', label: 'movie' },
  { value: 'series', label: 'series' },
  { value: 'episode', label: 'episode' },
  { value: 'album', label: 'album' },
  { value: 'track', label: 'track' },
  { value: 'other', label: 'other' },
];

export interface CategoryMeta {
  id: MediaDiagnosticsCategory;
  label: string;
  summaryKey: keyof MediaDiagnosticsSummary;
  toneWhenNonZero: 'warn' | 'err';
  emptyMessage: string;
}

export const CATEGORY_TABS: ReadonlyArray<CategoryMeta> = [
  {
    id: 'unmatched',
    label: 'Unmatched',
    summaryKey: 'unmatched_items',
    toneWhenNonZero: 'warn',
    emptyMessage: 'No unmatched items found — everything in this view looks healthy!',
  },
  {
    id: 'missing_artwork',
    label: 'Missing Poster',
    summaryKey: 'missing_artwork_items',
    toneWhenNonZero: 'warn',
    emptyMessage: 'No items missing posters — artwork looks healthy in this view!',
  },
  {
    id: 'probe_failed',
    label: 'Probe Failed',
    summaryKey: 'probe_failed_assets',
    toneWhenNonZero: 'err',
    emptyMessage: 'No failed probes found — all scanned media probed cleanly!',
  },
  {
    id: 'probe_pending',
    label: 'Probe Pending',
    summaryKey: 'probe_pending_assets',
    toneWhenNonZero: 'warn',
    emptyMessage: 'No pending probes in this view — the probe queue is caught up!',
  },
  {
    id: 'missing_files',
    label: 'Missing Files',
    summaryKey: 'missing_assets',
    toneWhenNonZero: 'err',
    emptyMessage: 'No missing files detected — all indexed media paths are reachable!',
  },
  {
    id: 'duplicates',
    label: 'Duplicates',
    summaryKey: 'duplicate_groups',
    toneWhenNonZero: 'warn',
    emptyMessage: 'No duplicate groups detected — catalog items are cleanly deduplicated!',
  },
];

export const EMPTY_SUMMARY: MediaDiagnosticsSummary = {
  unmatched_items: 0,
  missing_artwork_items: 0,
  probe_failed_assets: 0,
  probe_pending_assets: 0,
  missing_assets: 0,
  orphan_assets: 0,
  duplicate_groups: 0,
};

export interface PendingBatchReprobe {
  libraryId: number;
  libraryName: string;
  scope: ReprobeLibraryScope;
}

export interface PendingMergeConfirm {
  groupKey: string;
  group: MediaDuplicateGroup;
  targetItem: MediaDuplicateItem;
  sourceItems: MediaDuplicateItem[];
}

export interface DiagnosticsPagination {
  pageLimit: number;
  rangeStart: number;
  rangeEnd: number;
  showPagination: boolean;
  hasPrevPage: boolean;
  hasNextPage: boolean;
}

export function duplicateGroupKey(group: MediaDuplicateGroup): string {
  return `${group.library_id}:${group.kind}:${group.match_type}:${group.match_key}`;
}

export function pickDefaultDuplicateTarget(items: MediaDuplicateItem[]): number {
  if (items.length === 0) {
    return 0;
  }
  let best = items[0];
  for (let i = 1; i < items.length; i++) {
    const candidate = items[i];
    if (candidate.version_count !== best.version_count) {
      if (candidate.version_count > best.version_count) {
        best = candidate;
      }
      continue;
    }
    if (candidate.has_poster !== best.has_poster) {
      if (candidate.has_poster) {
        best = candidate;
      }
      continue;
    }
    if (candidate.asset_count > best.asset_count) {
      best = candidate;
    }
  }
  return best.item_id;
}

export function resolveDuplicateTargetId(
  group: MediaDuplicateGroup,
  selectedTargets: Record<string, number>,
): number {
  const key = duplicateGroupKey(group);
  const chosen = selectedTargets[key];
  if (chosen !== undefined && group.items.some((item) => item.item_id === chosen)) {
    return chosen;
  }
  return pickDefaultDuplicateTarget(group.items);
}

export function formatLastSeen(iso: string): string {
  if (!iso) {
    return '—';
  }
  const parsed = Date.parse(iso);
  if (!Number.isFinite(parsed)) {
    return iso;
  }
  return new Date(parsed).toLocaleString();
}

export function formatIssueLabel(issue: string): string {
  return issue.replace(/_/g, ' ');
}

export function probeStateBadgeClass(state: string): string {
  const normalized = state.toLowerCase();
  if (normalized.includes('fail') || normalized.includes('err')) {
    return 'badge-err';
  }
  if (normalized.includes('pend')) {
    return 'badge-warn';
  }
  return 'badge-neutral';
}

export function parsePositiveIntFilter(raw: string): number | undefined {
  const trimmed = raw.trim();
  if (!/^\d+$/.test(trimmed)) {
    return undefined;
  }
  const parsed = Number.parseInt(trimmed, 10);
  return Number.isSafeInteger(parsed) && parsed > 0 ? parsed : undefined;
}

export function rescanActionKey(
  entry: Pick<MediaDiagnosticEntry, 'library_id' | 'asset_id' | 'rel_path'>,
): string {
  return `rescan:${entry.library_id}:${entry.asset_id ?? entry.rel_path ?? ''}`;
}

export function computePagination(
  totalCount: number,
  reportLimit: number | undefined,
  currentCount: number,
  offset: number,
): DiagnosticsPagination {
  const pageLimit = reportLimit && reportLimit > 0 ? reportLimit : PAGE_LIMIT;
  const rangeStart = totalCount === 0 || currentCount === 0 ? 0 : offset + 1;
  const rangeEnd =
    totalCount === 0 || currentCount === 0 ? 0 : Math.min(offset + currentCount, totalCount);
  return {
    pageLimit,
    rangeStart,
    rangeEnd,
    showPagination: totalCount > pageLimit || offset > 0,
    hasPrevPage: offset > 0,
    hasNextPage: offset + pageLimit < totalCount,
  };
}

export function collectSelectableItemIds(items: readonly MediaDiagnosticEntry[]): number[] {
  const seen = new Set<number>();
  const ids: number[] = [];
  for (const entry of items) {
    const id = entry.item_id;
    if (id !== undefined && Number.isSafeInteger(id) && id > 0 && !seen.has(id)) {
      seen.add(id);
      ids.push(id);
    }
  }
  return ids;
}

export function formatBatchRescrapeSummary(
  queued: number,
  failed: number,
): { tone: 'ok' | 'warn' | 'err'; message: string } {
  if (failed <= 0) {
    return { tone: 'ok', message: `Queued ${queued} rescrape job(s).` };
  }
  if (queued > 0) {
    return { tone: 'warn', message: `Queued ${queued} rescrape job(s) (${failed} failed).` };
  }
  return { tone: 'err', message: `Queued 0 rescrape job(s) (${failed} failed).` };
}

export interface FailedProbeJobInfo {
  jobId: number;
  kind: string;
  error: string;
  attempts: number;
  maxAttempts: number;
  updatedAt: string;
}

export interface ProbeFailureDetail {
  preview: string;
  fullText: string;
  hasJobError: boolean;
  headerMeta: string;
}

export function extractAssetIdFromJob(
  job: Pick<BackgroundJob, 'payload' | 'resource_key'>,
): number | undefined {
  const payloadAssetId = job.payload?.asset_id;
  if (
    typeof payloadAssetId === 'number' &&
    Number.isSafeInteger(payloadAssetId) &&
    payloadAssetId > 0
  ) {
    return payloadAssetId;
  }
  if (typeof payloadAssetId === 'string') {
    const parsed = parsePositiveIntFilter(payloadAssetId);
    if (parsed !== undefined) {
      return parsed;
    }
  }
  const match = /(?:^|:)asset:(\d+)(?::|$)/.exec(job.resource_key ?? '');
  if (!match) {
    return undefined;
  }
  return parsePositiveIntFilter(match[1]);
}

function isProbeJobKind(kind: string): boolean {
  const normalized = kind.trim().toLowerCase();
  return (
    normalized === 'build_media_index' ||
    normalized === 'media_analysis' ||
    normalized.includes('probe') ||
    normalized.includes('index')
  );
}

export function indexFailedProbeJobsByAsset(
  jobs: readonly BackgroundJob[],
): Map<number, FailedProbeJobInfo> {
  const indexed = new Map<number, FailedProbeJobInfo>();
  for (const job of jobs) {
    if (job.state !== 'failed' || !isProbeJobKind(job.kind)) {
      continue;
    }
    const errText = job.last_error?.trim() ?? '';
    if (!errText) {
      continue;
    }
    const assetId = extractAssetIdFromJob(job);
    if (assetId === undefined) {
      continue;
    }
    const existing = indexed.get(assetId);
    if (existing) {
      const prevTs = Date.parse(existing.updatedAt);
      const nextTs = Date.parse(job.updated_at);
      const isNewer =
        Number.isFinite(nextTs) && Number.isFinite(prevTs)
          ? nextTs > prevTs || (nextTs === prevTs && job.id > existing.jobId)
          : job.id > existing.jobId;
      if (!isNewer) {
        continue;
      }
    }
    indexed.set(assetId, {
      jobId: job.id,
      kind: job.kind,
      error: errText,
      attempts: job.attempts,
      maxAttempts: job.max_attempts,
      updatedAt: job.updated_at,
    });
  }
  return indexed;
}

export function truncateErrorPreview(errorText: string, maxLen = 84): string {
  const lines = errorText
    .split(/\r?\n/)
    .map((line) => line.trim())
    .filter((line) => line.length > 0);
  if (lines.length === 0) {
    return '';
  }
  const firstLine = lines[0];
  if (firstLine.length > maxLen) {
    return `${firstLine.slice(0, maxLen).trimEnd()}…`;
  }
  return lines.length > 1 ? `${firstLine}…` : firstLine;
}

export function resolveProbeFailureDetail(
  entry: MediaDiagnosticEntry,
  failedJob?: FailedProbeJobInfo,
): ProbeFailureDetail {
  const entryRecord = entry as MediaDiagnosticEntry & {
    probe_error?: unknown;
    last_error?: unknown;
  };
  const inlineError =
    typeof entryRecord.probe_error === 'string' && entryRecord.probe_error.trim()
      ? entryRecord.probe_error.trim()
      : typeof entryRecord.last_error === 'string' && entryRecord.last_error.trim()
        ? entryRecord.last_error.trim()
        : '';
  const errorText = inlineError || failedJob?.error || '';
  if (errorText) {
    return {
      preview: truncateErrorPreview(errorText),
      fullText: errorText,
      hasJobError: true,
      headerMeta: failedJob
        ? `Job #${failedJob.jobId} (${failedJob.kind}) · attempt ${failedJob.attempts}/${failedJob.maxAttempts}`
        : `asset #${entry.asset_id ?? '—'}`,
    };
  }

  const lines = [
    `Asset ID: ${entry.asset_id ?? '—'}`,
    `Item ID: ${entry.item_id ?? '—'}`,
    `Library: ${entry.library_name} (#${entry.library_id})`,
    `Path: ${entry.rel_path || '—'}`,
    `Status: ${entry.status || 'unknown'}`,
    `Probe Source: ${entry.probe_source || 'failed'}`,
    `Issues: ${entry.issues.length > 0 ? entry.issues.join(', ') : 'probe_failed'}`,
    `Last Updated: ${entry.updated_at || '—'}`,
    '',
    'No recent failed probe job stderr is retained in the background jobs queue.',
    'Trigger Re-probe to capture fresh FFmpeg/Rust probe output, or inspect Background Jobs in Libraries.',
  ];
  return {
    preview: 'Probe failed — click Details to inspect diagnostics or check Background Jobs.',
    fullText: lines.join('\n'),
    hasJobError: false,
    headerMeta: `asset #${entry.asset_id ?? '—'}`,
  };
}
