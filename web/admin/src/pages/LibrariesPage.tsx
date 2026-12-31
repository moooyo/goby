import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { ConfirmDialog } from '@goby/shared/ConfirmDialog';
import { useQuery, useQueryCache } from '@goby/shared/queryCache';
import type { RealtimeStatus } from '@goby/shared/realtimeEvents';
import type {
  AdminClient,
  JobState,
  LibrarySummary,
} from '../api/adminClient';
import { AdminIcon } from '../components/AdminIcons';
import { useToast } from '../components/ToastStack';
import { enqueueAllLibraryScans } from '../lib/adminHelpers';
import '../styles/libraries.css';
import { BackgroundJobsPanel } from './libraries/BackgroundJobsPanel';
import { LibrariesTablePanel } from './libraries/LibrariesTablePanel';
import { LibraryCreatePanel } from './libraries/LibraryCreatePanel';
import { LibraryEditPanel } from './libraries/LibraryEditPanel';
import { ScanHistoryPanel } from './libraries/ScanHistoryPanel';
import { WebhookIngestPanel } from './libraries/WebhookIngestPanel';
import {
  countJobsByState,
  formatLibraryScanToast,
  formatScanAllSummary,
  matchesJobStateFilter,
  normalizeJobStateFilter,
  summarizeLatestLibraryJobs,
  summarizeLibraryJobStatuses,
} from './libraries/librariesHelpers';
import type {
  JobStateFilter,
  LibrariesTab,
  ScanHistoryEntry,
} from './libraries/librariesHelpers';

export interface LibrariesPageProps {
  client: AdminClient;
  realtimeStatus?: RealtimeStatus;
  initialTab?: LibrariesTab;
  initialJobStateFilter?: '' | JobState | JobStateFilter;
  onOpenLibrary?: (library: LibrarySummary) => void;
}

