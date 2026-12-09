import { useState } from 'react';
import type { FormEvent } from 'react';
import { AdminApiError } from '../api/adminClient';
import type { AdminClient, ScanLibraryResponse } from '../api/adminClient';

export interface LibrariesPageProps {
  client: AdminClient;
  onUnauthorized: () => void;
}

interface ScanHistoryEntry extends ScanLibraryResponse {
  requestedAt: string;
  force: boolean;
}

export function LibrariesPage({ client, onUnauthorized }: LibrariesPageProps) {
  const [libraryIdInput, setLibraryIdInput] = useState('1');
  const [force, setForce] = useState(false);
  const [submitting, setSubmitting] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [success, setSuccess] = useState<string | null>(null);
  const [history, setHistory] = useState<ScanHistoryEntry[]>([]);

  async function handleTriggerScan(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const parsedId = Number.parseInt(libraryIdInput.trim(), 10);
    if (!Number.isSafeInteger(parsedId) || parsedId <= 0) {
      setError('Enter a valid positive integer library ID.');
      return;
    }

    setSubmitting(true);
    setError(null);
    setSuccess(null);
    try {
      const res = await client.triggerLibraryScan(parsedId, { force });
      setHistory((prev) => [
        { ...res, force, requestedAt: new Date().toLocaleTimeString() },
        ...prev,
      ]);
      setSuccess(
        res.enqueued
          ? `Enqueued distributed scan job #${res.job_id} for library #${res.library_id}.`
          : `Deduplicated scan for library #${res.library_id} (existing job #${res.job_id}).`,
      );
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      setError(err instanceof Error ? err.message : 'Failed to enqueue library scan.');
    } finally {
      setSubmitting(false);
    }
  }

  return (
    <section className="page">
      <header className="page-header">
        <div>
          <h1 className="page-title">Libraries & Scan Jobs</h1>
          <p className="page-subtitle">
            Enqueue deduplicated distributed scan jobs via <code>POST /admin/v1/libraries/&#123;id&#125;/scan</code>.
          </p>
        </div>
      </header>

      {error && <div className="alert alert-err" role="alert">{error}</div>}
      {success && <div className="alert alert-ok" role="status">{success}</div>}

      <div className="panel">
        <div className="panel-header">
          <div>
            <h2 className="panel-title">Trigger Library Scan</h2>
            <p className="panel-subtitle">
              Any homogeneous node in the cluster can claim the queued job via PostgreSQL <code>SKIP LOCKED</code>.
            </p>
          </div>
        </div>

        <form className="inline-form" onSubmit={handleTriggerScan}>
          <div className="field">
            <label htmlFor="scan-library-id">Library ID</label>
            <input
              id="scan-library-id"
              type="number"
              min={1}
              step={1}
              value={libraryIdInput}
              onChange={(e) => setLibraryIdInput(e.target.value)}
              required
            />
          </div>

          <label className="checkbox-row" htmlFor="scan-force">
            <input
              id="scan-force"
              type="checkbox"
              checked={force}
              onChange={(e) => setForce(e.target.checked)}
            />
            <span>Force CQRS catalog refresh even if file metadata is unchanged</span>
          </label>

          <button type="submit" className="btn btn-primary" disabled={submitting}>
            {submitting ? 'Enqueuing...' : 'Enqueue Scan'}
          </button>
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
