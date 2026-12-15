import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { AdminApiError } from '../api/adminClient';
import { parentDirPrefix } from '../lib/presets';
import type {
  AdminClient,
  LibrarySummary,
  MediaDiagnosticEntry,
  MediaDiagnosticsCategory,
  MediaDiagnosticsReport,
  MediaDuplicateGroup,
  ReprobeLibraryScope,
} from '../api/adminClient';
import { useToast } from '../components/ToastStack';
import type { AdminRealtimeStatus } from '../lib/events';
import { DiagnosticsConfirmDialogs } from './diagnostics/DiagnosticsConfirmDialogs';
import { DiagnosticsDuplicatesList } from './diagnostics/DiagnosticsDuplicatesList';
import { DiagnosticsFiltersPanel } from './diagnostics/DiagnosticsFiltersPanel';
import { DiagnosticsMetadataTable } from './diagnostics/DiagnosticsMetadataTable';
import { DiagnosticsMissingFilesTable } from './diagnostics/DiagnosticsMissingFilesTable';
import { DiagnosticsProbeTable } from './diagnostics/DiagnosticsProbeTable';
import {
  CATEGORY_TABS,
  collectSelectableItemIds,
  computePagination,
  duplicateGroupKey,
  EMPTY_SUMMARY,
  formatBatchRescrapeSummary,
  indexFailedProbeJobsByAsset,
  PAGE_LIMIT,
  parsePositiveIntFilter,
  rescanActionKey,
  resolveDuplicateTargetId,
} from './diagnostics/diagnosticsHelpers';
import type {
  FailedProbeJobInfo,
  PendingBatchReprobe,
  PendingMergeConfirm,
} from './diagnostics/diagnosticsHelpers';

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
  const [selectedItemIds, setSelectedItemIds] = useState<ReadonlySet<number>>(() => new Set());
  const [batchRescraping, setBatchRescraping] = useState(false);
  const [batchRescrapeProgress, setBatchRescrapeProgress] = useState<{
    done: number;
    total: number;
  } | null>(null);
  const [failedProbeJobs, setFailedProbeJobs] = useState<ReadonlyMap<number, FailedProbeJobInfo>>(
    () => new Map(),
  );
  const [orphanNoticeDismissed, setOrphanNoticeDismissed] = useState(false);
  const [selectedTargets, setSelectedTargets] = useState<Record<string, number>>({});
  const [pendingBatchReprobe, setPendingBatchReprobe] = useState<PendingBatchReprobe | null>(null);
  const [batchReprobing, setBatchReprobing] = useState(false);
  const [pendingMerge, setPendingMerge] = useState<PendingMergeConfirm | null>(null);
  const [merging, setMerging] = useState(false);
  const [pendingRootRescan, setPendingRootRescan] = useState<MediaDiagnosticEntry | null>(null);

  const hasLoadedRef = useRef(false);
  const requestSeqRef = useRef(0);
  const mountedRef = useRef(true);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);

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

  const parsedLibraryId = useMemo(() => parsePositiveIntFilter(libraryFilter), [libraryFilter]);

  // Reset batch selection whenever tab, page, or filter changes.
  useEffect(() => {
    setSelectedItemIds(new Set());
  }, [category, parsedLibraryId, kindFilter, debouncedQuery, offset]);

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
        const diagPromise = client.getMediaDiagnostics({
          libraryId: parsedLibraryId,
          category,
          kind: kindFilter || undefined,
          q: debouncedQuery || undefined,
          limit: PAGE_LIMIT,
          offset,
        });
        const jobsPromise =
          category === 'probe_failed'
            ? client.listJobs({ state: 'failed', limit: 200 })
            : Promise.resolve(null);

        const [diagSettled, jobsSettled] = await Promise.allSettled([diagPromise, jobsPromise]);
        if (reqId !== requestSeqRef.current) {
          return;
        }

        if (
          (diagSettled.status === 'rejected' &&
            diagSettled.reason instanceof AdminApiError &&
            diagSettled.reason.status === 401) ||
          (jobsSettled.status === 'rejected' &&
            jobsSettled.reason instanceof AdminApiError &&
            jobsSettled.reason.status === 401)
        ) {
          onUnauthorized();
          return;
        }

        if (jobsSettled.status === 'fulfilled' && jobsSettled.value !== null) {
          setFailedProbeJobs(indexFailedProbeJobsByAsset(jobsSettled.value.jobs ?? []));
        }

        if (diagSettled.status === 'rejected') {
          throw diagSettled.reason;
        }

        const res = diagSettled.value;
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

  useEffect(() => {
    if (summary.orphan_assets === 0) {
      setOrphanNoticeDismissed(false);
    }
  }, [summary.orphan_assets]);

  const showBatchRescrapeBar = category === 'unmatched' || category === 'missing_artwork';

  const pageSelectableIds = useMemo(
    () => (showBatchRescrapeBar ? collectSelectableItemIds(report?.items ?? []) : []),
    [showBatchRescrapeBar, report],
  );

  const selectedOnPageIds = useMemo(
    () => pageSelectableIds.filter((id) => selectedItemIds.has(id)),
    [pageSelectableIds, selectedItemIds],
  );

  const allPageSelected =
    pageSelectableIds.length > 0 && selectedOnPageIds.length === pageSelectableIds.length;

  // Resolve target library for contextual batch re-probe bar
  const effectiveBatchLibraryId = useMemo(
    () => parsedLibraryId ?? parsePositiveIntFilter(batchLibraryId),
    [parsedLibraryId, batchLibraryId],
  );

  const effectiveBatchLibrary = useMemo(
    () => libraries.find((l) => l.id === effectiveBatchLibraryId) ?? null,
    [libraries, effectiveBatchLibraryId],
  );

  function handleToggleSelectItem(itemId: number) {
    setSelectedItemIds((prev) => {
      const next = new Set(prev);
      if (next.has(itemId)) {
        next.delete(itemId);
      } else {
        next.add(itemId);
      }
      return next;
    });
  }

  function handleSelectAllOnPage() {
    setSelectedItemIds(new Set(pageSelectableIds));
  }

  function handleClearSelection() {
    setSelectedItemIds(new Set());
  }

  function handleToggleSelectPage() {
    if (allPageSelected) {
      handleClearSelection();
    } else {
      handleSelectAllOnPage();
    }
  }

  async function handleBatchRescrape() {
    const ids = [...selectedOnPageIds];
    if (ids.length === 0 || batchRescraping) {
      return;
    }
    setBatchRescraping(true);
    setBatchRescrapeProgress({ done: 0, total: ids.length });

    let queued = 0;
    let failed = 0;
    let done = 0;
    let unauthorized = false;
    let nextIdx = 0;
    const concurrency = Math.min(4, ids.length);

    const runWorker = async () => {
      while (nextIdx < ids.length && !unauthorized && mountedRef.current) {
        const id = ids[nextIdx++];
        try {
          await client.rescrapeItem(id);
          queued += 1;
        } catch (err: unknown) {
          if (err instanceof AdminApiError && err.status === 401) {
            unauthorized = true;
            onUnauthorized();
            return;
          }
          failed += 1;
        } finally {
          done += 1;
          if (mountedRef.current) {
            setBatchRescrapeProgress({ done, total: ids.length });
          }
        }
      }
    };

    try {
      await Promise.all(Array.from({ length: concurrency }, () => runWorker()));
      if (!mountedRef.current || unauthorized) {
        return;
      }
      const outcome = formatBatchRescrapeSummary(queued, failed);
      pushToast(outcome.tone, outcome.message);
      setSelectedItemIds(new Set());
      void loadDiagnostics({ silent: true });
    } finally {
      if (mountedRef.current) {
        setBatchRescraping(false);
        setBatchRescrapeProgress(null);
      }
    }
  }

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

  async function handleReimportSidecars(entry: MediaDiagnosticEntry) {
    if (!entry.item_id || entry.item_id <= 0) {
      return;
    }
    const key = `sidecar:${entry.item_id}`;
    markBusy(key);
    try {
      const res = await client.reimportItemSidecars(entry.item_id);
      const label = entry.title ? `"${entry.title}"` : `item #${entry.item_id}`;
      pushToast('ok', `Queued local sidecar import job #${res.job_id} for ${label}.`);
      void loadDiagnostics({ silent: true });
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      pushToast('err', err instanceof Error ? err.message : 'Failed to enqueue local sidecar import.');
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
    const key = rescanActionKey(entry);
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

  function handleRequestMergeGroup(group: MediaDuplicateGroup) {
    const key = duplicateGroupKey(group);
    const targetId = resolveDuplicateTargetId(group, selectedTargets);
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

  const totalCount = report?.total ?? 0;
  const currentCount =
    category === 'duplicates' ? (report?.duplicates.length ?? 0) : (report?.items.length ?? 0);
  const { pageLimit, rangeStart, rangeEnd, showPagination, hasPrevPage, hasNextPage } =
    computePagination(totalCount, report?.limit, currentCount, offset);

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
            <button
              type="button"
              className="badge badge-warn badge-interactive"
              title="Active assets not attached to any media version — click for remediation guidance"
              onClick={() => setOrphanNoticeDismissed(false)}
            >
              Orphan Assets: {summary.orphan_assets}
            </button>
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

      <DiagnosticsFiltersPanel
        libraries={libraries}
        libraryFilter={libraryFilter}
        kindFilter={kindFilter}
        searchInput={searchInput}
        category={category}
        summary={summary}
        onLibraryChange={handleLibraryChange}
        onKindChange={handleKindChange}
        onSearchInputChange={setSearchInput}
        onSelectCategory={handleSelectCategory}
      />

      {summary.orphan_assets > 0 && !orphanNoticeDismissed && (
        <div className="alert alert-warn diag-error-banner" role="status">
          <span>
            <strong>{summary.orphan_assets} orphan asset(s):</strong> active media files not
            attached to any catalog version (usually from an interrupted scan or moved files).
            Re-scan the affected library or verify missing files to reconcile them.
          </span>
          <div className="action-row">
            <button
              type="button"
              className="btn btn-ghost btn-sm"
              onClick={handleOpenLibraries}
            >
              Re-scan in Libraries
            </button>
            {summary.missing_assets > 0 && category !== 'missing_files' && (
              <button
                type="button"
                className="btn btn-ghost btn-sm"
                onClick={() => handleSelectCategory('missing_files')}
              >
                Verify Missing Files
              </button>
            )}
            <button
              type="button"
              className="btn btn-ghost btn-sm"
              aria-label="Dismiss orphan assets notice"
              onClick={() => setOrphanNoticeDismissed(true)}
            >
              Dismiss
            </button>
          </div>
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

          {showBatchRescrapeBar && pageSelectableIds.length > 0 && (
            <div className="diag-batch-bar">
              <button
                type="button"
                className="btn btn-primary btn-sm"
                disabled={selectedOnPageIds.length === 0 || batchRescraping}
                onClick={() => void handleBatchRescrape()}
              >
                {batchRescraping && batchRescrapeProgress
                  ? `Rescraping ${batchRescrapeProgress.done}/${batchRescrapeProgress.total}...`
                  : `Batch Rescrape Selected (${selectedOnPageIds.length})`}
              </button>
              <button
                type="button"
                className="btn btn-ghost btn-sm"
                disabled={allPageSelected || batchRescraping}
                onClick={handleSelectAllOnPage}
              >
                Select all on page
              </button>
              <button
                type="button"
                className="btn btn-ghost btn-sm"
                disabled={selectedOnPageIds.length === 0 || batchRescraping}
                onClick={handleClearSelection}
              >
                Clear selection
              </button>
            </div>
          )}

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
            <DiagnosticsDuplicatesList
              duplicates={report.duplicates}
              selectedTargets={selectedTargets}
              merging={merging}
              onSelectTarget={(groupKey, itemId) =>
                setSelectedTargets((prev) => ({ ...prev, [groupKey]: itemId }))
              }
              onOpenMetadata={onOpenMetadata}
              onRequestMergeGroup={handleRequestMergeGroup}
            />
          ) : (
            <div className="empty-state diag-empty-healthy">{activeTabMeta.emptyMessage}</div>
          )
        ) : report && report.items.length > 0 ? (
          <div className="table-wrap">
            {(category === 'unmatched' || category === 'missing_artwork') && (
              <DiagnosticsMetadataTable
                items={report.items}
                busyActionKeys={busyActionKeys}
                selectedItemIds={selectedItemIds}
                batchBusy={batchRescraping}
                onToggleSelectItem={handleToggleSelectItem}
                onToggleSelectPage={handleToggleSelectPage}
                onOpenMetadata={onOpenMetadata}
                onAutoScrape={(entry) => void handleAutoScrape(entry)}
                onReimportSidecars={(entry) => void handleReimportSidecars(entry)}
              />
            )}

            {(category === 'probe_failed' || category === 'probe_pending') && (
              <DiagnosticsProbeTable
                category={category}
                items={report.items}
                busyActionKeys={busyActionKeys}
                failedProbeJobs={failedProbeJobs}
                onOpenMetadata={onOpenMetadata}
                onReprobeAsset={(entry) => void handleReprobeAsset(entry)}
                onOpenLibraries={handleOpenLibraries}
              />
            )}

            {category === 'missing_files' && (
              <DiagnosticsMissingFilesTable
                items={report.items}
                busyActionKeys={busyActionKeys}
                onOpenMetadata={onOpenMetadata}
                onRequestRescan={handleRequestRescan}
              />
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

      <DiagnosticsConfirmDialogs
        pendingBatchReprobe={pendingBatchReprobe}
        batchReprobing={batchReprobing}
        onConfirmBatchReprobe={() => void handleConfirmBatchReprobe()}
        onCancelBatchReprobe={() => setPendingBatchReprobe(null)}
        pendingRootRescan={pendingRootRescan}
        busyActionKeys={busyActionKeys}
        onConfirmRootRescan={(entry) => void executeRescanEntry(entry)}
        onCancelRootRescan={() => setPendingRootRescan(null)}
        pendingMerge={pendingMerge}
        merging={merging}
        onConfirmMerge={() => void handleConfirmMerge()}
        onCancelMerge={() => setPendingMerge(null)}
      />
    </section>
  );
}
