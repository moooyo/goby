import { Fragment, useCallback, useEffect, useMemo, useRef, useState } from 'react';
import type { FormEvent } from 'react';
import { AdminApiError, formatBytes } from '../api/adminClient';
import type {
  AdminClient,
  BackgroundJob,
  JobState,
  LibraryKind,
  LibrarySummary,
  MetadataFormat,
  OrderingScheme,
  ScanLibraryResponse,
  WebhookIngestRequest,
  WebhookIngestResponse,
} from '../api/adminClient';
import { ConfirmDialog } from '../components/ConfirmDialog';
import { useToast } from '../components/ToastStack';
import { classifyWebhookIngestError } from '../lib/adminHelpers';

export interface LibrariesPageProps {
  client: AdminClient;
  realtimeTick?: number;
  onUnauthorized: () => void;
}

interface ScanHistoryEntry extends ScanLibraryResponse {
  requestedAt: string;
  force: boolean;
}

const LIBRARY_KINDS: ReadonlyArray<{ value: LibraryKind; label: string }> = [
  { value: 'movie', label: 'movie' },
  { value: 'tv', label: 'tv' },
  { value: 'music', label: 'music' },
  { value: 'mixed', label: 'mixed' },
];

const ORDERING_SCHEMES: ReadonlyArray<{ value: '' | OrderingScheme; label: string }> = [
  { value: '', label: 'Default (unchanged)' },
  { value: 'aired', label: 'aired' },
  { value: 'dvd', label: 'dvd' },
  { value: 'absolute', label: 'absolute' },
  { value: 'custom', label: 'custom' },
];

const EXPORT_CODECS: ReadonlyArray<{ value: MetadataFormat; label: string }> = [
  { value: 'goby', label: 'goby (JSON)' },
  { value: 'emby_nfo', label: 'emby_nfo (XML)' },
  { value: 'plex', label: 'plex (JSON)' },
];

const JOB_STATES: ReadonlyArray<{ value: '' | JobState; label: string }> = [
  { value: '', label: 'All states' },
  { value: 'queued', label: 'queued' },
  { value: 'running', label: 'running' },
  { value: 'done', label: 'done' },
  { value: 'failed', label: 'failed' },
];

const STANDARD_JOB_KINDS: readonly string[] = [
  'library_scan',
  'metadata_export',
  'metadata_import',
  'subtitle_extract',
  'build_media_index',
  'media_analysis',
  'blob_gc',
];

