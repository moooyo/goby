import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import {
  AdminApiError,
  formatBytes,
  parentDirPrefix,
} from '../api/adminClient';
import type {
  AdminClient,
  LibrarySummary,
  MediaDiagnosticEntry,
  MediaDiagnosticsCategory,
  MediaDiagnosticsReport,
  MediaDiagnosticsSummary,
  MediaDuplicateGroup,
  MediaDuplicateItem,
  ReprobeLibraryScope,
} from '../api/adminClient';
import { ConfirmDialog } from '../components/ConfirmDialog';
import { useToast } from '../components/ToastStack';
import type { AdminRealtimeStatus } from '../lib/events';
import { formatAdminHash } from '../router';

export interface DiagnosticsPageProps {
  client: AdminClient;
  initialCategory?: MediaDiagnosticsCategory;
  onCategoryChange?: (category: MediaDiagnosticsCategory) => void;
  onOpenLibraries?: () => void;
  librariesTick?: number;
  refreshTick?: number;
  realtimeStatus?: AdminRealtimeStatus;
  onOpenMetadata: (itemId: number) => void;
  onUnauthorized: () => void;
}

const PAGE_LIMIT = 50;

const KIND_OPTIONS: ReadonlyArray<{ value: string; label: string }> = [
  { value: '', label: 'All Kinds' },
  { value: 'movie', label: 'movie' },
  { value: 'series', label: 'series' },
  { value: 'episode', label: 'episode' },
  { value: 'album', label: 'album' },
  { value: 'track', label: 'track' },
  { value: 'other', label: 'other' },
];

interface CategoryMeta {
  id: MediaDiagnosticsCategory;
  label: string;
  summaryKey: keyof MediaDiagnosticsSummary;
  toneWhenNonZero: 'warn' | 'err';
  emptyMessage: string;
}

