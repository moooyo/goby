import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { ConfirmDialog, type ConfirmDialogSpec } from '@goby/shared/ConfirmDialog';
import { useQuery, useQueryCache } from '@goby/shared/queryCache';
import type { RealtimeStatus } from '@goby/shared/realtimeEvents';
import { parentDirPrefix } from '../lib/presets';
import type {
  AdminClient,
  MediaDiagnosticEntry,
  MediaDiagnosticsCategory,
  MediaDuplicateGroup,
  ReprobeLibraryScope,
} from '../api/adminClient';
import { useToast } from '../components/ToastStack';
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

export interface DiagnosticsPageProps {
  client: AdminClient;
  initialCategory?: MediaDiagnosticsCategory;
  onCategoryChange?: (category: MediaDiagnosticsCategory) => void;
  onOpenLibraries?: () => void;
  realtimeStatus?: RealtimeStatus;
  onOpenMetadata: (itemId: number) => void;
}

export function DiagnosticsPage({
  client,
  initialCategory,
  onCategoryChange,
  onOpenLibraries,
  realtimeStatus = 'disconnected',
  onOpenMetadata,
}: DiagnosticsPageProps) {
  const queryCache = useQueryCache();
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

  // Action & confirmation state (per-row Set prevents concurrent actions clearing each other's lock)
  const [batchLibraryId, setBatchLibraryId] = useState<string>('');
  const [busyActionKeys, setBusyActionKeys] = useState<ReadonlySet<string>>(() => new Set());
  const [selectedItemIds, setSelectedItemIds] = useState<ReadonlySet<number>>(() => new Set());
  const [batchRescraping, setBatchRescraping] = useState(false);
  const [batchRescrapeProgress, setBatchRescrapeProgress] = useState<{
    done: number;
    total: number;
  } | null>(null);
  const [orphanNoticeDismissed, setOrphanNoticeDismissed] = useState(false);
  const [selectedTargets, setSelectedTargets] = useState<Record<string, number>>({});
  const [pendingConfirm, setPendingConfirm] = useState<ConfirmDialogSpec | null>(null);
  const [batchReprobing, setBatchReprobing] = useState(false);
  const [merging, setMerging] = useState(false);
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
    return () => window.clearTimeout(timer);
  }, [searchInput]);

  // Shared cached libraries query
  const librariesQuery = useQuery('libraries', (signal) => client.listLibraries(signal), {
    staleTimeMs: 30_000,
  });
  const libraries = librariesQuery.data?.libraries ?? [];

  useEffect(() => {
    setBatchLibraryId((prev) => {
      if (prev && libraries.some((l) => String(l.id) === prev)) {
        return prev;
      }
      return libraries.length > 0 ? String(libraries[0].id) : '';
    });
  }, [libraries]);

  const parsedLibraryId = useMemo(() => parsePositiveIntFilter(libraryFilter), [libraryFilter]);

  // Reset batch selection whenever tab, page, or filter changes.
  useEffect(() => {
    setSelectedItemIds(new Set());
  }, [category, parsedLibraryId, kindFilter, debouncedQuery, offset]);

  const pollIntervalMs = realtimeStatus === 'connected' ? undefined : 10_000;

  const diagQueryKey = useMemo(
    () => ['diagnostics', 'report', parsedLibraryId, category, kindFilter, debouncedQuery, offset] as const,
    [parsedLibraryId, category, kindFilter, debouncedQuery, offset],
  );

  const diagQuery = useQuery(
    diagQueryKey,
    (signal) =>
      client.getMediaDiagnostics(
        {
          libraryId: parsedLibraryId,
          category,
          kind: kindFilter || undefined,
          q: debouncedQuery || undefined,
          limit: PAGE_LIMIT,
          offset,
        },
        signal,
      ),
    { staleTimeMs: 10_000, pollIntervalMs, keepPreviousData: true },
  );

  const failedProbeJobsQuery = useQuery(
    category === 'probe_failed' ? (['jobs', 'failed-probes'] as const) : null,
    (signal) => client.listJobs({ state: 'failed', limit: 200 }, signal),
    { staleTimeMs: 10_000, pollIntervalMs },
  );

  const report = diagQuery.data ?? null;
  const failedProbeJobs = useMemo(
    () => indexFailedProbeJobsByAsset(failedProbeJobsQuery.data?.jobs ?? []),
    [failedProbeJobsQuery.data],
  );
  const initialLoading = diagQuery.isLoading;
  const refreshBusy = initialLoading || diagQuery.isRefreshing;
  const error = diagQuery.error?.message ?? null;
  const refreshedAt =
    diagQuery.updatedAt > 0 ? new Date(diagQuery.updatedAt).toLocaleTimeString() : null;

  const handleRefresh = useCallback(async () => {
    await Promise.all([
      diagQuery.refetch(),
      category === 'probe_failed' ? failedProbeJobsQuery.refetch() : Promise.resolve(undefined),
    ]);
  }, [diagQuery.refetch, failedProbeJobsQuery.refetch, category]);

  const summary = report?.summary ?? EMPTY_SUMMARY;
  const activeTabMeta = CATEGORY_TABS.find((t) => t.id === category) ?? CATEGORY_TABS[0];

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
    let nextIdx = 0;
    const concurrency = Math.min(4, ids.length);

    const runWorker = async () => {
      while (nextIdx < ids.length && mountedRef.current) {
        const id = ids[nextIdx++];
        try {
          await client.rescrapeItem(id);
          queued += 1;
        } catch {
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
      if (!mountedRef.current) {
        return;
      }
      const outcome = formatBatchRescrapeSummary(queued, failed);
      pushToast(outcome.tone, outcome.message);
      setSelectedItemIds(new Set());
      queryCache.invalidateMany(['diagnostics', 'jobs']);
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
      queryCache.invalidateMany(['diagnostics', 'jobs']);
    } catch (err: unknown) {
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
      queryCache.invalidateMany(['diagnostics', 'jobs']);
    } catch (err: unknown) {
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
      queryCache.invalidateMany(['diagnostics', 'jobs']);
    } catch (err: unknown) {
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
      const res = await client.enqueueLibraryScan(entry.library_id, {
        force: true,
        prefix: prefix || undefined,
      });
      pushToast(
        'ok',
        prefix
          ? `Queued folder rescan job #${res.job_id} for "${prefix}".`
          : `Queued full library rescan job #${res.job_id} for "${entry.library_name}".`,
      );
      setPendingConfirm(null);
      queryCache.invalidateMany(['diagnostics', 'jobs']);
    } catch (err: unknown) {
      pushToast('err', err instanceof Error ? err.message : 'Failed to enqueue folder rescan.');
      setPendingConfirm(null);
    } finally {
      clearBusy(key);
    }
  }

  function handleRequestRescan(entry: MediaDiagnosticEntry) {
    const prefix = parentDirPrefix(entry.rel_path ?? '');
    if (!prefix) {
      setPendingConfirm({
        title: `Force Full Rescan of Library "${entry.library_name}"?`,
        description: (
          <p style={{ margin: 0 }}>
            <code>{entry.rel_path || '(library root)'}</code> sits at the root of{' '}
            <strong>{entry.library_name}</strong> (no parent subfolder prefix). Confirming will
            enqueue a <strong>forced full-library scan</strong> across the entire library.
          </p>
        ),
        confirmLabel: 'Rescan Full Library',
        variant: 'danger',
        onConfirm: () => void executeRescanEntry(entry),
      });
      return;
    }
    void executeRescanEntry(entry);
  }

  async function executeBatchReprobe(libraryId: number, libraryName: string, scope: ReprobeLibraryScope) {
    setBatchReprobing(true);
    try {
      const res = await client.reprobeLibrary(libraryId, { scope });
      pushToast(
        'ok',
        `Queued ${res.jobs_enqueued} re-probe job(s) across ${res.matched_assets} ${res.scope} asset(s) in "${libraryName}".`,
      );
      setPendingConfirm(null);
      queryCache.invalidateMany(['diagnostics', 'jobs']);
    } catch (err: unknown) {
      pushToast('err', err instanceof Error ? err.message : 'Failed to enqueue batch re-probe.');
      setPendingConfirm(null);
    } finally {
      setBatchReprobing(false);
    }
  }

  function handleRequestBatchReprobe() {
    if (!effectiveBatchLibrary) {
      return;
    }
    const { id: libraryId, name: libraryName } = effectiveBatchLibrary;
    const scope: ReprobeLibraryScope = category === 'probe_failed' ? 'failed' : 'pending';
    setPendingConfirm({
      title:
        scope === 'failed'
          ? `Re-probe All Failed Assets in "${libraryName}"`
          : `Re-probe All Pending Assets in "${libraryName}"`,
      description: (
        <p style={{ margin: 0 }}>
          Reset matching <strong>{scope}</strong> active assets in library{' '}
          <strong>{libraryName}</strong> (#{libraryId}) and enqueue background Rust probe and index
          build jobs?
        </p>
      ),
      confirmLabel: scope === 'failed' ? 'Confirm Re-probe Failed' : 'Confirm Re-probe Pending',
      variant: 'primary',
      onConfirm: () => void executeBatchReprobe(libraryId, libraryName, scope),
    });
  }

  async function executeMergeGroup(targetId: number, sourceIds: number[]) {
    setMerging(true);
    try {
      const res = await client.mergeItems({
        target_item_id: targetId,
        source_item_ids: sourceIds,
      });
      pushToast(
        'ok',
        `Merged ${res.merged_source_ids.length} item(s) into #${res.target_item_id} (${res.moved_versions} version(s) moved, ${res.merged_playstates} playstate(s) merged).`,
      );
      setPendingConfirm(null);
      queryCache.invalidate('diagnostics');
    } catch (err: unknown) {
      pushToast('err', err instanceof Error ? err.message : 'Failed to merge duplicate items.');
      setPendingConfirm(null);
    } finally {
      setMerging(false);
    }
  }

  function handleRequestMergeGroup(group: MediaDuplicateGroup) {
    duplicateGroupKey(group);
    const targetId = resolveDuplicateTargetId(group, selectedTargets);
    const targetItem = group.items.find((item) => item.item_id === targetId) ?? group.items[0];
    if (!targetItem) {
      return;
    }
    const sourceItems = group.items.filter((item) => item.item_id !== targetItem.item_id);
    if (sourceItems.length === 0) {
      return;
    }
    setPendingConfirm({
      title: `Merge Duplicate Group into #${targetItem.item_id}`,
      description: (
        <>
          <p style={{ margin: '0 0 8px' }}>
            Keep <strong>{targetItem.title}</strong> (<code>#{targetItem.item_id}</code>) and
            losslessly merge <strong>{sourceItems.length}</strong> duplicate item(s):{' '}
            {sourceItems.map((s) => `#${s.item_id} (${s.title})`).join(', ')}.
          </p>
          <p style={{ margin: 0 }}>
            All media versions, playstates, collections, and external IDs from the merged items will
            be moved into the target item.
          </p>
        </>
      ),
      confirmLabel: 'Confirm Merge',
      variant: 'danger',
      onConfirm: () =>
        void executeMergeGroup(
          targetItem.item_id,
          sourceItems.map((s) => s.item_id),
        ),
    });
  }

  const totalCount = report?.total ?? 0;
  const currentCount =
    category === 'duplicates' ? (report?.duplicates.length ?? 0) : (report?.items.length ?? 0);
  const { pageLimit, rangeStart, rangeEnd, showPagination, hasPrevPage, hasNextPage } =
    computePagination(totalCount, report?.limit, currentCount, offset);

  const showBatchReprobeBar = category === 'probe_failed' || category === 'probe_pending';
  const confirmBusy = batchReprobing || merging || busyActionKeys.size > 0;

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
            onClick={() => void handleRefresh()}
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
            onClick={() => void handleRefresh()}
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

      <ConfirmDialog
        open={pendingConfirm !== null}
        title={pendingConfirm?.title ?? ''}
        description={pendingConfirm?.description ?? null}
        confirmLabel={pendingConfirm?.confirmLabel}
        variant={pendingConfirm?.variant ?? 'danger'}
        busy={confirmBusy}
        onConfirm={() => pendingConfirm?.onConfirm()}
        onCancel={() => setPendingConfirm(null)}
      />
    </section>
  );
}