function jobStateBadgeClass(state: string): string {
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

function formatJobTimestamp(iso: string): string {
  if (!iso) {
    return '—';
  }
  const parsed = Date.parse(iso);
  if (!Number.isFinite(parsed)) {
    return iso;
  }
  return new Date(parsed).toLocaleTimeString();
}

function extractExportBlobKey(job: BackgroundJob): string | null {
  if (job.kind !== 'metadata_export' || job.state !== 'done') {
    return null;
  }
  const raw = job.payload?.blob_key;
  if (typeof raw === 'string' && raw.trim().length > 0) {
    return raw.trim();
  }
  return null;
}

function summarizeJobPayload(payload?: Record<string, unknown>): string[] {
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
  const [editName, setEditName] = useState('');
  const [editOrdering, setEditOrdering] = useState<'' | OrderingScheme>('');
  const [savingEdit, setSavingEdit] = useState(false);
  const [editFocusNonce, setEditFocusNonce] = useState(0);
  const editLibraryPanelRef = useRef<HTMLDivElement | null>(null);
  const editLibraryNameInputRef = useRef<HTMLInputElement | null>(null);

  // ConfirmDialog delete state
  const [pendingDeleteLib, setPendingDeleteLib] = useState<LibrarySummary | null>(null);
  const [deletingId, setDeletingId] = useState<number | null>(null);

  // Add library form
  const [newName, setNewName] = useState('');
  const [newKind, setNewKind] = useState<LibraryKind>('movie');
  const [newStorageUri, setNewStorageUri] = useState('');
  const [creating, setCreating] = useState(false);

  // Live background jobs panel
  const [jobs, setJobs] = useState<BackgroundJob[]>([]);
  const [initialJobsLoading, setInitialJobsLoading] = useState(true);
  const [manualJobsRefreshing, setManualJobsRefreshing] = useState(false);
  const [jobsAutoPoll, setJobsAutoPoll] = useState(true);
  const [jobStateFilter, setJobStateFilter] = useState<'' | JobState>('');
  const [jobKindFilter, setJobKindFilter] = useState('');
  const [expandedErrorJobId, setExpandedErrorJobId] = useState<number | null>(null);
  const [jobsError, setJobsError] = useState<string | null>(null);
  const [jobsLastUpdated, setJobsLastUpdated] = useState<string | null>(null);
  const jobsLoadedRef = useRef(false);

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

  const [error, setError] = useState<string | null>(null);
  const [success, setSuccess] = useState<string | null>(null);
  const [history, setHistory] = useState<ScanHistoryEntry[]>([]);

  // Targeted webhook ingest panel state
  const [webhookLibraryId, setWebhookLibraryId] = useState('');
  const [webhookPathsText, setWebhookPathsText] = useState('');
  const [webhookTokenInput, setWebhookTokenInput] = useState('');
  const [triggeringWebhook, setTriggeringWebhook] = useState(false);
  const [webhookResult, setWebhookResult] = useState<WebhookIngestResponse | null>(null);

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

  // Smoothly scroll below-table Edit Library panel into view and focus its first control.
  useEffect(() => {
    if (!editingLibrary || editFocusNonce === 0) {
      return;
    }
    editLibraryPanelRef.current?.scrollIntoView({ behavior: 'smooth', block: 'nearest' });
    editLibraryNameInputRef.current?.focus({ preventScroll: true });
  }, [editingLibrary, editFocusNonce]);

  const availableJobKinds = useMemo(() => {
    const set = new Set<string>(STANDARD_JOB_KINDS);
    for (const j of jobs) {
      if (j.kind) {
        set.add(j.kind);
      }
    }
    return Array.from(set).sort();
  }, [jobs]);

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
      setSuccess(msg);
      pushToast('ok', msg);
      void loadJobs({ silent: true });
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg = err instanceof Error ? err.message : 'Failed to enqueue library scan.';
      setError(msg);
      pushToast('err', msg);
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
      setSuccess(msg);
      pushToast('ok', msg);
      void loadJobs({ silent: true });
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg = err instanceof Error ? err.message : 'Failed to enqueue metadata export.';
      setError(msg);
      pushToast('err', msg);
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
      const msg = err instanceof Error ? err.message : 'Failed to download metadata export archive.';
      setJobsError(msg);
      pushToast('err', msg);
    } finally {
      clearBusy(busyKey);
    }
  }

  function startEditLibrary(lib: LibrarySummary) {
    setEditingLibrary(lib);
    setEditName(lib.name);
    setEditOrdering(lib.default_ordering_scheme ?? '');
    setError(null);
    setSuccess(null);
    setEditFocusNonce((n) => n + 1);
  }

  async function handleSaveLibraryEdit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (!editingLibrary) {
      return;
    }
    const trimmedName = editName.trim();
    if (!trimmedName) {
      setError('Library name is required.');
      return;
    }
    setSavingEdit(true);
    setError(null);
    setSuccess(null);
    try {
      const updated = await client.updateLibrary(editingLibrary.id, {
        name: trimmedName,
        default_ordering_scheme: editOrdering || undefined,
      });
      setLibraries((prev) => prev.map((lib) => (lib.id === updated.id ? updated : lib)));
      setEditingLibrary(null);
      const msg = `Updated library #${updated.id} ("${updated.name}").`;
      setSuccess(msg);
      pushToast('ok', msg);
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg = err instanceof Error ? err.message : 'Failed to update library.';
      setError(msg);
      pushToast('err', msg);
    } finally {
      setSavingEdit(false);
    }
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
      const msg = `Deleted library "${lib.name}" (#${lib.id}). Source media files on disk were not modified.`;
      setSuccess(msg);
      pushToast('ok', msg);
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg = err instanceof Error ? err.message : 'Failed to delete library.';
      setError(msg);
      pushToast('err', msg);
      setPendingDeleteLib(null);
    } finally {
      setDeletingId(null);
    }
  }

  async function handleCreateLibrary(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const trimmedName = newName.trim();
    const trimmedUri = newStorageUri.trim();
    if (!trimmedName || !trimmedUri) {
      setError('Library name and read-only path are required.');
      return;
    }

    setCreating(true);
    setError(null);
    setSuccess(null);
    try {
      const created = await client.createLibrary({
        name: trimmedName,
        kind: newKind,
        storage_uri: trimmedUri,
      });
      setNewName('');
      setNewStorageUri('');
      const msg = `Created library "${created.name}" (ID #${created.id}).`;
      setSuccess(msg);
      pushToast('ok', msg);
      await loadLibraries({ silent: true });
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg = err instanceof Error ? err.message : 'Failed to create library.';
      setError(msg);
      pushToast('err', msg);
    } finally {
      setCreating(false);
    }
  }

  async function handleTriggerWebhookIngest(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const paths = webhookPathsText
      .split(/\r?\n/)
      .map((line) => line.trim())
      .filter((line) => line.length > 0);
    if (paths.length === 0) {
      setError('Enter at least one relative or absolute media path for webhook ingest.');
      return;
    }

    const payload: WebhookIngestRequest = { paths };
    if (webhookLibraryId.trim()) {
      const parsedLibId = Number.parseInt(webhookLibraryId.trim(), 10);
      if (!Number.isSafeInteger(parsedLibId) || parsedLibId <= 0) {
        setError('Select a valid target library for webhook ingest.');
        return;
      }
      payload.library_id = parsedLibId;
    }

    setTriggeringWebhook(true);
    setError(null);
    setSuccess(null);
    const trimmedWebhookToken = webhookTokenInput.trim();
    try {
      const res = await client.triggerWebhookIngest(payload, trimmedWebhookToken || undefined);
      setWebhookResult(res);
      setWebhookPathsText('');
      const msg = `Webhook ingest queued ${res.jobs_enqueued} job(s) for library #${res.library_id} (${res.prefixes.length} prefix(es)).`;
      setSuccess(msg);
      pushToast('ok', msg);
      void loadJobs({ silent: true });
    } catch (err: unknown) {
      const classified = classifyWebhookIngestError(err, trimmedWebhookToken);
      if (classified.shouldLogout) {
        onUnauthorized();
        return;
      }
      setError(classified.message);
      pushToast('err', classified.message);
    } finally {
      setTriggeringWebhook(false);
    }
  }

  const webhookEndpointUrl =
    typeof window !== 'undefined'
      ? `${window.location.origin}/admin/v1/webhooks/ingest`
      : '/admin/v1/webhooks/ingest';

  const libsRefreshBusy = initialLibsLoading || manualLibsRefreshing;
  const jobsRefreshBusy = initialJobsLoading || manualJobsRefreshing;

  return (
    <section className="page">
      <header className="page-header">
        <div>
          <h1 className="page-title">Libraries &amp; Scan Jobs</h1>
          <p className="page-subtitle">
            Manage media libraries via <code>/admin/v1/libraries</code>, enqueue full or subpath scans, export metadata archives, and diagnose background jobs.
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

      <div className="panel">
        <div className="panel-header">
          <div>
            <h2 className="panel-title">Configured Libraries ({libraries.length})</h2>
            <p className="panel-subtitle">
              Any homogeneous node in the cluster can claim queued scans via PostgreSQL <code>SKIP LOCKED</code>.
            </p>
          </div>
          <div className="page-actions">
            <label className="checkbox-row" htmlFor="libraries-force-scan">
              <input
                id="libraries-force-scan"
                type="checkbox"
                checked={forceScan}
                onChange={(e) => setForceScan(e.target.checked)}
              />
              <span>Force CQRS refresh on scan</span>
            </label>
            <label className="inline-select-label" htmlFor="libraries-export-codec">
              <span>Export codec</span>
              <select
                id="libraries-export-codec"
                className="compact-select"
                value={exportCodec}
                onChange={(e) => setExportCodec(e.target.value as MetadataFormat)}
              >
                {EXPORT_CODECS.map((opt) => (
                  <option key={opt.value} value={opt.value}>
                    {opt.label}
                  </option>
                ))}
              </select>
            </label>
          </div>
        </div>

        {initialLibsLoading && libraries.length === 0 ? (
          <div className="empty-state">Loading libraries...</div>
        ) : libraries.length === 0 ? (
          <div className="empty-state">
            No libraries configured yet. Add your first read-only media path below.
          </div>
        ) : (
          <div className="table-wrap">
            <table className="data-table">
              <thead>
                <tr>
                  <th>ID</th>
                  <th>Name</th>
                  <th>Kind</th>
                  <th>Path</th>
                  <th>Items</th>
                  <th>Actions</th>
                </tr>
              </thead>
              <tbody>
                {libraries.map((lib) => {
                  const busy = busyActionKeys.has(`scan:${lib.id}`);
                  const exporting = busyActionKeys.has(`export:${lib.id}`);
                  const prefixOpen = expandedPrefixLibId === lib.id;
                  const prefixVal = scanPrefixes[lib.id] ?? '';

                  return (
                    <Fragment key={lib.id}>
                      <tr
                        className={
                          editingLibrary?.id === lib.id || prefixOpen ? 'is-selected' : undefined
                        }
                      >
                        <td className="mono">{lib.id}</td>
                        <td>
                          <strong>{lib.name}</strong>
                          {lib.default_ordering_scheme && (
                            <span className="badge badge-neutral">
                              {lib.default_ordering_scheme}
                            </span>
                          )}
                          {prefixVal.trim() && (
                            <span
                              className="badge badge-warn"
                              title={`Subpath draft: ${prefixVal.trim()} (used only by Scan Subpath)`}
                            >
                              subpath draft
                            </span>
                          )}
                        </td>
                        <td>
                          <span className="badge badge-acc">{lib.kind}</span>
                        </td>
                        <td className="mono">{lib.storage_uri}</td>
                        <td className="mono">{lib.item_count}</td>
                        <td>
                          <div className="action-row">
                            <button
                              type="button"
                              className="btn btn-primary btn-sm"
                              title="Trigger a full library scan"
                              disabled={busy}
                              onClick={() => void handleScanLibrary(lib, forceScan, '')}
                            >
                              {busy ? 'Scanning...' : 'Scan'}
                            </button>
                            <button
                              type="button"
                              className="btn btn-ghost btn-sm"
                              aria-expanded={prefixOpen}
                              onClick={() =>
                                setExpandedPrefixLibId((prev) => (prev === lib.id ? null : lib.id))
                              }
                            >
                              {prefixOpen ? 'Hide Subpath' : 'Subpath'}
                            </button>
                            <button
                              type="button"
                              className="btn btn-ghost btn-sm"
                              disabled={exporting}
                              onClick={() => void handleExportLibraryMetadata(lib)}
                            >
                              {exporting ? 'Exporting...' : 'Export Metadata'}
                            </button>
                            <button
                              type="button"
                              className="btn btn-ghost btn-sm"
                              onClick={() => startEditLibrary(lib)}
                            >
                              Edit
                            </button>
                            <button
                              type="button"
                              className="btn btn-danger btn-sm"
                              disabled={deletingId === lib.id}
                              onClick={() => setPendingDeleteLib(lib)}
                            >
                              Delete
                            </button>
                          </div>
                        </td>
                      </tr>

                      {prefixOpen && (
                        <tr className="subpanel-row">
                          <td colSpan={6}>
                            <div className="subpanel">
                              <div className="inline-form">
                                <div className="field field-grow">
                                  <label htmlFor={`lib-prefix-${lib.id}`}>
                                    Targeted Subpath Prefix for {lib.name} (relative to{' '}
                                    <code>{lib.storage_uri}</code>)
                                  </label>
                                  <input
                                    id={`lib-prefix-${lib.id}`}
                                    type="text"
                                    className="prefix-input"
                                    aria-label={`Scan subpath prefix for ${lib.name}`}
                                    placeholder="e.g. Action/2025"
                                    value={prefixVal}
                                    onChange={(e) =>
                                      setScanPrefixes((prev) => ({
                                        ...prev,
                                        [lib.id]: e.target.value,
                                      }))
                                    }
                                    disabled={busy}
                                  />
                                </div>
                                <button
                                  type="button"
                                  className="btn btn-primary btn-sm"
                                  disabled={busy || !prefixVal.trim()}
                                  onClick={() => void handleScanLibrary(lib, forceScan, prefixVal)}
                                >
                                  {busy ? 'Scanning...' : 'Scan Subpath'}
                                </button>
                                {prefixVal && (
                                  <button
                                    type="button"
                                    className="btn btn-ghost btn-sm"
                                    disabled={busy}
                                    onClick={() =>
                                      setScanPrefixes((prev) => ({ ...prev, [lib.id]: '' }))
                                    }
                                  >
                                    Clear
                                  </button>
                                )}
                              </div>
                            </div>
                          </td>
                        </tr>
                      )}
                    </Fragment>
                  );
                })}
              </tbody>
            </table>
          </div>
        )}
      </div>

      {editingLibrary && (
        <div ref={editLibraryPanelRef} className="panel panel-highlight">
          <div className="panel-header">
            <div>
              <h2 className="panel-title">
                Edit Library: {editingLibrary.name} (#{editingLibrary.id})
              </h2>
              <p className="panel-subtitle">
                Calls <code>PATCH /admin/v1/libraries/{editingLibrary.id}</code>.
              </p>
            </div>
            <button
              type="button"
              className="btn btn-ghost btn-sm"
              onClick={() => setEditingLibrary(null)}
            >
              Close
            </button>
          </div>

          <form className="form-grid" onSubmit={handleSaveLibraryEdit}>
            <div className="field">
              <label htmlFor="edit-library-name">Library Name</label>
              <input
                ref={editLibraryNameInputRef}
                id="edit-library-name"
                type="text"
                value={editName}
                onChange={(e) => setEditName(e.target.value)}
                disabled={savingEdit}
                required
              />
            </div>

            <div className="field">
              <label htmlFor="edit-library-ordering">Default Ordering Scheme (optional)</label>
              <select
                id="edit-library-ordering"
                value={editOrdering}
                onChange={(e) => setEditOrdering(e.target.value as '' | OrderingScheme)}
                disabled={savingEdit}
              >
                {ORDERING_SCHEMES.map((opt) => (
                  <option key={opt.value || 'default'} value={opt.value}>
                    {opt.label}
                  </option>
                ))}
              </select>
            </div>

            <div className="form-actions field-wide">
              <button type="submit" className="btn btn-primary" disabled={savingEdit}>
                {savingEdit ? 'Saving...' : 'Save Library'}
              </button>
            </div>
          </form>
        </div>
      )}

      <div className="panel">
        <div className="panel-header">
          <div>
            <h2 className="panel-title">Background Jobs ({jobs.length})</h2>
            <p className="panel-subtitle">
              Live queue snapshot from <code>GET /admin/v1/jobs</code>
              {jobsLastUpdated ? ` · updated at ${jobsLastUpdated}` : ''}
            </p>
          </div>
          <div className="page-actions">
            <label className="inline-select-label" htmlFor="jobs-state-filter">
              <span>State</span>
              <select
                id="jobs-state-filter"
                className="compact-select"
                value={jobStateFilter}
                onChange={(e) => setJobStateFilter(e.target.value as '' | JobState)}
              >
                {JOB_STATES.map((opt) => (
                  <option key={opt.value || 'all'} value={opt.value}>
                    {opt.label}
                  </option>
                ))}
              </select>
            </label>
            <label className="inline-select-label" htmlFor="jobs-kind-filter">
              <span>Kind</span>
              <select
                id="jobs-kind-filter"
                className="compact-select"
                value={jobKindFilter}
                onChange={(e) => setJobKindFilter(e.target.value)}
              >
                <option value="">All kinds</option>
                {availableJobKinds.map((kind) => (
                  <option key={kind} value={kind}>
                    {kind}
                  </option>
                ))}
              </select>
            </label>
            <label className="checkbox-row" htmlFor="jobs-auto-poll">
              <input
                id="jobs-auto-poll"
                type="checkbox"
                checked={jobsAutoPoll}
                onChange={(e) => setJobsAutoPoll(e.target.checked)}
              />
              <span>Auto-poll (5s)</span>
            </label>
            <button
              type="button"
              className="btn btn-ghost btn-sm"
              onClick={() => void loadJobs({ silent: false })}
              disabled={jobsRefreshBusy}
            >
              {jobsRefreshBusy ? 'Refreshing...' : 'Refresh Jobs'}
            </button>
          </div>
        </div>

        {jobsError && (
          <div className="alert alert-warn" role="alert">
            {jobsError}
          </div>
        )}

        {jobs.length === 0 ? (
          <div className="empty-state">
            {initialJobsLoading
              ? 'Loading background jobs...'
              : jobStateFilter || jobKindFilter
                ? 'No background jobs match the active filters.'
                : 'No recent background jobs found.'}
          </div>
        ) : (
          <div className="table-wrap">
            <table className="data-table">
              <thead>
                <tr>
                  <th>Job ID</th>
                  <th>Kind</th>
                  <th>Resource &amp; Context</th>
                  <th>State</th>
                  <th>Attempts</th>
                  <th>Updated</th>
                  <th>Diagnostics / Output</th>
                </tr>
              </thead>
              <tbody>
                {jobs.map((job) => {
                  const payloadParts = summarizeJobPayload(job.payload);
                  const exportBlobKey = extractExportBlobKey(job);
                  const hasError = Boolean(job.last_error && job.last_error.trim().length > 0);
                  const errorExpanded = expandedErrorJobId === job.id;
                  const downloading = busyActionKeys.has(`download:${job.id}`);

                  return (
                    <Fragment key={job.id}>
                      <tr>
                        <td className="mono">#{job.id}</td>
                        <td className="mono">{job.kind}</td>
                        <td>
                          <div className="mono">{job.resource_key}</div>
                          {payloadParts.length > 0 && (
                            <div className="tag-row" style={{ marginTop: 4 }}>
                              {payloadParts.map((part) => (
                                <span key={part} className="badge badge-neutral">
                                  {part}
                                </span>
                              ))}
                            </div>
                          )}
                        </td>
                        <td>
                          <span className={`badge ${jobStateBadgeClass(job.state)}`}>
                            {job.state}
                          </span>
                        </td>
                        <td className="mono">
                          {job.attempts}/{job.max_attempts}
                        </td>
                        <td className="mono">{formatJobTimestamp(job.updated_at)}</td>
                        <td>
                          <div className="action-row">
                            {exportBlobKey && (
                              <button
                                type="button"
                                className="btn btn-primary btn-sm"
                                disabled={downloading}
                                onClick={() => void handleDownloadExportArchive(job, exportBlobKey)}
                              >
                                {downloading ? 'Downloading...' : 'Download Archive'}
                              </button>
                            )}
                            {hasError && (
                              <button
                                type="button"
                                className="btn btn-danger btn-sm"
                                aria-expanded={errorExpanded}
                                onClick={() =>
                                  setExpandedErrorJobId((prev) => (prev === job.id ? null : job.id))
                                }
                              >
                                {errorExpanded ? 'Hide Error' : 'Inspect Error'}
                              </button>
                            )}
                            {!exportBlobKey && !hasError && (
                              <span className="muted-mono">—</span>
                            )}
                          </div>
                          {hasError && !errorExpanded && (
                            <div className="job-error-preview" title={job.last_error}>
                              {job.last_error && job.last_error.length > 72
                                ? `${job.last_error.slice(0, 72)}…`
                                : job.last_error}
                            </div>
                          )}
                        </td>
                      </tr>

                      {hasError && errorExpanded && (
                        <tr className="subpanel-row">
                          <td colSpan={7}>
                            <div className="job-error-box" role="alert">
                              <div className="job-error-box-header">
                                <strong>Last Error — Job #{job.id}</strong>
                                <span className="muted-mono">
                                  attempt {job.attempts}/{job.max_attempts}
                                </span>
                              </div>
                              <pre className="code-viewer code-viewer-sm">{job.last_error}</pre>
                            </div>
                          </td>
                        </tr>
                      )}
                    </Fragment>
                  );
                })}
              </tbody>
            </table>
          </div>
        )}
      </div>

      <div className="panel">
        <div className="panel-header">
          <div>
            <h2 className="panel-title">Add Library</h2>
            <p className="panel-subtitle">
              Register a read-only media root via <code>POST /admin/v1/libraries</code>.
            </p>
          </div>
        </div>

        <form className="form-grid" onSubmit={handleCreateLibrary}>
          <div className="field">
            <label htmlFor="create-library-name">Library name</label>
            <input
              id="create-library-name"
              type="text"
              placeholder="e.g. TV Shows"
              value={newName}
              onChange={(e) => setNewName(e.target.value)}
              disabled={creating}
              required
            />
          </div>

          <div className="field">
            <label htmlFor="create-library-kind">Kind</label>
            <select
              id="create-library-kind"
              value={newKind}
              onChange={(e) => setNewKind(e.target.value as LibraryKind)}
              disabled={creating}
            >
              {LIBRARY_KINDS.map((opt) => (
                <option key={opt.value} value={opt.value}>
                  {opt.label}
                </option>
              ))}
            </select>
          </div>

          <div className="field field-wide">
            <label htmlFor="create-library-path">Read-only path</label>
            <input
              id="create-library-path"
              type="text"
              placeholder="/media/shows"
              value={newStorageUri}
              onChange={(e) => setNewStorageUri(e.target.value)}
              disabled={creating}
              required
            />
          </div>

          <div className="form-actions field-wide">
            <button type="submit" className="btn btn-primary" disabled={creating}>
              {creating ? 'Adding...' : 'Add library'}
            </button>
          </div>
        </form>
      </div>

      <div className="panel">
        <div className="panel-header">
          <div>
            <h2 className="panel-title">Targeted Webhook Ingest</h2>
            <p className="panel-subtitle">
              Trigger event-driven subpath scans via <code>POST /admin/v1/webhooks/ingest</code> or connect Radarr, Sonarr, and Lidarr directly.
            </p>
          </div>
        </div>

        <div className="split-grid">
          <div className="subpanel">
            <div>
              <h3 className="subpanel-title">Dispatch Targeted Prefix Scan</h3>
              <p className="panel-subtitle">
                Provide relative paths with a target library or absolute paths under a configured library root.
              </p>
            </div>

            <form className="form-stack" onSubmit={handleTriggerWebhookIngest}>
              <div className="field">
                <label htmlFor="webhook-library-select">Target Library (required for relative paths)</label>
                <select
                  id="webhook-library-select"
                  value={webhookLibraryId}
                  onChange={(e) => setWebhookLibraryId(e.target.value)}
                  disabled={triggeringWebhook}
                >
                  <option value="">Auto-detect from absolute paths</option>
                  {libraries.map((lib) => (
                    <option key={lib.id} value={String(lib.id)}>
                      #{lib.id} · {lib.name} ({lib.storage_uri})
                    </option>
                  ))}
                </select>
              </div>

              <div className="field">
                <label htmlFor="webhook-paths">Paths (one per line)</label>
                <textarea
                  id="webhook-paths"
                  rows={4}
                  className="mono"
                  placeholder={'Action/Dune (2021)/Dune.mkv\nSci-Fi/Arrival (2016)'}
                  value={webhookPathsText}
                  onChange={(e) => setWebhookPathsText(e.target.value)}
                  disabled={triggeringWebhook}
                  required
                />
              </div>

              <div className="field">
                <label htmlFor="webhook-token">Optional Webhook Token (X-Webhook-Token)</label>
                <input
                  id="webhook-token"
                  type="password"
                  autoComplete="off"
                  placeholder="Leave blank to use current admin Bearer session"
                  value={webhookTokenInput}
                  onChange={(e) => setWebhookTokenInput(e.target.value)}
                  disabled={triggeringWebhook}
                />
              </div>

              <div className="action-row">
                <button
                  type="submit"
                  className="btn btn-primary"
                  disabled={triggeringWebhook || !webhookPathsText.trim()}
                >
                  {triggeringWebhook ? 'Dispatching...' : 'Trigger Webhook Ingest'}
                </button>
              </div>
            </form>

            {webhookResult && (
              <div className="alert alert-ok" role="status">
                Library <code>#{webhookResult.library_id}</code> · enqueued{' '}
                <strong>{webhookResult.jobs_enqueued}</strong> job(s) for prefixes:{' '}
                <code>{webhookResult.prefixes.join(', ') || '—'}</code>
              </div>
            )}
          </div>

          <div className="subpanel">
            <div>
              <h3 className="subpanel-title">Radarr / Sonarr / Native Endpoint</h3>
              <p className="panel-subtitle">
                Configure external media managers to POST directly to this node (or any node behind your reverse proxy).
              </p>
            </div>

            <pre className="code-viewer code-viewer-sm">
              {[
                `POST ${webhookEndpointUrl}`,
                'Content-Type: application/json',
                '# Auth (choose one):',
                'X-Webhook-Token: <GOBY_WEBHOOK_TOKEN>',
                'X-Api-Key: <GOBY_WEBHOOK_TOKEN>',
                'Authorization: Bearer <GOBY_WEBHOOK_TOKEN or Admin Token>',
                '',
                '# Native targeted payload:',
                JSON.stringify(
                  {
                    library_id: libraries[0]?.id ?? 1,
                    paths: ['Movies/Dune (2021)/Dune.mkv'],
                  },
                  null,
                  2,
                ),
                '',
                '# Radarr / Sonarr / Lidarr: point Custom Webhook URL directly',
                '# to the endpoint above (supports Download / Upgrade / Rename / Test).',
              ].join('\n')}
            </pre>
          </div>
        </div>
      </div>

      <div className="panel">
        <div className="panel-header">
          <div>
            <h2 className="panel-title">Triggered Scan Log</h2>
            <p className="panel-subtitle">Jobs submitted during this administration session</p>
          </div>
        </div>

        {history.length === 0 ? (
          <div className="empty-state">No library scans have been triggered in this session.</div>
        ) : (
          <div className="table-wrap">
            <table className="data-table">
              <thead>
                <tr>
                  <th>Time</th>
                  <th>Library ID</th>
                  <th>Job ID</th>
                  <th>Kind</th>
                  <th>Prefix</th>
                  <th>Force</th>
                  <th>Queue Result</th>
                </tr>
              </thead>
              <tbody>
                {history.map((entry, idx) => (
                  <tr key={`${entry.job_id}-${idx}`}>
                    <td className="mono">{entry.requestedAt}</td>
                    <td className="mono">{entry.library_id}</td>
                    <td className="mono">#{entry.job_id}</td>
                    <td className="mono">{entry.kind}</td>
                    <td className="mono">{entry.prefix || '—'}</td>
                    <td>{entry.force ? 'Yes' : 'No'}</td>
                    <td>
                      <span className={`badge ${entry.enqueued ? 'badge-ok' : 'badge-warn'}`}>
                        {entry.enqueued ? 'enqueued' : 'deduplicated'}
                      </span>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </div>

      <ConfirmDialog
        open={pendingDeleteLib !== null}
        title={`Delete Library "${pendingDeleteLib?.name ?? ''}"?`}
        description={
          pendingDeleteLib && (
            <>
              Deleting library <strong>{pendingDeleteLib.name}</strong> (<code>#{pendingDeleteLib.id}</code>)
              removes its catalog records and evicts its CQRS shard across the cluster. Source media
              files under <code>{pendingDeleteLib.storage_uri}</code> will not be modified.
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
