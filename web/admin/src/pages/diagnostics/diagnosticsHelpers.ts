import type {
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