export function LibrariesPage({
  client,
  realtimeStatus = 'disconnected',
  initialTab,
  initialJobStateFilter,
  onOpenLibrary,
}: LibrariesPageProps) {
  const queryCache = useQueryCache();
  const { pushToast } = useToast();
  const [activeTab, setActiveTab] = useState<LibrariesTab>(initialTab ?? 'libraries');
  const [busyActionKeys, setBusyActionKeys] = useState<ReadonlySet<string>>(() => new Set());
  const [scanningAll, setScanningAll] = useState(false);
  const [forceScan, setForceScan] = useState(false);
  const [scanPrefixes, setScanPrefixes] = useState<Record<number, string>>({});

  // Create library SheetDrawer state
  const [createDrawerOpen, setCreateDrawerOpen] = useState(false);
  const [createFocusNonce, setCreateFocusNonce] = useState(0);

  // Edit library SheetDrawer state
  const [editingLibrary, setEditingLibrary] = useState<LibrarySummary | null>(null);
  const [editFocusNonce, setEditFocusNonce] = useState(0);

  // ConfirmDialog delete state
  const [pendingDeleteLib, setPendingDeleteLib] = useState<LibrarySummary | null>(null);
  const [deletingId, setDeletingId] = useState<number | null>(null);

  // Live background jobs filter & auto-poll state
  const [jobsAutoPoll, setJobsAutoPoll] = useState(true);
  const [jobStateFilter, setJobStateFilter] = useState<JobStateFilter>(() =>
    normalizeJobStateFilter(initialJobStateFilter),
  );
  const [jobKindFilter, setJobKindFilter] = useState('');
  const [history, setHistory] = useState<ScanHistoryEntry[]>([]);
  const mountedRef = useRef(true);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);

  useEffect(() => {
    if (initialTab) {
      setActiveTab(initialTab);
    }
  }, [initialTab]);

  useEffect(() => {
    if (initialJobStateFilter !== undefined) {
      setJobStateFilter(normalizeJobStateFilter(initialJobStateFilter));
    }
  }, [initialJobStateFilter]);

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

  const hasJobFilters = Boolean(jobStateFilter || jobKindFilter);
  const pollMs = jobsAutoPoll && realtimeStatus !== 'connected' ? 5000 : undefined;

  const librariesQuery = useQuery(
    'libraries',
    (signal) => client.listLibraries(signal),
    { staleTimeMs: 30_000 },
  );
  const allJobsQuery = useQuery(
    ['jobs', 'summary'] as const,
    (signal) => client.listJobs({ limit: 50 }, signal),
    { staleTimeMs: 5_000, pollIntervalMs: pollMs },
  );
  const filteredJobsQuery = useQuery(
    hasJobFilters ? (['jobs', 'list', jobStateFilter, jobKindFilter] as const) : null,
    async (signal) => {
      const kind = jobKindFilter || undefined;
      if (jobStateFilter === 'active') {
        const [runningRes, queuedRes] = await Promise.all([
          client.listJobs({ limit: 50, state: 'running', kind }, signal),
          client.listJobs({ limit: 50, state: 'queued', kind }, signal),
        ]);
        const seen = new Set<number>();
        const merged = [...runningRes.jobs, ...queuedRes.jobs].filter((job) => {
          if (seen.has(job.id)) {
            return false;
          }
          seen.add(job.id);
          return true;
        });
        merged.sort((a, b) => (Date.parse(b.updated_at) || 0) - (Date.parse(a.updated_at) || 0) || b.id - a.id);
        return { jobs: merged, total: merged.length };
      }
      if (jobStateFilter === 'cancelled') {
        const res = await client.listJobs({ limit: 50, kind }, signal);
        const cancelled = res.jobs.filter((job) => matchesJobStateFilter(job.state, 'cancelled'));
        return { jobs: cancelled, total: cancelled.length };
      }
      return client.listJobs(
        {
          limit: 50,
          state: jobStateFilter === 'done' || jobStateFilter === 'failed' ? jobStateFilter : undefined,
          kind,
        },
        signal,
      );
    },
    { staleTimeMs: 5_000, pollIntervalMs: pollMs, keepPreviousData: true },
  );

  const libraries = librariesQuery.data?.libraries ?? [];
  const allJobs = allJobsQuery.data?.jobs ?? [];
  const jobs = hasJobFilters ? (filteredJobsQuery.data?.jobs ?? []) : allJobs;
  const loadError = librariesQuery.error?.message ?? null;
  const jobsError =
    (hasJobFilters ? filteredJobsQuery.error : allJobsQuery.error)?.message ?? null;
  const latestJobsUpdatedAt = Math.max(allJobsQuery.updatedAt, filteredJobsQuery.updatedAt);
  const jobsLastUpdated =
    latestJobsUpdatedAt > 0
      ? new Date(latestJobsUpdatedAt).toLocaleTimeString('zh-CN', { hour12: false })
      : null;
  const initialLibsLoading = librariesQuery.isLoading;
  const initialJobsLoading = hasJobFilters ? filteredJobsQuery.isLoading : allJobsQuery.isLoading;

  const totalItemCount = useMemo(
    () => libraries.reduce((sum, lib) => sum + (lib.item_count || 0), 0),
    [libraries],
  );

  const refreshJobs = useCallback(async () => {
    await Promise.all([
      allJobsQuery.refetch(),
      hasJobFilters ? filteredJobsQuery.refetch() : Promise.resolve(undefined),
    ]);
  }, [allJobsQuery.refetch, filteredJobsQuery.refetch, hasJobFilters]);

  async function handleScanLibrary(library: LibrarySummary, force: boolean, explicitPrefix: string) {
    const busyKey = `scan:${library.id}`;
    markBusy(busyKey);
    const prefix = explicitPrefix.trim();
    try {
      const res = await client.enqueueLibraryScan(library.id, {
        force,
        prefix: prefix || undefined,
      });
      setHistory((prev) => [
        {
          ...res,
          libraryName: library.name,
          prefix: res.prefix || prefix || undefined,
          force,
          requestedAt: new Date().toLocaleTimeString('zh-CN', { hour12: false }),
        },
        ...prev,
      ]);
      pushToast('ok', formatLibraryScanToast(library.name, res.job_id, res.enqueued, prefix));
      queryCache.invalidate('jobs');
    } catch (err: unknown) {
      const detail = err instanceof Error ? err.message : '请求失败';
      pushToast('err', `扫描「${library.name}」失败：${detail}`);
    } finally {
      clearBusy(busyKey);
    }
  }

  async function handleScanAllLibraries() {
    if (libraries.length === 0 || scanningAll) {
      return;
    }
    setScanningAll(true);
    const requestedAt = new Date().toLocaleTimeString('zh-CN', { hour12: false });

    const { enqueued, deduplicated, failed, results } = await enqueueAllLibraryScans(
      client,
      libraries,
      {
        force: forceScan,
        onLibraryStart: (library) => {
          if (mountedRef.current) {
            markBusy(`scan:${library.id}`);
          }
        },
        onLibraryFinish: (library) => {
          if (mountedRef.current) {
            clearBusy(`scan:${library.id}`);
          }
        },
      },
    );

    queryCache.invalidate('jobs');
    if (!mountedRef.current) {
      return;
    }

    const newEntries: ScanHistoryEntry[] = results.map(({ library, response }) => ({
      ...response,
      libraryName: library.name,
      force: forceScan,
      requestedAt,
    }));

    setScanningAll(false);
    if (newEntries.length > 0) {
      setHistory((prev) => [...newEntries, ...prev]);
    }
    const summary = formatScanAllSummary(enqueued, deduplicated, failed);
    pushToast(summary.tone, summary.message);
  }

  function handleOpenCreateDrawer() {
    setEditingLibrary(null);
    setCreateDrawerOpen(true);
    setCreateFocusNonce((n) => n + 1);
  }

  function startEditLibrary(lib: LibrarySummary) {
    setCreateDrawerOpen(false);
    setEditingLibrary(lib);
    setEditFocusNonce((n) => n + 1);
  }

  function handleInspectLibraryJobs(stateFilter: JobStateFilter) {
    setJobKindFilter('');
    setJobStateFilter(stateFilter);
    setActiveTab('jobs');
  }

  async function executeDeleteLibrary(lib: LibrarySummary) {
    setDeletingId(lib.id);
    try {
      await client.deleteLibrary(lib.id);
      queryCache.setQueryData('libraries', (prev: typeof librariesQuery.data) =>
        prev ? { ...prev, libraries: prev.libraries.filter((entry) => entry.id !== lib.id) } : prev,
      );
      if (editingLibrary?.id === lib.id) {
        setEditingLibrary(null);
      }
      setPendingDeleteLib(null);
      pushToast('ok', `已删除媒体库「${lib.name}」，磁盘上的媒体文件已保留。`);
      queryCache.invalidateMany(['libraries', 'diagnostics']);
    } catch (err: unknown) {
      const detail = err instanceof Error ? err.message : '删除请求失败';
      pushToast('err', `删除媒体库「${lib.name}」失败：${detail}`);
      setPendingDeleteLib(null);
    } finally {
      setDeletingId(null);
    }
  }

  const libraryJobStatuses = useMemo(() => summarizeLibraryJobStatuses(allJobs), [allJobs]);
  const latestLibraryJobs = useMemo(() => summarizeLatestLibraryJobs(allJobs), [allJobs]);
  const totalJobCounts = useMemo(() => countJobsByState(allJobs), [allJobs]);
  const filteredJobStateCounts = useMemo(
    () => countJobsByState(allJobs, jobKindFilter),
    [allJobs, jobKindFilter],
  );
  const activeJobBadgeCount = totalJobCounts.active + totalJobCounts.failed;

  const libsRefreshBusy = initialLibsLoading || librariesQuery.isRefreshing;
  const jobsRefreshBusy =
    initialJobsLoading || allJobsQuery.isRefreshing || filteredJobsQuery.isRefreshing;

  return (
    <section className="page">
      <header className="page-header">
        <div>
          <h1 className="page-title">媒体库</h1>
          <p className="page-subtitle">
            {libraries.length > 0
              ? `${libraries.length} 个媒体库 · 共 ${totalItemCount.toLocaleString('zh-CN')} 个条目。`
              : '管理只读媒体目录、扫描任务与 Webhook 增量触发。'}
          </p>
        </div>
        <div className="page-actions">
          {libraries.length > 0 && (
            <button
              type="button"
              className="btn btn-ghost"
              onClick={() => void handleScanAllLibraries()}
              disabled={scanningAll}
            >
              <AdminIcon name="scan" size={15} />
              <span>{scanningAll ? '正在扫描全部…' : '扫描所有媒体库'}</span>
            </button>
          )}
          <button
            type="button"
            className="btn btn-ghost"
            onClick={() => {
              void librariesQuery.refetch();
              void refreshJobs();
            }}
            disabled={libsRefreshBusy && jobsRefreshBusy}
            aria-busy={libsRefreshBusy}
          >
            <AdminIcon
              name="refresh"
              size={15}
              className={libsRefreshBusy ? 'icon-spin' : undefined}
            />
            <span>刷新</span>
          </button>
          <button
            type="button"
            className="btn btn-primary"
            onClick={handleOpenCreateDrawer}
          >
            <AdminIcon name="plus" size={16} />
            <span>添加媒体库</span>
          </button>
        </div>
      </header>

      {loadError && (
        <div className="alert alert-err" role="alert">
          {loadError}
        </div>
      )}

      <div className="admin-subtabs" role="tablist" aria-label="媒体库功能视图">
        <button
          type="button"
          role="tab"
          aria-selected={activeTab === 'libraries'}
          className={`admin-subtab${activeTab === 'libraries' ? ' is-active' : ''}`}
          onClick={() => setActiveTab('libraries')}
        >
          <span>媒体库</span>
          <span className="badge badge-neutral">{libraries.length}</span>
        </button>
        <button
          type="button"
          role="tab"
          aria-selected={activeTab === 'jobs'}
          className={`admin-subtab${activeTab === 'jobs' ? ' is-active' : ''}`}
          onClick={() => setActiveTab('jobs')}
        >
          <span>后台任务</span>
          {activeJobBadgeCount > 0 && (
            <span
              className={`badge ${
                totalJobCounts.failed > 0
                  ? 'badge-err'
                  : totalJobCounts.running > 0
                    ? 'badge-acc'
                    : 'badge-warn'
              }`}
              title={`${totalJobCounts.active} 个进行中，${totalJobCounts.failed} 个失败`}
            >
              {activeJobBadgeCount}
            </span>
          )}
        </button>
        <button
          type="button"
          role="tab"
          aria-selected={activeTab === 'webhooks'}
          className={`admin-subtab${activeTab === 'webhooks' ? ' is-active' : ''}`}
          onClick={() => setActiveTab('webhooks')}
        >
          <span>Webhook 与扫描记录</span>
          {history.length > 0 && <span className="badge badge-neutral">{history.length}</span>}
        </button>
      </div>

      {activeTab === 'libraries' && (
        <LibrariesTablePanel
          libraries={libraries}
          initialLoading={initialLibsLoading}
          forceScan={forceScan}
          onForceScanChange={setForceScan}
          busyActionKeys={busyActionKeys}
          deletingId={deletingId}
          editingLibraryId={editingLibrary?.id ?? null}
          libraryJobStatuses={libraryJobStatuses}
          latestLibraryJobs={latestLibraryJobs}
          onInspectLibraryJobs={handleInspectLibraryJobs}
          onScanLibrary={(lib, force, prefix) => void handleScanLibrary(lib, force, prefix)}
          onOpenLibrary={onOpenLibrary}
          onStartEditLibrary={startEditLibrary}
          onRequestDeleteLibrary={setPendingDeleteLib}
          onOpenCreateLibrary={handleOpenCreateDrawer}
        />
      )}

      {activeTab === 'jobs' && (
        <BackgroundJobsPanel
          jobs={jobs}
          allJobs={allJobs}
          stateCounts={filteredJobStateCounts}
          initialLoading={initialJobsLoading}
          refreshBusy={jobsRefreshBusy}
          jobsError={jobsError}
          jobsLastUpdated={jobsLastUpdated}
          jobsAutoPoll={jobsAutoPoll}
          onJobsAutoPollChange={setJobsAutoPoll}
          jobStateFilter={jobStateFilter}
          onJobStateFilterChange={setJobStateFilter}
          jobKindFilter={jobKindFilter}
          onJobKindFilterChange={setJobKindFilter}
          onClearFilters={() => {
            setJobStateFilter('');
            setJobKindFilter('');
          }}
          onRefreshJobs={() => void refreshJobs()}
        />
      )}

      {activeTab === 'webhooks' && (
        <div className="lib-webhooks-grid">
          <WebhookIngestPanel
            client={client}
            libraries={libraries}
            onIngested={(res) => {
              const targetName = libraries.find((l) => l.id === res.library_id)?.name;
              const prefixSummary =
                res.prefixes.length > 0
                  ? res.prefixes.join('、')
                  : `${res.prefixes.length} 个路径`;
              pushToast(
                'ok',
                targetName
                  ? `已通过 Webhook 为「${targetName}」入队 ${res.jobs_enqueued} 个扫描任务（${prefixSummary}）。`
                  : `已通过 Webhook 为媒体库 #${res.library_id} 入队 ${res.jobs_enqueued} 个扫描任务（${prefixSummary}）。`,
              );
              queryCache.invalidate('jobs');
            }}
            onError={(msg) => pushToast('err', msg)}
          />

          <ScanHistoryPanel history={history} />
        </div>
      )}

      <LibraryCreatePanel
        open={createDrawerOpen}
        client={client}
        focusNonce={createFocusNonce}
        onCreated={async (created, scanAfterCreate) => {
          setCreateDrawerOpen(false);
          queryCache.invalidate('libraries');
          if (scanAfterCreate) {
            try {
              const res = await client.enqueueLibraryScan(created.id, { force: false });
              setHistory((prev) => [
                {
                  ...res,
                  libraryName: created.name,
                  force: false,
                  requestedAt: new Date().toLocaleTimeString('zh-CN', { hour12: false }),
                },
                ...prev,
              ]);
              pushToast(
                'ok',
                `已添加媒体库「${created.name}」，并已受理首次扫描请求（任务 #${res.job_id}）。`,
              );
              queryCache.invalidate('jobs');
            } catch {
              pushToast(
                'warn',
                `已添加媒体库「${created.name}」，但首次自动扫描入队失败，请手动点击扫描。`,
              );
            }
          } else {
            pushToast('ok', `已添加媒体库「${created.name}」。`);
          }
        }}
        onError={(msg) => pushToast('err', msg)}
        onClose={() => setCreateDrawerOpen(false)}
      />

      <LibraryEditPanel
        client={client}
        library={editingLibrary}
        focusNonce={editFocusNonce}
        forceScan={forceScan}
        scanBusy={editingLibrary ? busyActionKeys.has(`scan:${editingLibrary.id}`) : false}
        scanPrefix={editingLibrary ? (scanPrefixes[editingLibrary.id] ?? '') : ''}
        onScanPrefixChange={(value) => {
          if (!editingLibrary) {
            return;
          }
          setScanPrefixes((prev) => ({ ...prev, [editingLibrary.id]: value }));
        }}
        onScanSubpath={(lib, force, prefix) => void handleScanLibrary(lib, force, prefix)}
        onUpdated={(updated) => {
          queryCache.setQueryData('libraries', (prev: typeof librariesQuery.data) =>
            prev
              ? {
                  ...prev,
                  libraries: prev.libraries.map((lib) =>
                    lib.id === updated.id ? updated : lib,
                  ),
                }
              : prev,
          );
          setEditingLibrary(null);
          pushToast('ok', `已保存媒体库「${updated.name}」的更改。`);
        }}
        onNotify={(msg) => pushToast('ok', msg)}
        onError={(msg) => pushToast('err', msg)}
        onClose={() => setEditingLibrary(null)}
      />

      <ConfirmDialog
        open={pendingDeleteLib !== null}
        title={`删除媒体库「${pendingDeleteLib?.name ?? ''}」？`}
        description={
          pendingDeleteLib && (
            <div className="lib-delete-confirm">
              <p>
                确定要删除媒体库{' '}
                <strong translate="no">「{pendingDeleteLib.name}」</strong>（编号{' '}
                <span className="mono">#{pendingDeleteLib.id}</span>）吗？
              </p>
              <p>
                此操作将移除该媒体库及其全部收录记录并刷新搜索索引。位于{' '}
                <code className="mono" translate="no">
                  {pendingDeleteLib.storage_uri}
                </code>{' '}
                的磁盘原始媒体文件会完整保留，不会被修改或删除。
              </p>
            </div>
          )
        }
        confirmLabel="删除媒体库"
        cancelLabel="保留媒体库"
        variant="danger"
        busy={deletingId !== null}
        onConfirm={() => {
          if (pendingDeleteLib) {
            void executeDeleteLibrary(pendingDeleteLib);
          }
        }}
        onCancel={() => setPendingDeleteLib(null)}
      />
    </section>
  );
}
