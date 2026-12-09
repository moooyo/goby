import { useCallback, useEffect, useState } from 'react';
import type { FormEvent } from 'react';
import { AdminApiError } from '../api/adminClient';
import type {
  AdminClient,
  LibraryKind,
  LibrarySummary,
  ScanLibraryResponse,
} from '../api/adminClient';

export interface LibrariesPageProps {
  client: AdminClient;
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

export function LibrariesPage({ client, onUnauthorized }: LibrariesPageProps) {
  const [libraries, setLibraries] = useState<LibrarySummary[]>([]);
  const [loading, setLoading] = useState(true);
  const [scanningId, setScanningId] = useState<number | null>(null);
  const [forceScan, setForceScan] = useState(false);

  // Add library form
  const [newName, setNewName] = useState('');
  const [newKind, setNewKind] = useState<LibraryKind>('movie');
  const [newStorageUri, setNewStorageUri] = useState('');
  const [creating, setCreating] = useState(false);

  const [error, setError] = useState<string | null>(null);
  const [success, setSuccess] = useState<string | null>(null);
  const [history, setHistory] = useState<ScanHistoryEntry[]>([]);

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

  useEffect(() => {
    void loadLibraries();
  }, [loadLibraries]);

  async function handleScanLibrary(library: LibrarySummary, force: boolean) {
    setScanningId(library.id);
    setError(null);
    setSuccess(null);
    try {
      const res = await client.triggerLibraryScan(library.id, { force });
      setHistory((prev) => [
        { ...res, force, requestedAt: new Date().toLocaleTimeString() },
        ...prev,
      ]);
      setSuccess(
        res.enqueued
          ? `Enqueued distributed scan job #${res.job_id} for "${library.name}" (#${res.library_id}).`
          : `Deduplicated scan for "${library.name}" (#${res.library_id}, existing job #${res.job_id}).`,
      );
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

  return (
    <section className="page">
      <header className="page-header">
        <div>
          <h1 className="page-title">Libraries & Scan Jobs</h1>
          <p className="page-subtitle">
            Manage media libraries via <code>/admin/v1/libraries</code> and enqueue distributed scan jobs across homogeneous nodes.
          </p>
        </div>
        <div className="page-actions">
          <button
            type="button"
            className="btn btn-ghost"
            onClick={() => void loadLibraries()}
            disabled={loading}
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
                  <th>Actions</th>
                </tr>
              </thead>
              <tbody>
                {libraries.map((lib) => {
                  const busy = scanningId === lib.id;
                  return (
                    <tr key={lib.id}>
                      <td className="mono">{lib.id}</td>
                      <td>
                        <strong>{lib.name}</strong>
                      </td>
                      <td>
                        <span className="badge badge-acc">{lib.kind}</span>
                      </td>
                      <td className="mono">{lib.storage_uri}</td>
                      <td className="mono">{lib.item_count}</td>
                      <td>
                        <button
                          type="button"
                          className="btn btn-primary btn-sm"
                          disabled={busy}
                          onClick={() => void handleScanLibrary(lib, forceScan)}
                        >
                          {busy ? 'Scanning...' : 'Scan'}
                        </button>
                      </td>
                    </tr>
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
