import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { AdminApiError } from '../api/adminClient';
import type {
  AdminClient,
  BackgroundJob,
  JobState,
  LibrarySummary,
} from '../api/adminClient';
import { ConfirmDialog } from '../components/ConfirmDialog';
import { useToast } from '../components/ToastStack';
import { BackgroundJobsPanel } from './libraries/BackgroundJobsPanel';
import { LibrariesTablePanel } from './libraries/LibrariesTablePanel';
import { LibraryCreatePanel } from './libraries/LibraryCreatePanel';
import { LibraryEditPanel } from './libraries/LibraryEditPanel';
import { ScanHistoryPanel } from './libraries/ScanHistoryPanel';
import { WebhookIngestPanel } from './libraries/WebhookIngestPanel';
import {
  countJobsByState,
  formatScanAllSummary,
  summarizeLibraryJobStatuses,
} from './libraries/librariesHelpers';
import type { LibrariesTab, ScanHistoryEntry } from './libraries/librariesHelpers';

export interface LibrariesPageProps {
  client: AdminClient;
  realtimeTick?: number;
  onUnauthorized: () => void;
  initialTab?: LibrariesTab;
  initialJobStateFilter?: '' | JobState;
}

export function LibrariesPage({
  client,
  realtimeTick = 0,
  onUnauthorized,
  initialTab,
  initialJobStateFilter,
}: LibrariesPageProps) {
  const { pushToast } = useToast();
  const [activeTab, setActiveTab] = useState<LibrariesTab>(initialTab ?? 'libraries');
  const [libraries, setLibraries] = useState<LibrarySummary[]>([]);
  const [initialLibsLoading, setInitialLibsLoading] = useState(true);
  const [manualLibsRefreshing, setManualLibsRefreshing] = useState(false);
  const [busyActionKeys, setBusyActionKeys] = useState<ReadonlySet<string>>(() => new Set());
  const [scanningAll, setScanningAll] = useState(false);
  const [forceScan, setForceScan] = useState(false);
  const [expandedPrefixLibId, setExpandedPrefixLibId] = useState<number | null>(null);
  const [scanPrefixes, setScanPrefixes] = useState<Record<number, string>>({});
  const libsLoadedRef = useRef(false);

  // Add library collapsible panel state
  const [createPanelOpen, setCreatePanelOpen] = useState(false);
  const [createFocusNonce, setCreateFocusNonce] = useState(0);

  // Edit library panel state
  const [editingLibrary, setEditingLibrary] = useState<LibrarySummary | null>(null);
  const [editFocusNonce, setEditFocusNonce] = useState(0);

  // ConfirmDialog delete state
  const [pendingDeleteLib, setPendingDeleteLib] = useState<LibrarySummary | null>(null);
  const [deletingId, setDeletingId] = useState<number | null>(null);

  // Live background jobs panel (filtered view + unfiltered snapshot for counts & per-library status)
  const [jobs, setJobs] = useState<BackgroundJob[]>([]);
  const [allJobs, setAllJobs] = useState<BackgroundJob[]>([]);
  const [initialJobsLoading, setInitialJobsLoading] = useState(true);
  const [manualJobsRefreshing, setManualJobsRefreshing] = useState(false);
  const [jobsAutoPoll, setJobsAutoPoll] = useState(true);
  const [jobStateFilter, setJobStateFilter] = useState<'' | JobState>(
    initialJobStateFilter ?? '',
  );
  const [jobKindFilter, setJobKindFilter] = useState('');
  const [jobsError, setJobsError] = useState<string | null>(null);
  const [jobsLastUpdated, setJobsLastUpdated] = useState<string | null>(null);
  const jobsLoadedRef = useRef(false);

  // Page-level load failure error only (action results use toasts).
  const [loadError, setLoadError] = useState<string | null>(null);
  const [history, setHistory] = useState<ScanHistoryEntry[]>([]);

  useEffect(() => {
    if (initialTab) {
      setActiveTab(initialTab);
    }
  }, [initialTab]);

  useEffect(() => {
    if (initialJobStateFilter !== undefined) {
      setJobStateFilter(initialJobStateFilter);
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

  const loadLibraries = useCallback(
    async (opts: { silent?: boolean } = {}) => {
      const silent = opts.silent ?? false;
      if (!silent) {
        if (libsLoadedRef.current) {
          setManualLibsRefreshing(true);
        } else {
          setInitialLibsLoading(true);
        }
        setLoadError(null);
      }
      try {
        const res = await client.listLibraries();
        libsLoadedRef.current = true;
        setLibraries(res.libraries);
        if (silent) {
          setLoadError(null);
        }
      } catch (err: unknown) {
        if (err instanceof AdminApiError && err.status === 401) {
          onUnauthorized();
          return;
        }
        setLoadError(err instanceof Error ? err.message : 'Failed to load libraries.');
      } finally {
        setInitialLibsLoading(false);
        setManualLibsRefreshing(false);
      }
    },
    [client, onUnauthorized],
  );

  const loadJobs = useCallback(
    async (opts: { silent?: boolean } = {}) => {
      const silent = opts.silent ?? false;
      if (!silent) {
        if (jobsLoadedRef.current) {
          setManualJobsRefreshing(true);
        } else {
          setInitialJobsLoading(true);
        }
        setJobsError(null);
      }
      const hasFilters = Boolean(jobStateFilter || jobKindFilter);
      try {
        if (!hasFilters) {
          const res = await client.listJobs({ limit: 50 });
          const nextJobs = res.jobs ?? [];
          jobsLoadedRef.current = true;
          setJobs(nextJobs);
          setAllJobs(nextJobs);
        } else {
          const [filteredRes, summaryRes] = await Promise.all([
            client.listJobs({
              limit: 50,
              state: jobStateFilter || undefined,
              kind: jobKindFilter || undefined,
            }),
            client.listJobs({ limit: 50 }),
          ]);
          jobsLoadedRef.current = true;
          setJobs(filteredRes.jobs ?? []);
          setAllJobs(summaryRes.jobs ?? []);
        }
        setJobsLastUpdated(new Date().toLocaleTimeString());
        if (silent) {
          setJobsError(null);
        }
      } catch (err: unknown) {
        if (err instanceof AdminApiError && err.status === 401) {
          onUnauthorized();
          return;
        }
        setJobsError(err instanceof Error ? err.message : 'Failed to load background jobs.');
      } finally {
        setInitialJobsLoading(false);
        setManualJobsRefreshing(false);
      }
    },
    [client, jobStateFilter, jobKindFilter, onUnauthorized],
  );

  useEffect(() => {
    void loadLibraries({ silent: false });
  }, [loadLibraries]);

  useEffect(() => {
    void loadJobs({ silent: false });
  }, [loadJobs]);

  useEffect(() => {
    if (realtimeTick > 0) {
      void loadLibraries({ silent: true });
      void loadJobs({ silent: true });
    }
  }, [realtimeTick, loadLibraries, loadJobs]);

  useEffect(() => {
    if (!jobsAutoPoll) {
      return undefined;
    }
    const timer = window.setInterval(() => {
      if (!document.hidden) {
        void loadJobs({ silent: true });
      }
    }, 5000);
    return () => window.clearInterval(timer);
  }, [jobsAutoPoll, loadJobs]);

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
          prefix: res.prefix || prefix || undefined,
          force,
          requestedAt: new Date().toLocaleTimeString(),
        },
        ...prev,
      ]);
      const scopeLabel = prefix ? ` (prefix "${prefix}")` : '';
      const msg = res.enqueued
        ? `Scan job #${res.job_id} queued for "${library.name}"${scopeLabel}.`
        : `Scan already queued for "${library.name}"${scopeLabel} (job #${res.job_id}).`;
      pushToast('ok', msg);
      void loadJobs({ silent: true });
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg = err instanceof Error ? err.message : 'Failed to enqueue library scan.';
      pushToast('err', msg);
    } finally {
      clearBusy(busyKey);
    }
  }

  async function handleScanAllLibraries() {
    if (libraries.length === 0 || scanningAll) {
      return;
    }
    setScanningAll(true);
    let enqueued = 0;
    let deduplicated = 0;
    let failed = 0;
    let unauthorized = false;
    const newEntries: ScanHistoryEntry[] = [];
    const requestedAt = new Date().toLocaleTimeString();

    await Promise.all(
      libraries.map(async (library) => {
        const busyKey = `scan:${library.id}`;
        markBusy(busyKey);
        try {
          const res = await client.enqueueLibraryScan(library.id, { force: forceScan });
          newEntries.push({
            ...res,
            force: forceScan,
            requestedAt,
          });
          if (res.enqueued) {
            enqueued += 1;
          } else {
            deduplicated += 1;
          }
        } catch (err: unknown) {
          if (err instanceof AdminApiError && err.status === 401) {
            unauthorized = true;
            return;
          }
          failed += 1;
        } finally {
          clearBusy(busyKey);
        }
      }),
    );

    setScanningAll(false);
    if (unauthorized) {
      onUnauthorized();
      return;
    }
    if (newEntries.length > 0) {
      setHistory((prev) => [...newEntries, ...prev]);
    }
    const summary = formatScanAllSummary(enqueued, deduplicated, failed);
    pushToast(summary.tone, summary.message);
    void loadJobs({ silent: true });
  }

  function handleToggleCreatePanel() {
    if (activeTab !== 'libraries') {
      setActiveTab('libraries');
      setEditingLibrary(null);
      setCreatePanelOpen(true);
      setCreateFocusNonce((n) => n + 1);
      return;
    }
    setCreatePanelOpen((open) => {
      const next = !open;
      if (next) {
        setEditingLibrary(null);
        setCreateFocusNonce((n) => n + 1);
      }
      return next;
    });
  }

  function startEditLibrary(lib: LibrarySummary) {
    setCreatePanelOpen(false);
    setEditingLibrary(lib);
    setEditFocusNonce((n) => n + 1);
  }

  function handleInspectLibraryJobs(stateFilter: '' | JobState) {
    setJobKindFilter('');
    setJobStateFilter(stateFilter);
    setActiveTab('jobs');
  }

  async function executeDeleteLibrary(lib: LibrarySummary) {
    setDeletingId(lib.id);
    try {
      await client.deleteLibrary(lib.id);
      setLibraries((prev) => prev.filter((entry) => entry.id !== lib.id));
      if (editingLibrary?.id === lib.id) {
        setEditingLibrary(null);
      }
      if (expandedPrefixLibId === lib.id) {
        setExpandedPrefixLibId(null);
      }
      setPendingDeleteLib(null);
      pushToast(
        'ok',
        `Deleted library "${lib.name}" (#${lib.id}). Source media files on disk were not modified.`,
      );
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg = err instanceof Error ? err.message : 'Failed to delete library.';
      pushToast('err', msg);
      setPendingDeleteLib(null);
    } finally {
      setDeletingId(null);
    }
  }

  const libraryJobStatuses = useMemo(() => summarizeLibraryJobStatuses(allJobs), [allJobs]);
  const totalJobCounts = useMemo(() => countJobsByState(allJobs), [allJobs]);
  const filteredJobStateCounts = useMemo(
    () => countJobsByState(allJobs, jobKindFilter),
    [allJobs, jobKindFilter],
  );
  const activeJobBadgeCount =
    totalJobCounts.running + totalJobCounts.queued + totalJobCounts.failed;

  const libsRefreshBusy = initialLibsLoading || manualLibsRefreshing;
  const jobsRefreshBusy = initialJobsLoading || manualJobsRefreshing;

  return (
    <section className="page">
      <header className="page-header">
        <div>
          <h1 className="page-title">Libraries &amp; Scan Jobs</h1>
          <p className="page-subtitle">
            Manage media libraries, trigger full or subpath scans, inspect background jobs, and
            configure webhook ingest.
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
              {scanningAll ? 'Scanning All...' : 'Scan All'}
            </button>
          )}
          <button
            type="button"
            className="btn btn-primary"
            aria-expanded={createPanelOpen && activeTab === 'libraries'}
            onClick={handleToggleCreatePanel}
          >
            {createPanelOpen && activeTab === 'libraries' ? 'Close Form' : '+ Add Library'}
          </button>
          <button
            type="button"
            className="btn btn-ghost"
            onClick={() => {
              void loadLibraries({ silent: false });
              void loadJobs({ silent: false });
            }}
            disabled={libsRefreshBusy && jobsRefreshBusy}
          >
            {libsRefreshBusy ? 'Refreshing...' : 'Refresh'}
          </button>
        </div>
      </header>

      {loadError && (
        <div className="alert alert-err" role="alert">
          {loadError}
        </div>
      )}

      <div className="admin-subtabs" role="tablist" aria-label="Libraries sections">
        <button
          type="button"
          role="tab"
          aria-selected={activeTab === 'libraries'}
          className={`admin-subtab${activeTab === 'libraries' ? ' is-active' : ''}`}
          onClick={() => setActiveTab('libraries')}
        >
          <span>Libraries</span>
          <span className="badge badge-neutral">{libraries.length}</span>
        </button>
        <button
          type="button"
          role="tab"
          aria-selected={activeTab === 'jobs'}
          className={`admin-subtab${activeTab === 'jobs' ? ' is-active' : ''}`}
          onClick={() => setActiveTab('jobs')}
        >
          <span>Background Jobs</span>
          {activeJobBadgeCount > 0 && (
            <span
              className={`badge ${
                totalJobCounts.failed > 0
                  ? 'badge-err'
                  : totalJobCounts.running > 0
                    ? 'badge-acc'
                    : 'badge-warn'
              }`}
              title={`${totalJobCounts.running} running, ${totalJobCounts.queued} queued, ${totalJobCounts.failed} failed`}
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
          <span>Webhooks &amp; History</span>
          {history.length > 0 && <span className="badge badge-neutral">{history.length}</span>}
        </button>
      </div>

      {activeTab === 'libraries' && (
        <>
          {createPanelOpen && (
            <LibraryCreatePanel
              client={client}
              focusNonce={createFocusNonce}
              onCreated={async (created) => {
                setCreatePanelOpen(false);
                pushToast('ok', `Created library "${created.name}" (ID #${created.id}).`);
                await loadLibraries({ silent: true });
              }}
              onError={(msg) => pushToast('err', msg)}
              onClose={() => setCreatePanelOpen(false)}
              onUnauthorized={onUnauthorized}
            />
          )}

          <LibrariesTablePanel
            libraries={libraries}
            initialLoading={initialLibsLoading}
            forceScan={forceScan}
            onForceScanChange={setForceScan}
            busyActionKeys={busyActionKeys}
            deletingId={deletingId}
            editingLibraryId={editingLibrary?.id ?? null}
            expandedPrefixLibId={expandedPrefixLibId}
            onToggleExpandedPrefix={(libId) =>
              setExpandedPrefixLibId((prev) => (prev === libId ? null : libId))
            }
            scanPrefixes={scanPrefixes}
            onScanPrefixChange={(libId, value) =>
              setScanPrefixes((prev) => ({ ...prev, [libId]: value }))
            }
            libraryJobStatuses={libraryJobStatuses}
            onInspectLibraryJobs={handleInspectLibraryJobs}
            onScanLibrary={(lib, force, prefix) => void handleScanLibrary(lib, force, prefix)}
            onStartEditLibrary={startEditLibrary}
            onRequestDeleteLibrary={setPendingDeleteLib}
          />

          {editingLibrary && (
            <LibraryEditPanel
              client={client}
              library={editingLibrary}
              focusNonce={editFocusNonce}
              onUpdated={(updated) => {
                setLibraries((prev) =>
                  prev.map((lib) => (lib.id === updated.id ? updated : lib)),
                );
                setEditingLibrary(null);
                pushToast('ok', `Updated library #${updated.id} ("${updated.name}").`);
              }}
              onError={(msg) => pushToast('err', msg)}
              onClose={() => setEditingLibrary(null)}
              onUnauthorized={onUnauthorized}
            />
          )}
        </>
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
          onRefreshJobs={() => void loadJobs({ silent: false })}
        />
      )}

      {activeTab === 'webhooks' && (
        <>
          <WebhookIngestPanel
            client={client}
            libraries={libraries}
            onIngested={(res) => {
              const prefixSummary =
                res.prefixes.length > 0 ? res.prefixes.join(', ') : `${res.prefixes.length} prefix`;
              pushToast(
                'ok',
                `Webhook ingest queued ${res.jobs_enqueued} job(s) for library #${res.library_id} (${prefixSummary}).`,
              );
              void loadJobs({ silent: true });
            }}
            onError={(msg) => pushToast('err', msg)}
            onUnauthorized={onUnauthorized}
          />

          <ScanHistoryPanel history={history} />
        </>
      )}

      <ConfirmDialog
        open={pendingDeleteLib !== null}
        title={`Delete Library "${pendingDeleteLib?.name ?? ''}"?`}
        description={
          pendingDeleteLib && (
            <>
              Deleting library <strong>{pendingDeleteLib.name}</strong> (
              <code>#{pendingDeleteLib.id}</code>) removes its catalog records and refreshes the
              search index. Source media files under <code>{pendingDeleteLib.storage_uri}</code>{' '}
              will not be modified.
            </>
          )
        }
        confirmLabel="Delete Library"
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
