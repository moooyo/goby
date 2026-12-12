import { useCallback, useEffect, useState } from 'react';
import type { FormEvent } from 'react';
import { AdminApiError } from '../api/adminClient';
import type {
  AdminClient,
  BackgroundJob,
  LibraryKind,
  LibrarySummary,
  OrderingScheme,
  ScanLibraryResponse,
  WebhookIngestRequest,
  WebhookIngestResponse,
} from '../api/adminClient';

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

export function LibrariesPage({ client, realtimeTick = 0, onUnauthorized }: LibrariesPageProps) {
  const [libraries, setLibraries] = useState<LibrarySummary[]>([]);
  const [loading, setLoading] = useState(true);
  const [scanningId, setScanningId] = useState<number | null>(null);
  const [forceScan, setForceScan] = useState(false);
  const [scanPrefixes, setScanPrefixes] = useState<Record<number, string>>({});

  // Edit library panel state
  const [editingLibrary, setEditingLibrary] = useState<LibrarySummary | null>(null);
  const [editName, setEditName] = useState('');
  const [editOrdering, setEditOrdering] = useState<'' | OrderingScheme>('');
  const [savingEdit, setSavingEdit] = useState(false);

  // Explicit delete confirmation state
  const [confirmDeleteId, setConfirmDeleteId] = useState<number | null>(null);
  const [deletingId, setDeletingId] = useState<number | null>(null);

  // Add library form
  const [newName, setNewName] = useState('');
  const [newKind, setNewKind] = useState<LibraryKind>('movie');
  const [newStorageUri, setNewStorageUri] = useState('');
  const [creating, setCreating] = useState(false);

  // Live background jobs panel
  const [jobs, setJobs] = useState<BackgroundJob[]>([]);
  const [jobsLoading, setJobsLoading] = useState(true);
  const [jobsAutoPoll, setJobsAutoPoll] = useState(true);
  const [jobsError, setJobsError] = useState<string | null>(null);
  const [jobsLastUpdated, setJobsLastUpdated] = useState<string | null>(null);

  const [error, setError] = useState<string | null>(null);
  const [success, setSuccess] = useState<string | null>(null);
  const [history, setHistory] = useState<ScanHistoryEntry[]>([]);

  // Targeted webhook ingest panel state
  const [webhookLibraryId, setWebhookLibraryId] = useState('');
  const [webhookPathsText, setWebhookPathsText] = useState('');
  const [webhookTokenInput, setWebhookTokenInput] = useState('');
  const [triggeringWebhook, setTriggeringWebhook] = useState(false);
  const [webhookResult, setWebhookResult] = useState<WebhookIngestResponse | null>(null);

  const loadLibraries = useCallback(async () => {
    setLoading(true);
    setError(null);
    try {
      const res = await client.listLibraries();
      setLibraries(res.libraries);
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      setError(err instanceof Error ? err.message : 'Failed to load libraries.');
    } finally {
      setLoading(false);
    }
  }, [client, onUnauthorized]);

  const loadJobs = useCallback(async () => {
    setJobsLoading(true);
    setJobsError(null);
    try {
      const res = await client.listJobs(50);
      setJobs(res.jobs ?? []);
      setJobsLastUpdated(new Date().toLocaleTimeString());
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      setJobsError(err instanceof Error ? err.message : 'Failed to load background jobs.');
    } finally {
      setJobsLoading(false);
    }
  }, [client, onUnauthorized]);

  useEffect(() => {
    void loadLibraries();
    void loadJobs();
  }, [loadLibraries, loadJobs, realtimeTick]);

  useEffect(() => {
    if (!jobsAutoPoll) {
      return undefined;
    }
    const timer = window.setInterval(() => {
      void loadJobs();
    }, 5000);
    return () => window.clearInterval(timer);
  }, [jobsAutoPoll, loadJobs]);

  async function handleScanLibrary(library: LibrarySummary, force: boolean) {
    setScanningId(library.id);
    setError(null);
    setSuccess(null);
    const prefix = (scanPrefixes[library.id] ?? '').trim();
    try {
      const res = await client.enqueueLibraryScan(library.id, {
        force,
        prefix: prefix || undefined,
      });
      setHistory((prev) => [
        { ...res, prefix: res.prefix || prefix || undefined, force, requestedAt: new Date().toLocaleTimeString() },
        ...prev,
      ]);
      const scopeLabel = prefix ? ` (prefix "${prefix}")` : '';
      setSuccess(
        res.enqueued
          ? `Enqueued distributed scan job #${res.job_id} for "${library.name}"${scopeLabel}.`
          : `Deduplicated scan for "${library.name}"${scopeLabel} (existing job #${res.job_id}).`,
      );
      void loadJobs();
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      setError(err instanceof Error ? err.message : 'Failed to enqueue library scan.');
    } finally {
      setScanningId(null);
    }
  }

  function startEditLibrary(lib: LibrarySummary) {
    setEditingLibrary(lib);
    setEditName(lib.name);
    setEditOrdering(lib.default_ordering_scheme ?? '');
    setConfirmDeleteId(null);
    setError(null);
    setSuccess(null);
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
      setSuccess(`Updated library #${updated.id} ("${updated.name}").`);
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      setError(err instanceof Error ? err.message : 'Failed to update library.');
    } finally {
      setSavingEdit(false);
    }
  }

  async function handleConfirmDeleteLibrary(lib: LibrarySummary) {
    setDeletingId(lib.id);
    setError(null);
    setSuccess(null);
    try {
      await client.deleteLibrary(lib.id);
      setLibraries((prev) => prev.filter((entry) => entry.id !== lib.id));
      if (editingLibrary?.id === lib.id) {
        setEditingLibrary(null);
      }
      setConfirmDeleteId(null);
      setSuccess(`Deleted library "${lib.name}" (#${lib.id}). Source media files on disk were not modified.`);
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      setError(err instanceof Error ? err.message : 'Failed to delete library.');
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
      setSuccess(`Created library "${created.name}" (ID #${created.id}).`);
      await loadLibraries();
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      setError(err instanceof Error ? err.message : 'Failed to create library.');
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
    try {
      const res = await client.triggerWebhookIngest(payload, webhookTokenInput || undefined);
      setWebhookResult(res);
      setWebhookPathsText('');
      setSuccess(
        `Webhook ingest queued ${res.jobs_enqueued} job(s) for library #${res.library_id} (${res.prefixes.length} prefix(es)).`,
      );
      void loadJobs();
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      setError(err instanceof Error ? err.message : 'Failed to trigger webhook ingest.');
    } finally {
      setTriggeringWebhook(false);
    }
  }

  const webhookEndpointUrl =
    typeof window !== 'undefined'
      ? `${window.location.origin}/admin/v1/webhooks/ingest`
      : '/admin/v1/webhooks/ingest';

  return (
    <section className="page">
      <header className="page-header">
        <div>
          <h1 className="page-title">Libraries & Scan Jobs</h1>
          <p className="page-subtitle">
            Manage media libraries via <code>/admin/v1/libraries</code>, enqueue full or subpath scans, and observe background jobs.
          </p>
        </div>
        <div className="page-actions">
          <button
            type="button"
            className="btn btn-ghost"
            onClick={() => {
              void loadLibraries();
              void loadJobs();
            }}
            disabled={loading && jobsLoading}
          >
            {loading ? 'Refreshing...' : 'Refresh'}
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
          <label className="checkbox-row" htmlFor="libraries-force-scan">
            <input
              id="libraries-force-scan"
              type="checkbox"
              checked={forceScan}
              onChange={(e) => setForceScan(e.target.checked)}
            />
            <span>Force CQRS refresh on scan</span>
          </label>
        </div>

        {loading && libraries.length === 0 ? (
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
                  <th>Scan & Manage</th>
                </tr>
              </thead>
              <tbody>
                {libraries.map((lib) => {
                  const busy = scanningId === lib.id;
                  const deleting = deletingId === lib.id;
                  const confirmingDelete = confirmDeleteId === lib.id;
                  const prefixVal = scanPrefixes[lib.id] ?? '';

                  return (
                    <tr
                      key={lib.id}
                      className={editingLibrary?.id === lib.id ? 'is-selected' : undefined}
                    >
                      <td className="mono">{lib.id}</td>
                      <td>
                        <strong>{lib.name}</strong>
                        {lib.default_ordering_scheme && (
                          <span className="badge badge-neutral">{lib.default_ordering_scheme}</span>
                        )}
                      </td>
                      <td>
                        <span className="badge badge-acc">{lib.kind}</span>
                      </td>
                      <td className="mono">{lib.storage_uri}</td>
                      <td className="mono">{lib.item_count}</td>
                      <td>
                        <div className="action-row">
                          <input
                            type="text"
                            className="prefix-input"
                            aria-label={`Scan subpath prefix for ${lib.name}`}
                            placeholder="Subpath prefix (optional)"
                            value={prefixVal}
                            onChange={(e) =>
                              setScanPrefixes((prev) => ({
                                ...prev,
                                [lib.id]: e.target.value,
                              }))
                            }
                            disabled={busy}
                          />
                          <button
                            type="button"
                            className="btn btn-primary btn-sm"
                            disabled={busy}
                            onClick={() => void handleScanLibrary(lib, forceScan)}
                          >
                            {busy ? 'Scanning...' : 'Scan'}
                          </button>
                          <button
                            type="button"
                            className="btn btn-ghost btn-sm"
                            onClick={() => startEditLibrary(lib)}
                          >
                            Edit
                          </button>
                          {confirmingDelete ? (
                            <>
                              <button
                                type="button"
                                className="btn btn-danger btn-sm"
                                disabled={deleting}
                                onClick={() => void handleConfirmDeleteLibrary(lib)}
                              >
                                {deleting ? 'Deleting...' : 'Confirm Delete'}
                              </button>
                              <button
                                type="button"
                                className="btn btn-ghost btn-sm"
                                disabled={deleting}
                                onClick={() => setConfirmDeleteId(null)}
                              >
                                Cancel
                              </button>
                            </>
                          ) : (
                            <button
                              type="button"
                              className="btn btn-danger btn-sm"
                              onClick={() => setConfirmDeleteId(lib.id)}
                            >
                              Delete
                            </button>
                          )}
                        </div>
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </div>
        )}
      </div>

      {editingLibrary && (
        <div className="panel panel-highlight">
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
              Live queue snapshot from <code>GET /admin/v1/jobs?limit=50</code>
              {jobsLastUpdated ? ` · updated at ${jobsLastUpdated}` : ''}
            </p>
          </div>
          <div className="page-actions">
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
              onClick={() => void loadJobs()}
              disabled={jobsLoading}
            >
              {jobsLoading ? 'Refreshing...' : 'Refresh Jobs'}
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
            {jobsLoading ? 'Loading background jobs...' : 'No recent background jobs found.'}
          </div>
        ) : (
          <div className="table-wrap">
            <table className="data-table">
              <thead>
                <tr>
                  <th>Job ID</th>
                  <th>Kind</th>
                  <th>Resource Key</th>
                  <th>State</th>
                  <th>Attempts</th>
                  <th>Updated</th>
                </tr>
              </thead>
              <tbody>
                {jobs.map((job) => (
                  <tr key={job.id}>
                    <td className="mono">#{job.id}</td>
                    <td className="mono">{job.kind}</td>
                    <td className="mono">{job.resource_key}</td>
                    <td>
                      <span className={`badge ${jobStateBadgeClass(job.state)}`}>
                        {job.state}
                      </span>
                    </td>
                    <td className="mono">
                      {job.attempts}/{job.max_attempts}
                    </td>
                    <td className="mono">{formatJobTimestamp(job.updated_at)}</td>
                  </tr>
                ))}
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
    </section>
  );
}
