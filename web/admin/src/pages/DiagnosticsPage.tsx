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
import { AdminIcon } from '../components/AdminIcons';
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
  diagnosticTabId,
  diagnosticTabPanelId,
  duplicateGroupKey,
  EMPTY_SUMMARY,
  formatBatchRescrapeSummary,
  indexFailedProbeJobsByAsset,
  PAGE_LIMIT,
  parsePositiveIntFilter,
  rescanActionKey,
  resolveDuplicateTargetId,
} from './diagnostics/diagnosticsHelpers';
import '../styles/diagnostics.css';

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
  const [batchStopping, setBatchStopping] = useState(false);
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
  const cancelBatchRef = useRef(false);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      cancelBatchRef.current = true;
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

  const categoryRef = useRef(category);
  categoryRef.current = category;
  const debouncedQueryRef = useRef(debouncedQuery);
  debouncedQueryRef.current = debouncedQuery;

  // Sync active category tab when navigated via #/diagnostics?category=<tab>.
  useEffect(() => {
    if (initialCategory && categoryRef.current !== initialCategory) {
      categoryRef.current = initialCategory;
      setCategory(initialCategory);
      setOffset(0);
    }
  }, [initialCategory]);

  // Debounce text search input
  useEffect(() => {
    const timer = window.setTimeout(() => {
      const next = searchInput.trim();
      if (debouncedQueryRef.current !== next) {
        debouncedQueryRef.current = next;
        setDebouncedQuery(next);
        setOffset(0);
      }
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

  function handleStopBatchRescrape() {
    cancelBatchRef.current = true;
    setBatchStopping(true);
  }

  async function handleBatchRescrape() {
    const ids = [...selectedOnPageIds];
    if (ids.length === 0 || batchRescraping) {
      return;
    }
    cancelBatchRef.current = false;
    setBatchStopping(false);
    setBatchRescraping(true);
    setBatchRescrapeProgress({ done: 0, total: ids.length });

    let queued = 0;
    let failed = 0;
    let done = 0;
    let nextIdx = 0;
    const processedIds = new Set<number>();
    const concurrency = Math.min(4, ids.length);

    const runWorker = async () => {
      while (nextIdx < ids.length && mountedRef.current && !cancelBatchRef.current) {
        const id = ids[nextIdx++];
        try {
          await client.rescrapeItem(id);
          queued += 1;
          processedIds.add(id);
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
      const wasCancelled = cancelBatchRef.current;
      const skipped = wasCancelled ? Math.max(0, ids.length - done) : 0;
      const outcome = formatBatchRescrapeSummary(queued, failed, skipped);
      pushToast(outcome.tone, outcome.message);
      if (wasCancelled) {
        setSelectedItemIds((prev) => {
          const remaining = new Set<number>();
          for (const id of prev) {
            if (!processedIds.has(id)) {
              remaining.add(id);
            }
          }
          return remaining;
        });
      } else {
        setSelectedItemIds(new Set());
      }
      if (queued > 0) {
        queryCache.invalidateMany(['diagnostics', 'jobs']);
      }
    } finally {
      cancelBatchRef.current = false;
      if (mountedRef.current) {
        setBatchRescraping(false);
        setBatchStopping(false);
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
      const label = entry.title ? `「${entry.title}」` : `条目 #${entry.item_id}`;
      pushToast('ok', `已为 ${label} 创建元数据刮削任务 #${res.job_id}。`);
      queryCache.invalidateMany(['diagnostics', 'jobs']);
    } catch (err: unknown) {
      pushToast('err', err instanceof Error ? err.message : '加入元数据刮削任务失败。');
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
      const label = entry.title ? `「${entry.title}」` : `条目 #${entry.item_id}`;
      pushToast('ok', `已为 ${label} 创建本地附属文件导入任务 #${res.job_id}。`);
      queryCache.invalidateMany(['diagnostics', 'jobs']);
    } catch (err: unknown) {
      pushToast('err', err instanceof Error ? err.message : '加入本地附属文件导入任务失败。');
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
      pushToast('ok', `已为资源 #${res.asset_id} 创建重新探测任务 #${res.job_id}。`);
      queryCache.invalidateMany(['diagnostics', 'jobs']);
    } catch (err: unknown) {
      pushToast('err', err instanceof Error ? err.message : '加入重新探测任务失败。');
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
          ? `已为目录「${prefix}」创建重扫任务 #${res.job_id}。`
          : `已为媒体库「${entry.library_name}」创建全量重扫任务 #${res.job_id}。`,
      );
      setPendingConfirm(null);
      queryCache.invalidateMany(['diagnostics', 'jobs']);
    } catch (err: unknown) {
      pushToast('err', err instanceof Error ? err.message : '加入目录重扫任务失败。');
      setPendingConfirm(null);
    } finally {
      clearBusy(key);
    }
  }

  function handleRequestRescan(entry: MediaDiagnosticEntry) {
    const prefix = parentDirPrefix(entry.rel_path ?? '');
    if (!prefix) {
      setPendingConfirm({
        title: `确认全量重扫媒体库「${entry.library_name}」？`,
        description: (
          <p style={{ margin: 0 }}>
            <code>{entry.rel_path || '（媒体库根目录）'}</code> 位于媒体库{' '}
            <strong>{entry.library_name}</strong> 根目录（无子目录前缀）。确认后将对整个媒体库执行
            <strong>强制全量扫描</strong>。
          </p>
        ),
        confirmLabel: '全量重扫',
        cancelLabel: '取消',
        variant: 'danger',
        onConfirm: () => void executeRescanEntry(entry),
      });
      return;
    }
    void executeRescanEntry(entry);
  }

  async function executeBatchReprobe(
    libraryId: number,
    libraryName: string,
    scope: ReprobeLibraryScope,
  ) {
    setBatchReprobing(true);
    try {
      const res = await client.reprobeLibrary(libraryId, { scope });
      const scopeLabel = res.scope === 'failed' ? '失败' : res.scope === 'pending' ? '待探测' : '全部';
      pushToast(
        'ok',
        `已在媒体库「${libraryName}」中为 ${res.matched_assets} 个${scopeLabel}资源入队 ${res.jobs_enqueued} 个重新探测任务。`,
      );
      setPendingConfirm(null);
      queryCache.invalidateMany(['diagnostics', 'jobs']);
    } catch (err: unknown) {
      pushToast('err', err instanceof Error ? err.message : '批量重新探测入队失败。');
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
          ? `重新探测「${libraryName}」中全部失败资源？`
          : `重新探测「${libraryName}」中全部等待探测资源？`,
      description: (
        <p style={{ margin: 0 }}>
          将重置媒体库 <strong>{libraryName}</strong>（#{libraryId}）下所有
          <strong>{scope === 'failed' ? '探测失败' : '等待探测'}</strong>
          的活跃资源，并在后台重新排队执行媒体探针与索引构建任务。
        </p>
      ),
      confirmLabel: scope === 'failed' ? '确认重探失败项' : '确认重探待处理项',
      cancelLabel: '取消',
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
        `已将 ${res.merged_source_ids.length} 个重复条目合并至 #${res.target_item_id}（迁移 ${res.moved_versions} 个版本，合并 ${res.merged_playstates} 条播放记录）。`,
      );
      setPendingConfirm(null);
      queryCache.invalidate('diagnostics');
    } catch (err: unknown) {
      pushToast('err', err instanceof Error ? err.message : '合并重复条目失败。');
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
      title: `确认将重复组条目合并至 #${targetItem.item_id}？`,
      description: (
        <>
          <p style={{ margin: '0 0 8px' }}>
            将保留 <strong>{targetItem.title}</strong>（<code>#{targetItem.item_id}</code>），并无损合并其余{' '}
            <strong>{sourceItems.length}</strong> 个重复条目：
            {sourceItems.map((s) => `#${s.item_id}（${s.title}）`).join('、')}。
          </p>
          <p style={{ margin: 0 }}>
            被合并条目的媒体版本、播放进度、合集归属与外部编号将一并迁移至保留条目。
          </p>
        </>
      ),
      confirmLabel: '确认合并',
      cancelLabel: '取消',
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
      <header className="page-header diag-page-header">
        <div className="diag-header-copy">
          <h1 className="page-title">媒体健康</h1>
          <p className="page-subtitle">
            集中排查待补全元数据、缺少海报、探针失败、缺失文件与重复条目，并快速触发修复任务。
          </p>
        </div>
        <div className="page-actions diag-header-actions">
          {summary.orphan_assets > 0 && (
            <button
              type="button"
              className="badge badge-warn badge-interactive"
              title="存在未关联到媒体版本的活跃文件，点击查看处理建议"
              onClick={() => setOrphanNoticeDismissed(false)}
            >
              <AdminIcon name="alert" size={13} />
              <span>孤立文件：{summary.orphan_assets}</span>
            </button>
          )}
          {refreshedAt && <span className="muted-mono">更新于 {refreshedAt}</span>}
          <button
            type="button"
            className="btn btn-primary"
            onClick={() => void handleRefresh()}
            disabled={refreshBusy}
            aria-busy={refreshBusy}
          >
            <AdminIcon
              name="refresh"
              size={15}
              className={refreshBusy ? 'icon-spin' : undefined}
            />
            <span>刷新</span>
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
            <strong>发现 {summary.orphan_assets} 个孤立文件：</strong>
            这些活跃媒体文件尚未挂载到任何条目版本（通常由扫描中断或移动文件引起）。建议重新扫描对应媒体库，或核对缺失文件以完成对账。
          </span>
          <div className="action-row">
            <button
              type="button"
              className="btn btn-ghost btn-sm"
              onClick={handleOpenLibraries}
            >
              前往媒体库重扫
            </button>
            {summary.missing_assets > 0 && category !== 'missing_files' && (
              <button
                type="button"
                className="btn btn-ghost btn-sm"
                onClick={() => handleSelectCategory('missing_files')}
              >
                核对缺失文件
              </button>
            )}
            <button
              type="button"
              className="btn btn-ghost btn-sm"
              aria-label="关闭孤立文件提示"
              onClick={() => setOrphanNoticeDismissed(true)}
            >
              忽略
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
            重试
          </button>
        </div>
      )}

      <div
        id={diagnosticTabPanelId(category)}
        className="panel"
        role="tabpanel"
        aria-labelledby={diagnosticTabId(category)}
      >
        <div className="panel-header">
          <div>
            <h2 className="panel-title">{activeTabMeta.label}</h2>
            <p className="panel-subtitle">
              {totalCount > 0
                ? `当前筛选下共 ${totalCount} 条记录`
                : '当前筛选下暂无异常记录'}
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
                  ? `批量刮削中 ${batchRescrapeProgress.done}/${batchRescrapeProgress.total}…`
                  : `批量刮削所选 (${selectedOnPageIds.length})`}
              </button>
              {batchRescraping && (
                <button
                  type="button"
                  className="btn btn-danger btn-sm"
                  disabled={batchStopping}
                  onClick={handleStopBatchRescrape}
                >
                  <AdminIcon name="stop" size={14} />
                  <span>{batchStopping ? '正在停止…' : '停止'}</span>
                </button>
              )}
              <button
                type="button"
                className="btn btn-ghost btn-sm"
                disabled={allPageSelected || batchRescraping}
                onClick={handleSelectAllOnPage}
              >
                全选当前页
              </button>
              <button
                type="button"
                className="btn btn-ghost btn-sm"
                disabled={selectedOnPageIds.length === 0 || batchRescraping}
                onClick={handleClearSelection}
              >
                取消选择
              </button>
            </div>
          )}

          {showBatchReprobeBar && libraries.length > 0 && (
            <div className="diag-batch-bar">
              {parsedLibraryId === undefined && (
                <label className="inline-select-label" htmlFor="diag-batch-library">
                  <span>目标媒体库</span>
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
                {category === 'probe_failed' ? '重探全部失败项' : '重探全部待处理项'}
              </button>
              {category === 'probe_failed' && (
                <button
                  type="button"
                  className="btn btn-ghost btn-sm"
                  onClick={handleOpenLibraries}
                >
                  查看后台任务
                </button>
              )}
            </div>
          )}
        </div>

        {initialLoading && !report ? (
          <div className="table-wrap" aria-busy="true" aria-label="正在加载媒体健康诊断数据">
            <table className="data-table">
              <thead>
                <tr>
                  <th>条目</th>
                  <th>媒体库</th>
                  <th>文件路径</th>
                  <th>状态</th>
                  <th>操作</th>
                </tr>
              </thead>
              <tbody>
                {[0, 1, 2, 3].map((row) => (
                  <tr key={row} className="skeleton-row">
                    <td>
                      <div className="skeleton-bar skeleton-bar--md" />
                    </td>
                    <td>
                      <div className="skeleton-bar skeleton-bar--sm" />
                    </td>
                    <td>
                      <div className="skeleton-bar" />
                    </td>
                    <td>
                      <div className="skeleton-bar skeleton-bar--sm" />
                    </td>
                    <td>
                      <div className="skeleton-bar skeleton-bar--md" />
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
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
              显示第 {rangeStart}–{rangeEnd} 条，共 {totalCount} 条
            </span>
            <div className="action-row">
              <button
                type="button"
                className="btn btn-ghost btn-sm"
                disabled={!hasPrevPage || refreshBusy}
                onClick={() => setOffset((prev) => Math.max(0, prev - pageLimit))}
              >
                上一页
              </button>
              <button
                type="button"
                className="btn btn-ghost btn-sm"
                disabled={!hasNextPage || refreshBusy}
                onClick={() => setOffset((prev) => prev + pageLimit)}
              >
                下一页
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
        cancelLabel={pendingConfirm?.cancelLabel ?? '取消'}
        variant={pendingConfirm?.variant ?? 'danger'}
        busy={confirmBusy}
        onConfirm={() => pendingConfirm?.onConfirm()}
        onCancel={() => setPendingConfirm(null)}
      />
    </section>
  );
}
