import { useCallback, useEffect, useRef, useState } from 'react';
import { AdminApiError } from '../api/adminClient';
import type {
  AdminClient,
  BackgroundJob,
  JobState,
  LibrarySummary,
  MetadataFormat,
} from '../api/adminClient';
import { ConfirmDialog } from '../components/ConfirmDialog';
import { useToast } from '../components/ToastStack';
import { BackgroundJobsPanel } from './libraries/BackgroundJobsPanel';
import { LibrariesTablePanel } from './libraries/LibrariesTablePanel';
import { LibraryCreatePanel } from './libraries/LibraryCreatePanel';
import { LibraryEditPanel } from './libraries/LibraryEditPanel';
import { ScanHistoryPanel } from './libraries/ScanHistoryPanel';
import { WebhookIngestPanel } from './libraries/WebhookIngestPanel';
import type { ScanHistoryEntry } from './libraries/librariesHelpers';

export interface LibrariesPageProps {
  client: AdminClient;
  realtimeTick?: number;
  onUnauthorized: () => void;
}

export function LibrariesPage({ client, realtimeTick = 0, onUnauthorized }: LibrariesPageProps) {
  const { pushToast } = useToast();
  const [libraries, setLibraries] = useState<LibrarySummary[]>([]);
  const [initialLibsLoading, setInitialLibsLoading] = useState(true);
  const [manualLibsRefreshing, setManualLibsRefreshing] = useState(false);
  const [busyActionKeys, setBusyActionKeys] = useState<ReadonlySet<string>>(() => new Set());
  const [exportCodec, setExportCodec] = useState<MetadataFormat>('goby');
  const [forceScan, setForceScan] = useState(false);
  const [expandedPrefixLibId, setExpandedPrefixLibId] = useState<number | null>(null);
  const [scanPrefixes, setScanPrefixes] = useState<Record<number, string>>({});
  const libsLoadedRef = useRef(false);

  // Edit library panel state
  const [editingLibrary, setEditingLibrary] = useState<LibrarySummary | null>(null);
  const [editFocusNonce, setEditFocusNonce] = useState(0);

  // ConfirmDialog delete state
  const [pendingDeleteLib, setPendingDeleteLib] = useState<LibrarySummary | null>(null);
  const [deletingId, setDeletingId] = useState<number | null>(null);

  // Live background jobs panel
  const [jobs, setJobs] = useState<BackgroundJob[]>([]);
  const [initialJobsLoading, setInitialJobsLoading] = useState(true);
  const [manualJobsRefreshing, setManualJobsRefreshing] = useState(false);
  const [jobsAutoPoll, setJobsAutoPoll] = useState(true);
  const [jobStateFilter, setJobStateFilter] = useState<'' | JobState>('');
  const [jobKindFilter, setJobKindFilter] = useState('');
  const [jobsError, setJobsError] = useState<string | null>(null);
  const [jobsLastUpdated, setJobsLastUpdated] = useState<string | null>(null);
  const jobsLoadedRef = useRef(false);

  const [error, setError] = useState<string | null>(null);
  const [success, setSuccess] = useState<string | null>(null);
  const [history, setHistory] = useState<ScanHistoryEntry[]>([]);

  const reportError = useCallback(
    (msg: string | null, toast = false) => {
      setError(msg);
      if (msg && toast) {
        pushToast('err', msg);
      }
    },
    [pushToast],
  );

  const reportSuccess = useCallback(
    (msg: string | null, toast = false) => {
      setSuccess(msg);
      if (msg && toast) {
        pushToast('ok', msg);
      }
    },
    [pushToast],
  );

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
        setError(null);
      }
      try {
        const res = await client.listLibraries();
        libsLoadedRef.current = true;
        setLibraries(res.libraries);
        if (silent) {
          setError(null);
        }
      } catch (err: unknown) {
        if (err instanceof AdminApiError && err.status === 401) {
          onUnauthorized();
          return;
        }
        setError(err instanceof Error ? err.message : 'Failed to load libraries.');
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
      try {
        const res = await client.listJobs({
          limit: 50,
          state: jobStateFilter || undefined,
          kind: jobKindFilter || undefined,
        });
        jobsLoadedRef.current = true;
        setJobs(res.jobs ?? []);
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
    setError(null);
    setSuccess(null);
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
        ? `Enqueued distributed scan job #${res.job_id} for "${library.name}"${scopeLabel}.`
        : `Deduplicated scan for "${library.name}"${scopeLabel} (existing job #${res.job_id}).`;
      reportSuccess(msg, true);
      void loadJobs({ silent: true });
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg = err instanceof Error ? err.message : 'Failed to enqueue library scan.';
      reportError(msg, true);
    } finally {
      clearBusy(busyKey);
    }
  }

  async function handleExportLibraryMetadata(library: LibrarySummary) {
    const busyKey = `export:${library.id}`;
    markBusy(busyKey);
    setError(null);
    setSuccess(null);
    try {
      const res = await client.exportLibraryMetadata(library.id, { codec: exportCodec });
      const msg = res.enqueued
        ? `Enqueued metadata export job #${res.job_id} (${res.codec}) for "${library.name}".`
        : `Metadata export for "${library.name}" (${res.codec}) already queued as job #${res.job_id}.`;
      reportSuccess(msg, true);
      void loadJobs({ silent: true });
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg = err instanceof Error ? err.message : 'Failed to enqueue metadata export.';
      reportError(msg, true);
    } finally {
      clearBusy(busyKey);
    }
  }

  async function handleDownloadExportArchive(job: BackgroundJob, blobKey: string) {
    const busyKey = `download:${job.id}`;
    markBusy(busyKey);
    setJobsError(null);
    try {
      const { blob, filename } = await client.downloadMetadataExport(blobKey);
      const url = URL.createObjectURL(blob);
      const link = document.createElement('a');
      link.href = url;
      link.download = filename;
      document.body.appendChild(link);
      link.click();
      link.remove();
      URL.revokeObjectURL(url);
      pushToast('ok', `Downloaded archive ${filename}.`);
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg =
        err instanceof Error ? err.message : 'Failed to download metadata export archive.';
      setJobsError(msg);
      pushToast('err', msg);
    } finally {
      clearBusy(busyKey);
    }
  }

  function startEditLibrary(lib: LibrarySummary) {
    setEditingLibrary(lib);
    setError(null);
    setSuccess(null);
    setEditFocusNonce((n) => n + 1);
  }

  async function executeDeleteLibrary(lib: LibrarySummary) {
    setDeletingId(lib.id);
    setError(null);
    setSuccess(null);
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
      reportSuccess(
        `Deleted library "${lib.name}" (#${lib.id}). Source media files on disk were not modified.`,
        true,
      );
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg = err instanceof Error ? err.message : 'Failed to delete library.';
      reportError(msg, true);
      setPendingDeleteLib(null);
    } finally {
      setDeletingId(null);
    }
  }

  const libsRefreshBusy = initialLibsLoading || manualLibsRefreshing;
  const jobsRefreshBusy = initialJobsLoading || manualJobsRefreshing;

  return (
    <section className="page">
      <header className="page-header">
        <div>
          <h1 className="page-title">Libraries &amp; Scan Jobs</h1>
          <p className="page-subtitle">
            Manage media libraries via <code>/admin/v1/libraries</code>, enqueue full or subpath
            scans, export metadata archives, and diagnose background jobs.
          </p>
        </div>
        <div className="page-actions">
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

      {error && (
        <div className="alert alert-err" role="alert">
          {error}
        </div>
      )}
      {success && (
        <div className="alert alert-ok" role="status">
          {success}
        </div>
      )}

      <LibrariesTablePanel
        libraries={libraries}
        initialLoading={initialLibsLoading}
        forceScan={forceScan}
        onForceScanChange={setForceScan}
        exportCodec={exportCodec}
        onExportCodecChange={setExportCodec}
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
        onScanLibrary={(lib, force, prefix) => void handleScanLibrary(lib, force, prefix)}
        onExportLibraryMetadata={(lib) => void handleExportLibraryMetadata(lib)}
        onStartEditLibrary={startEditLibrary}
        onRequestDeleteLibrary={setPendingDeleteLib}
      />

      {editingLibrary && (
        <LibraryEditPanel
          client={client}
          library={editingLibrary}
          focusNonce={editFocusNonce}
          onUpdated={(updated) => {
            setLibraries((prev) => prev.map((lib) => (lib.id === updated.id ? updated : lib)));
            setEditingLibrary(null);
            reportSuccess(`Updated library #${updated.id} ("${updated.name}").`, true);
          }}
          onError={reportError}
          onClearSuccess={() => setSuccess(null)}
          onClose={() => setEditingLibrary(null)}
          onUnauthorized={onUnauthorized}
        />
      )}

      <BackgroundJobsPanel
        jobs={jobs}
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
        busyActionKeys={busyActionKeys}
        onRefreshJobs={() => void loadJobs({ silent: false })}
        onDownloadExportArchive={(job, blobKey) => void handleDownloadExportArchive(job, blobKey)}
      />

      <LibraryCreatePanel
        client={client}
        onCreated={async (created) => {
          reportSuccess(`Created library "${created.name}" (ID #${created.id}).`, true);
          await loadLibraries({ silent: true });
        }}
        onError={reportError}
        onClearSuccess={() => setSuccess(null)}
        onUnauthorized={onUnauthorized}
      />

      <WebhookIngestPanel
        client={client}
        libraries={libraries}
        onIngested={(res) => {
          reportSuccess(
            `Webhook ingest queued ${res.jobs_enqueued} job(s) for library #${res.library_id} (${res.prefixes.length} prefix(es)).`,
            true,
          );
          void loadJobs({ silent: true });
        }}
        onError={reportError}
        onClearSuccess={() => setSuccess(null)}
        onUnauthorized={onUnauthorized}
      />

      <ScanHistoryPanel history={history} />

      <ConfirmDialog
        open={pendingDeleteLib !== null}
        title={`Delete Library "${pendingDeleteLib?.name ?? ''}"?`}
        description={
          pendingDeleteLib && (
            <>
              Deleting library <strong>{pendingDeleteLib.name}</strong> (
              <code>#{pendingDeleteLib.id}</code>) removes its catalog records and evicts its CQRS
              shard across the cluster. Source media files under{' '}
              <code>{pendingDeleteLib.storage_uri}</code> will not be modified.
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