const CATEGORY_TABS: ReadonlyArray<CategoryMeta> = [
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

const EMPTY_SUMMARY: MediaDiagnosticsSummary = {
  unmatched_items: 0,
  missing_artwork_items: 0,
  probe_failed_assets: 0,
  probe_pending_assets: 0,
  missing_assets: 0,
  orphan_assets: 0,
  duplicate_groups: 0,
};

function duplicateGroupKey(group: MediaDuplicateGroup): string {
  return `${group.library_id}:${group.kind}:${group.match_type}:${group.match_key}`;
}

function pickDefaultDuplicateTarget(items: MediaDuplicateItem[]): number {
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

function formatLastSeen(iso: string): string {
  if (!iso) {
    return '—';
  }
  const parsed = Date.parse(iso);
  if (!Number.isFinite(parsed)) {
    return iso;
  }
  return new Date(parsed).toLocaleString();
}

function formatIssueLabel(issue: string): string {
  return issue.replace(/_/g, ' ');
}

function probeStateBadgeClass(state: string): string {
  const normalized = state.toLowerCase();
  if (normalized.includes('fail') || normalized.includes('err')) {
    return 'badge-err';
  }
  if (normalized.includes('pend')) {
    return 'badge-warn';
  }
  return 'badge-neutral';
}

interface PendingBatchReprobe {
  libraryId: number;
  libraryName: string;
  scope: ReprobeLibraryScope;
}

interface PendingMergeConfirm {
  groupKey: string;
  group: MediaDuplicateGroup;
  targetItem: MediaDuplicateItem;
  sourceItems: MediaDuplicateItem[];
}

export function DiagnosticsPage({
  client,
  initialCategory,
  onCategoryChange,
  onOpenLibraries,
  librariesTick = 0,
  refreshTick = 0,
  realtimeStatus = 'disconnected',
  onOpenMetadata,
  onUnauthorized,
}: DiagnosticsPageProps) {
  const { pushToast } = useToast();

  // Filter & navigation state
  const [category, setCategory] = useState<MediaDiagnosticsCategory>(
    initialCategory ?? 'unmatched',
  );
  const [libraryFilter, setLibraryFilter] = useState<string>('');
  const [kindFilter, setKindFilter] = useState<string>('');
  const [searchInput, setSearchInput] = useState<string>('');
  const [debouncedQuery, setDebouncedQuery] = useState<string>('');
  const [offset, setOffset] = useState<number>(0);

  // Data state
  const [libraries, setLibraries] = useState<LibrarySummary[]>([]);
  const [batchLibraryId, setBatchLibraryId] = useState<string>('');
  const [report, setReport] = useState<MediaDiagnosticsReport | null>(null);
  const [initialLoading, setInitialLoading] = useState(true);
  const [manualRefreshing, setManualRefreshing] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [refreshedAt, setRefreshedAt] = useState<string | null>(null);

  // Action & confirmation state (per-row Set prevents concurrent actions clearing each other's lock)
  const [busyActionKeys, setBusyActionKeys] = useState<ReadonlySet<string>>(() => new Set());
  const [selectedTargets, setSelectedTargets] = useState<Record<string, number>>({});
  const [pendingBatchReprobe, setPendingBatchReprobe] = useState<PendingBatchReprobe | null>(null);
  const [batchReprobing, setBatchReprobing] = useState(false);
  const [pendingMerge, setPendingMerge] = useState<PendingMergeConfirm | null>(null);
  const [merging, setMerging] = useState(false);
  const [pendingRootRescan, setPendingRootRescan] = useState<MediaDiagnosticEntry | null>(null);

  const hasLoadedRef = useRef(false);
  const requestSeqRef = useRef(0);

  const markBusy = useCallback((key: string) => {
    setBusyActionKeys((prev) => {
      const next = new Set(prev);
      next.add(key);
      return next;
    });
  }, []);

  const clearBusy = useCallback((key: string) => {
    setBusyActionKeys((prev) => {
      if (!prev.has(key)) {
        return prev;
      }
      const next = new Set(prev);
      next.delete(key);
      return next;
    });
  }, []);

  // Sync active category tab when navigated via #/diagnostics?category=<tab>.
  useEffect(() => {
    if (initialCategory) {
      setCategory((prev) => {
        if (prev !== initialCategory) {
          setOffset(0);
          return initialCategory;
        }
        return prev;
      });
    }
  }, [initialCategory]);

  // Debounce text search input
  useEffect(() => {
    const timer = window.setTimeout(() => {
      setDebouncedQuery((prev) => {
        const next = searchInput.trim();
        if (prev !== next) {
          setOffset(0);
        }
        return next;
      });
    }, 250);
    return () => {
      window.clearTimeout(timer);
    };
  }, [searchInput]);

  // Load libraries for filter & batch re-probe selector
  const loadLibraries = useCallback(async () => {
    try {
      const res = await client.listLibraries();
      setLibraries(res.libraries);
      setBatchLibraryId((prev) => {
        if (prev && res.libraries.some((l) => String(l.id) === prev)) {
          return prev;
        }
        return res.libraries.length > 0 ? String(res.libraries[0].id) : '';
      });
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
      }
    }
  }, [client, onUnauthorized]);

  useEffect(() => {
    void loadLibraries();
  }, [loadLibraries, librariesTick]);

  const parsedLibraryId = useMemo(() => {
    if (!libraryFilter) {
      return undefined;
    }
    const parsed = Number.parseInt(libraryFilter, 10);
    return Number.isSafeInteger(parsed) && parsed > 0 ? parsed : undefined;
  }, [libraryFilter]);

  const loadDiagnostics = useCallback(
    async (opts: { silent?: boolean } = {}) => {
      const silent = opts.silent ?? false;
      const reqId = ++requestSeqRef.current;
      if (!silent) {
        if (hasLoadedRef.current) {
          setManualRefreshing(true);
        } else {
          setInitialLoading(true);
        }
        setError(null);
      }
      try {
        const res = await client.getMediaDiagnostics({
          libraryId: parsedLibraryId,
          category,
          kind: kindFilter || undefined,
          q: debouncedQuery || undefined,
          limit: PAGE_LIMIT,
          offset,
        });
        if (reqId !== requestSeqRef.current) {
          return;
        }
        hasLoadedRef.current = true;
        setReport(res);
        setRefreshedAt(new Date().toLocaleTimeString());
        if (silent) {
          setError(null);
        }
      } catch (err: unknown) {
        if (reqId !== requestSeqRef.current) {
          return;
        }
        if (err instanceof AdminApiError && err.status === 401) {
          onUnauthorized();
          return;
        }
        const msg = err instanceof Error ? err.message : 'Failed to load media diagnostics.';
        setError(msg);
      } finally {
        if (reqId === requestSeqRef.current) {
          setInitialLoading(false);
          setManualRefreshing(false);
        }
      }
    },
    [client, parsedLibraryId, category, kindFilter, debouncedQuery, offset, onUnauthorized],
  );

  useEffect(() => {
    void loadDiagnostics({ silent: false });
  }, [loadDiagnostics]);

  useEffect(() => {
    if (refreshTick > 0) {
      void loadDiagnostics({ silent: true });
    }
  }, [refreshTick, loadDiagnostics]);

  // Run 10s fallback polling while WebSocket is disconnected and tab is visible.
  useEffect(() => {
    if (realtimeStatus === 'connected') {
      return undefined;
    }
    const timer = window.setInterval(() => {
      if (!document.hidden) {
        void loadDiagnostics({ silent: true });
      }
    }, 10_000);
    return () => window.clearInterval(timer);
  }, [realtimeStatus, loadDiagnostics]);

  const summary = report?.summary ?? EMPTY_SUMMARY;
  const activeTabMeta = CATEGORY_TABS.find((t) => t.id === category) ?? CATEGORY_TABS[0];
  const refreshBusy = initialLoading || manualRefreshing;

  // Resolve target library for contextual batch re-probe bar
  const effectiveBatchLibraryId = useMemo(() => {
    if (parsedLibraryId !== undefined) {
      return parsedLibraryId;
    }
    const parsed = Number.parseInt(batchLibraryId, 10);
    return Number.isSafeInteger(parsed) && parsed > 0 ? parsed : undefined;
  }, [parsedLibraryId, batchLibraryId]);

  const effectiveBatchLibrary = useMemo(
    () => libraries.find((l) => l.id === effectiveBatchLibraryId) ?? null,
    [libraries, effectiveBatchLibraryId],
  );

  function handleSelectCategory(next: MediaDiagnosticsCategory) {
    if (next !== category) {
      setCategory(next);
      setOffset(0);
      onCategoryChange?.(next);
    }
  }

  function handleOpenLibraries() {
    if (onOpenLibraries) {
      onOpenLibraries();
    } else if (typeof window !== 'undefined') {
      window.location.hash = '#/libraries';
    }
  }

  function handleLibraryChange(nextValue: string) {
    setLibraryFilter(nextValue);
    setOffset(0);
  }

  function handleKindChange(nextValue: string) {
    setKindFilter(nextValue);
    setOffset(0);
  }

  async function handleAutoScrape(entry: MediaDiagnosticEntry) {
    if (!entry.item_id || entry.item_id <= 0) {
      return;
    }
    const key = `rescrape:${entry.item_id}`;
    markBusy(key);
    try {
      const res = await client.rescrapeItem(entry.item_id);
      const label = entry.title ? `"${entry.title}"` : `item #${entry.item_id}`;
      pushToast('ok', `Queued metadata scrape job #${res.job_id} for ${label}.`);
      void loadDiagnostics({ silent: true });
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      pushToast('err', err instanceof Error ? err.message : 'Failed to enqueue metadata scrape.');
    } finally {
      clearBusy(key);
    }
  }

  async function handleReprobeAsset(entry: MediaDiagnosticEntry) {
    if (!entry.asset_id || entry.asset_id <= 0) {
      return;
    }
    const key = `reprobe:${entry.asset_id}`;
    markBusy(key);
    try {
      const res = await client.reprobeAsset(entry.asset_id);
      pushToast('ok', `Queued re-probe job #${res.job_id} for asset #${res.asset_id}.`);
      void loadDiagnostics({ silent: true });
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      pushToast('err', err instanceof Error ? err.message : 'Failed to enqueue asset re-probe.');
    } finally {
      clearBusy(key);
    }
  }

  async function executeRescanEntry(entry: MediaDiagnosticEntry) {
    const prefix = parentDirPrefix(entry.rel_path ?? '');
    const key = `rescan:${entry.library_id}:${entry.asset_id ?? entry.rel_path ?? ''}`;
    markBusy(key);
    try {
      const res = await client.triggerLibraryScan(entry.library_id, {
        force: true,
        prefix: prefix || undefined,
      });
      pushToast(
        'ok',
        prefix
          ? `Queued folder rescan job #${res.job_id} for "${prefix}".`
          : `Queued full library rescan job #${res.job_id} for "${entry.library_name}".`,
      );
      setPendingRootRescan(null);
      void loadDiagnostics({ silent: true });
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      pushToast('err', err instanceof Error ? err.message : 'Failed to enqueue folder rescan.');
      setPendingRootRescan(null);
    } finally {
      clearBusy(key);
    }
  }

  function handleRequestRescan(entry: MediaDiagnosticEntry) {
    const prefix = parentDirPrefix(entry.rel_path ?? '');
    if (!prefix) {
      setPendingRootRescan(entry);
      return;
    }
    void executeRescanEntry(entry);
  }

  function handleRequestBatchReprobe() {
    if (!effectiveBatchLibrary) {
      return;
    }
    const scope: ReprobeLibraryScope = category === 'probe_failed' ? 'failed' : 'pending';
    setPendingBatchReprobe({
      libraryId: effectiveBatchLibrary.id,
      libraryName: effectiveBatchLibrary.name,
      scope,
    });
  }

  async function handleConfirmBatchReprobe() {
    if (!pendingBatchReprobe) {
      return;
    }
    setBatchReprobing(true);
    try {
      const res = await client.reprobeLibrary(pendingBatchReprobe.libraryId, {
        scope: pendingBatchReprobe.scope,
      });
      pushToast(
        'ok',
        `Queued ${res.jobs_enqueued} re-probe job(s) across ${res.matched_assets} ${res.scope} asset(s) in "${pendingBatchReprobe.libraryName}".`,
      );
      setPendingBatchReprobe(null);
      void loadDiagnostics({ silent: true });
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      pushToast('err', err instanceof Error ? err.message : 'Failed to enqueue batch re-probe.');
      setPendingBatchReprobe(null);
    } finally {
      setBatchReprobing(false);
    }
  }

  function getGroupTargetId(group: MediaDuplicateGroup): number {
    const key = duplicateGroupKey(group);
    const chosen = selectedTargets[key];
    if (chosen !== undefined && group.items.some((item) => item.item_id === chosen)) {
      return chosen;
    }
    return pickDefaultDuplicateTarget(group.items);
  }

  function handleRequestMergeGroup(group: MediaDuplicateGroup) {
    const key = duplicateGroupKey(group);
    const targetId = getGroupTargetId(group);
    const targetItem = group.items.find((item) => item.item_id === targetId) ?? group.items[0];
    if (!targetItem) {
      return;
    }
    const sourceItems = group.items.filter((item) => item.item_id !== targetItem.item_id);
    if (sourceItems.length === 0) {
      return;
    }
    setPendingMerge({
      groupKey: key,
      group,
      targetItem,
      sourceItems,
    });
  }

  async function handleConfirmMerge() {
    if (!pendingMerge) {
      return;
    }
    setMerging(true);
    try {
      const res = await client.mergeItems({
        target_item_id: pendingMerge.targetItem.item_id,
        source_item_ids: pendingMerge.sourceItems.map((s) => s.item_id),
      });
      pushToast(
        'ok',
        `Merged ${res.merged_source_ids.length} item(s) into #${res.target_item_id} (${res.moved_versions} version(s) moved, ${res.merged_playstates} playstate(s) merged).`,
      );
      setPendingMerge(null);
      await loadDiagnostics({ silent: false });
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      pushToast('err', err instanceof Error ? err.message : 'Failed to merge duplicate items.');
      setPendingMerge(null);
    } finally {
      setMerging(false);
    }
  }

  function renderItemAnchor(itemId: number | undefined, title: string | undefined) {
    if (itemId && itemId > 0) {
      return (
        <a
          href={formatAdminHash('metadata', itemId)}
          className="item-link"
          onClick={(e) => {
            e.preventDefault();
            onOpenMetadata(itemId);
          }}
        >
          {title || `Item #${itemId}`}
        </a>
      );
    }
    return <span className="muted-mono">{title || 'Unlinked asset'}</span>;
  }

  const totalCount = report?.total ?? 0;
  const pageLimit = report?.limit && report.limit > 0 ? report.limit : PAGE_LIMIT;
  const currentCount =
    category === 'duplicates' ? (report?.duplicates.length ?? 0) : (report?.items.length ?? 0);
  const rangeStart = totalCount === 0 || currentCount === 0 ? 0 : offset + 1;
  const rangeEnd = totalCount === 0 || currentCount === 0 ? 0 : Math.min(offset + currentCount, totalCount);
  const showPagination = totalCount > pageLimit || offset > 0;
  const hasPrevPage = offset > 0;
  const hasNextPage = offset + pageLimit < totalCount;

  const showBatchReprobeBar = category === 'probe_failed' || category === 'probe_pending';

  return (
    <section className="page">
      <header className="page-header">
        <div>
          <h1 className="page-title">Media Health &amp; Diagnostics</h1>
          <p className="page-subtitle">
            Inspect unmatched catalog items, missing posters, failed or pending probes, missing files, and duplicate entries.
          </p>
        </div>
        <div className="page-actions">
          {summary.orphan_assets > 0 && (
            <span className="badge badge-warn" title="Active assets not attached to any media version">
              Orphan Assets: {summary.orphan_assets}
            </span>
          )}
          {refreshedAt && <span className="muted-mono">Updated {refreshedAt}</span>}
          <button
            type="button"
            className="btn btn-primary"
            onClick={() => void loadDiagnostics({ silent: false })}
            disabled={refreshBusy}
          >
            {refreshBusy ? 'Refreshing...' : 'Refresh'}
          </button>
        </div>
      </header>

      <div className="panel">
        <div className="diag-filters-bar">
          <div className="field diag-filter-field">
            <label htmlFor="diag-library-filter">Library</label>
            <select
              id="diag-library-filter"
              value={libraryFilter}
              onChange={(e) => handleLibraryChange(e.target.value)}
            >
              <option value="">All Libraries</option>
              {libraries.map((lib) => (
                <option key={lib.id} value={String(lib.id)}>
                  {lib.name} ({lib.kind})
                </option>
              ))}
            </select>
          </div>

          <div className="field diag-filter-field">
            <label htmlFor="diag-kind-filter">Media Kind</label>
            <select
              id="diag-kind-filter"
              value={kindFilter}
              onChange={(e) => handleKindChange(e.target.value)}
            >
              {KIND_OPTIONS.map((opt) => (
                <option key={opt.value || 'all'} value={opt.value}>
                  {opt.label}
                </option>
              ))}
            </select>
          </div>

          <div className="field diag-filter-search">
            <label htmlFor="diag-search-input">Search Title or Path</label>
            <input
              id="diag-search-input"
              type="search"
              className="search-input diag-search-box"
              placeholder="Filter by title or rel_path..."
              value={searchInput}
              onChange={(e) => setSearchInput(e.target.value)}
            />
          </div>
        </div>

        <div className="diag-tab-grid" role="tablist" aria-label="Media diagnostic categories">
          {CATEGORY_TABS.map((tab) => {
            const count = summary[tab.summaryKey];
            const isActive = category === tab.id;
            const toneClass = count > 0 ? `is-${tab.toneWhenNonZero}` : 'is-ok';
            return (
              <button
                key={tab.id}
                type="button"
                role="tab"
                aria-selected={isActive}
                className={`diag-tab-card ${toneClass}${isActive ? ' is-active' : ''}`}
                onClick={() => handleSelectCategory(tab.id)}
              >
                <span className="diag-tab-label">{tab.label}</span>
                <span className="diag-tab-count">{count}</span>
              </button>
            );
          })}
        </div>
      </div>

      {summary.orphan_assets > 0 && (
        <div className="alert alert-warn diag-error-banner" role="status">
          <span>
            <strong>{summary.orphan_assets} orphan asset(s) detected:</strong> active media
            asset record(s) are not linked to any catalog version (typically left behind after an
            interrupted scan or moved media files). Trigger a forced library scan or inspect
            recent Background Jobs in Libraries to reconcile them.
          </span>
          <button
            type="button"
            className="btn btn-ghost btn-sm"
            onClick={handleOpenLibraries}
          >
            Open Libraries &amp; Jobs
          </button>
        </div>
      )}

      {error && (
        <div className="alert alert-err diag-error-banner" role="alert">
          <span>{error}</span>
          <button
            type="button"
            className="btn btn-ghost btn-sm"
            onClick={() => void loadDiagnostics({ silent: false })}
          >
            Retry
          </button>
        </div>
      )}

      <div className="panel" role="tabpanel" aria-label={activeTabMeta.label}>
        <div className="panel-header">
          <div>
            <h2 className="panel-title">{activeTabMeta.label}</h2>
            <p className="panel-subtitle">
              {totalCount > 0
                ? `${totalCount} matching record(s) in current filter`
                : 'No matching issues in current filter'}
            </p>
          </div>

          {showBatchReprobeBar && libraries.length > 0 && (
            <div className="diag-batch-bar">
              {parsedLibraryId === undefined && (
                <label className="inline-select-label" htmlFor="diag-batch-library">
                  <span>Target library</span>
                  <select
                    id="diag-batch-library"
                    className="compact-select"
                    value={batchLibraryId}
                    onChange={(e) => setBatchLibraryId(e.target.value)}
                  >
                    {libraries.map((lib) => (
                      <option key={lib.id} value={String(lib.id)}>
                        {lib.name}
                      </option>
                    ))}
                  </select>
                </label>
              )}
              <button
                type="button"
                className="btn btn-primary btn-sm"
                disabled={!effectiveBatchLibrary || batchReprobing}
                onClick={handleRequestBatchReprobe}
              >
                {category === 'probe_failed' ? 'Re-probe All Failed' : 'Re-probe All Pending'}
              </button>
              {category === 'probe_failed' && (
                <button
                  type="button"
                  className="btn btn-ghost btn-sm"
                  onClick={handleOpenLibraries}
                >
                  Background Jobs
                </button>
              )}
            </div>
          )}
        </div>

        {initialLoading && !report ? (
          <div className="empty-state">Loading media health diagnostics...</div>
        ) : category === 'duplicates' ? (
          report && report.duplicates.length > 0 ? (
            <div className="diag-dup-list">
              {report.duplicates.map((group) => {
                const groupKey = duplicateGroupKey(group);
                const targetId = getGroupTargetId(group);
                const sourceIds = group.items
                  .filter((item) => item.item_id !== targetId)
                  .map((item) => item.item_id);
                return (
                  <article key={groupKey} className="diag-dup-card">
                    <div className="diag-dup-header">
                      <div className="tag-row">
                        <span
                          className={`badge ${
                            group.match_type === 'external_id' ? 'badge-acc' : 'badge-warn'
                          }`}
                        >
                          {group.match_type === 'external_id' ? 'External ID' : 'Title + Year'}
                        </span>
                        <code className="diag-match-key">{group.match_key}</code>
                      </div>
                      <div className="tag-row">
                        <span className="badge badge-neutral">{group.library_name}</span>
                        <span className="badge badge-neutral">{group.kind}</span>
                      </div>
                    </div>

                    <div className="diag-dup-items">
                      {group.items.map((item) => {
                        const isTarget = item.item_id === targetId;
                        return (
                          <div
                            key={item.item_id}
                            className={`diag-dup-item${isTarget ? ' is-target' : ''}`}
                          >
                            <label className="diag-dup-radio">
                              <input
                                type="radio"
                                name={`dup-target-${groupKey}`}
                                checked={isTarget}
                                onChange={() =>
                                  setSelectedTargets((prev) => ({
                                    ...prev,
                                    [groupKey]: item.item_id,
                                  }))
                                }
                              />
                              <span className="diag-dup-radio-label">
                                {isTarget ? 'Keep (Target)' : 'Merge'}
                              </span>
                            </label>

                            <div className="diag-dup-item-body">
                              <div className="diag-dup-item-title">
                                <span className="muted-mono">#{item.item_id}</span>
                                <strong>{item.title}</strong>
                                {item.release_year ? (
                                  <span className="muted-mono">({item.release_year})</span>
                                ) : null}
                                <span className="badge badge-neutral">
                                  {item.version_count} ver · {item.asset_count} asset
                                </span>
                                <span
                                  className={`badge ${
                                    item.has_poster ? 'badge-ok' : 'badge-warn'
                                  }`}
                                >
                                  {item.has_poster ? 'Poster' : 'No poster'}
                                </span>
                              </div>
                              {item.rel_path && (
                                <div className="muted-mono diag-path-text">{item.rel_path}</div>
                              )}
                            </div>

                            <a
                              href={formatAdminHash('metadata', item.item_id)}
                              className="item-link diag-dup-inspect"
                              onClick={(e) => {
                                e.preventDefault();
                                onOpenMetadata(item.item_id);
                              }}
                            >
                              Metadata
                            </a>
                          </div>
                        );
                      })}
                    </div>

                    <div className="diag-dup-footer">
                      <span className="muted-mono">
                        Target: #{targetId} · Sources:{' '}
                        {sourceIds.map((id) => `#${id}`).join(', ') || 'none'}
                      </span>
                      <button
                        type="button"
                        className="btn btn-danger btn-sm"
                        disabled={sourceIds.length === 0 || merging}
                        onClick={() => handleRequestMergeGroup(group)}
                      >
                        Merge into Target
                      </button>
                    </div>
                  </article>
                );
              })}
            </div>
          ) : (
            <div className="empty-state diag-empty-healthy">{activeTabMeta.emptyMessage}</div>
          )
        ) : report && report.items.length > 0 ? (
          <div className="table-wrap">
            {(category === 'unmatched' || category === 'missing_artwork') && (
              <table className="data-table">
                <thead>
                  <tr>
                    <th>Title</th>
                    <th>Path</th>
                    <th>Metadata Signals</th>
                    <th>Actions</th>
                  </tr>
                </thead>
                <tbody>
                  {report.items.map((entry, idx) => {
                    const rowKey = `meta-${entry.item_id ?? idx}-${entry.asset_id ?? idx}`;
                    const scrapeBusy = busyActionKeys.has(`rescrape:${entry.item_id}`);
                    return (
                      <tr key={rowKey}>
                        <td>
                          <div className="diag-title-cell">
                            <div className="diag-title-main">
                              <strong>{entry.title || `Item #${entry.item_id ?? '?'}`}</strong>
                              {entry.release_year ? (
                                <span className="muted-mono"> ({entry.release_year})</span>
                              ) : null}
                            </div>
                            <div className="tag-row">
                              {entry.kind && (
                                <span className="badge badge-neutral">{entry.kind}</span>
                              )}
                              <span className="badge badge-acc">{entry.library_name}</span>
                            </div>
                          </div>
                        </td>
                        <td className="mono diag-path-cell">{entry.rel_path || '—'}</td>
                        <td>
                          <div className="tag-row">
                            <span
                              className={`badge ${
                                entry.external_id_count > 0 ? 'badge-ok' : 'badge-warn'
                              }`}
                            >
                              {entry.external_id_count} ext ID{entry.external_id_count === 1 ? '' : 's'}
                            </span>
                            <span
                              className={`badge ${entry.has_poster ? 'badge-ok' : 'badge-warn'}`}
                            >
                              {entry.has_poster ? 'Poster' : 'No poster'}
                            </span>
                            <span
                              className={`badge ${
                                entry.has_overview ? 'badge-ok' : 'badge-neutral'
                              }`}
                            >
                              {entry.has_overview ? 'Overview' : 'No overview'}
                            </span>
                            {entry.issues.map((issue) => (
                              <span key={issue} className="badge badge-err">
                                {formatIssueLabel(issue)}
                              </span>
                            ))}
                          </div>
                        </td>
                        <td>
                          <div className="action-row">
                            <button
                              type="button"
                              className="btn btn-primary btn-sm"
                              disabled={!entry.item_id || entry.item_id <= 0}
                              onClick={() => entry.item_id && onOpenMetadata(entry.item_id)}
                            >
                              Identify
                            </button>
                            <button
                              type="button"
                              className="btn btn-ghost btn-sm"
                              disabled={!entry.item_id || entry.item_id <= 0 || scrapeBusy}
                              onClick={() => void handleAutoScrape(entry)}
                            >
                              {scrapeBusy ? 'Queuing...' : 'Auto-Scrape'}
                            </button>
                          </div>
                        </td>
                      </tr>
                    );
                  })}
                </tbody>
              </table>
            )}

            {(category === 'probe_failed' || category === 'probe_pending') && (
              <table className="data-table">
                <thead>
                  <tr>
                    <th>Item</th>
                    <th>Library</th>
                    <th>File Path</th>
                    <th>{category === 'probe_failed' ? 'Probe State & Failure Details' : 'Probe State'}</th>
                    <th>Actions</th>
                  </tr>
                </thead>
                <tbody>
                  {report.items.map((entry, idx) => {
                    const rowKey = `probe-${entry.asset_id ?? idx}-${entry.item_id ?? idx}`;
                    const reprobeBusy = busyActionKeys.has(`reprobe:${entry.asset_id}`);
                    const stateText =
                      entry.probe_source ||
                      (category === 'probe_failed' ? 'failed' : 'pending');
                    return (
                      <tr key={rowKey}>
                        <td>
                          <div className="diag-title-cell">
                            {renderItemAnchor(entry.item_id, entry.title)}
                            {entry.asset_id ? (
                              <span className="muted-mono">asset #{entry.asset_id}</span>
                            ) : null}
                          </div>
                        </td>
                        <td>
                          <span className="badge badge-acc">{entry.library_name}</span>
                        </td>
                        <td className="diag-path-cell">
                          <div className="mono diag-path-text">{entry.rel_path || '—'}</div>
                          {entry.file_size !== undefined && entry.file_size > 0 && (
                            <div className="muted-mono">{formatBytes(entry.file_size)}</div>
                          )}
                        </td>
                        <td>
                          <div className="diag-title-cell">
                            <div className="tag-row">
                              <span className={`badge ${probeStateBadgeClass(stateText)}`}>
                                {stateText}
                              </span>
                              {entry.status && entry.status !== 'active' && (
                                <span className="badge badge-neutral">{entry.status}</span>
                              )}
                              {entry.issues.map((issue) => (
                                <span key={issue} className="badge badge-err">
                                  {formatIssueLabel(issue)}
                                </span>
                              ))}
                            </div>
                            {category === 'probe_failed' && (
                              <span className="muted-mono">
                                {entry.issues.length > 0
                                  ? 'Check Background Jobs in Libraries for full probe stderr.'
                                  : 'Probe failed — inspect Background Jobs in Libraries for error logs.'}
                              </span>
                            )}
                          </div>
                        </td>
                        <td>
                          <div className="action-row">
                            <button
                              type="button"
                              className="btn btn-primary btn-sm"
                              disabled={!entry.asset_id || entry.asset_id <= 0 || reprobeBusy}
                              onClick={() => void handleReprobeAsset(entry)}
                            >
                              {reprobeBusy ? 'Queuing...' : 'Re-probe'}
                            </button>
                            {category === 'probe_failed' && (
                              <a
                                href="#/libraries"
                                className="btn btn-ghost btn-sm"
                                onClick={(e) => {
                                  e.preventDefault();
                                  handleOpenLibraries();
                                }}
                              >
                                View Jobs
                              </a>
                            )}
                          </div>
                        </td>
                      </tr>
                    );
                  })}
                </tbody>
              </table>
            )}

            {category === 'missing_files' && (
              <table className="data-table">
                <thead>
                  <tr>
                    <th>Item</th>
                    <th>Library</th>
                    <th>Missing Path</th>
                    <th>Last Seen</th>
                    <th>Actions</th>
                  </tr>
                </thead>
                <tbody>
                  {report.items.map((entry, idx) => {
                    const rowKey = `missing-${entry.asset_id ?? idx}-${entry.rel_path ?? idx}`;
                    const rescanKey = `rescan:${entry.library_id}:${entry.asset_id ?? entry.rel_path ?? ''}`;
                    const rescanBusy = busyActionKeys.has(rescanKey);
                    const isRootLevel = parentDirPrefix(entry.rel_path ?? '') === '';
                    return (
                      <tr key={rowKey}>
                        <td>
                          <div className="diag-title-cell">
                            {renderItemAnchor(entry.item_id, entry.title)}
                            {entry.asset_id ? (
                              <span className="muted-mono">asset #{entry.asset_id}</span>
                            ) : null}
                          </div>
                        </td>
                        <td>
                          <span className="badge badge-acc">{entry.library_name}</span>
                        </td>
                        <td className="mono diag-path-cell">{entry.rel_path || '—'}</td>
                        <td className="muted-mono">{formatLastSeen(entry.updated_at)}</td>
                        <td>
                          <div className="action-row">
                            <button
                              type="button"
                              className="btn btn-primary btn-sm"
                              disabled={rescanBusy}
                              onClick={() => handleRequestRescan(entry)}
                            >
                              {rescanBusy
                                ? 'Scanning...'
                                : isRootLevel
                                  ? 'Rescan Library'
                                  : 'Rescan Folder'}
                            </button>
                            {entry.item_id && entry.item_id > 0 ? (
                              <button
                                type="button"
                                className="btn btn-ghost btn-sm"
                                onClick={() => onOpenMetadata(entry.item_id!)}
                              >
                                Metadata
                              </button>
                            ) : null}
                          </div>
                        </td>
                      </tr>
                    );
                  })}
                </tbody>
              </table>
            )}
          </div>
        ) : (
          <div className="empty-state diag-empty-healthy">{activeTabMeta.emptyMessage}</div>
        )}

        {showPagination && (
          <div className="diag-pagination">
            <span className="muted-mono">
              Showing {rangeStart}–{rangeEnd} of {totalCount}
            </span>
            <div className="action-row">
              <button
                type="button"
                className="btn btn-ghost btn-sm"
                disabled={!hasPrevPage || refreshBusy}
                onClick={() => setOffset((prev) => Math.max(0, prev - pageLimit))}
              >
                Previous
              </button>
              <button
                type="button"
                className="btn btn-ghost btn-sm"
                disabled={!hasNextPage || refreshBusy}
                onClick={() => setOffset((prev) => prev + pageLimit)}
              >
                Next
              </button>
            </div>
          </div>
        )}
      </div>

      <ConfirmDialog
        open={pendingBatchReprobe !== null}
        title={
          pendingBatchReprobe?.scope === 'failed'
            ? `Re-probe All Failed Assets in "${pendingBatchReprobe?.libraryName ?? ''}"`
            : `Re-probe All Pending Assets in "${pendingBatchReprobe?.libraryName ?? ''}"`
        }
        description={
          pendingBatchReprobe ? (
            <p style={{ margin: 0 }}>
              Reset matching <strong>{pendingBatchReprobe.scope}</strong> active assets in library{' '}
              <strong>{pendingBatchReprobe.libraryName}</strong> (#{pendingBatchReprobe.libraryId})
              and enqueue background Rust probe and index build jobs?
            </p>
          ) : null
        }
        confirmLabel={
          pendingBatchReprobe?.scope === 'failed'
            ? 'Confirm Re-probe Failed'
            : 'Confirm Re-probe Pending'
        }
        variant="primary"
        busy={batchReprobing}
        onConfirm={() => void handleConfirmBatchReprobe()}
        onCancel={() => setPendingBatchReprobe(null)}
      />

      <ConfirmDialog
        open={pendingRootRescan !== null}
        title={
          pendingRootRescan
            ? `Force Full Rescan of Library "${pendingRootRescan.library_name}"?`
            : 'Force Full Library Rescan?'
        }
        description={
          pendingRootRescan ? (
            <p style={{ margin: 0 }}>
              <code>{pendingRootRescan.rel_path || '(library root)'}</code> sits at the root of{' '}
              <strong>{pendingRootRescan.library_name}</strong> (no parent subfolder prefix).
              Confirming will enqueue a <strong>forced full-library scan</strong> across the entire
              library.
            </p>
          ) : null
        }
        confirmLabel="Rescan Full Library"
        variant="danger"
        busy={
          pendingRootRescan !== null &&
          busyActionKeys.has(
            `rescan:${pendingRootRescan.library_id}:${pendingRootRescan.asset_id ?? pendingRootRescan.rel_path ?? ''}`,
          )
        }
        onConfirm={() => {
          if (pendingRootRescan) {
            void executeRescanEntry(pendingRootRescan);
          }
        }}
        onCancel={() => setPendingRootRescan(null)}
      />

      <ConfirmDialog
        open={pendingMerge !== null}
        title={
          pendingMerge
            ? `Merge Duplicate Group into #${pendingMerge.targetItem.item_id}`
            : 'Merge Duplicate Items'
        }
        description={
          pendingMerge ? (
            <>
              <p style={{ margin: '0 0 8px' }}>
                Keep <strong>{pendingMerge.targetItem.title}</strong> (
                <code>#{pendingMerge.targetItem.item_id}</code>) and losslessly merge{' '}
                <strong>{pendingMerge.sourceItems.length}</strong> duplicate item(s):{' '}
                {pendingMerge.sourceItems.map((s) => `#${s.item_id} (${s.title})`).join(', ')}.
              </p>
              <p style={{ margin: 0 }}>
                All media versions, playstates, collections, and external IDs from the merged items
                will be moved into the target item.
              </p>
            </>
          ) : null
        }
        confirmLabel="Confirm Merge"
        variant="danger"
        busy={merging}
        onConfirm={() => void handleConfirmMerge()}
        onCancel={() => setPendingMerge(null)}
      />
    </section>
  );
}
