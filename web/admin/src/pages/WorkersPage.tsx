import { useCallback, useEffect, useState } from 'react';
import { AdminApiError } from '../api/adminClient';
import type { AdminClient, CodecCap, WorkerRecord } from '../api/adminClient';

export interface WorkersPageProps {
  client: AdminClient;
  realtimeTick?: number;
  onUnauthorized: () => void;
}

function formatCodecCaps(caps?: CodecCap[]): string {
  if (!caps || caps.length === 0) {
    return 'None';
  }
  return caps
    .map((cap) => {
      const chroma = cap.chroma && cap.chroma.length > 0 ? ` [${cap.chroma.join('/')}]` : '';
      return `${cap.codec} (${cap.max_bit_depth}-bit${chroma})`;
    })
    .join(', ');
}

function formatHeartbeat(iso: string): string {
  if (!iso) {
    return '—';
  }
  const date = new Date(iso);
  return Number.isNaN(date.getTime()) ? iso : date.toLocaleString();
}

export function WorkersPage({ client, realtimeTick = 0, onUnauthorized }: WorkersPageProps) {
  const [workers, setWorkers] = useState<WorkerRecord[]>([]);
  const [selectedId, setSelectedId] = useState<string | null>(null);
  const [loading, setLoading] = useState(true);
  const [busyWorkerId, setBusyWorkerId] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [notice, setNotice] = useState<string | null>(null);

  const loadWorkers = useCallback(async () => {
    setLoading(true);
    setError(null);
    try {
      const res = await client.listWorkers();
      setWorkers(res.workers);
      setSelectedId((prev) => {
        if (prev && res.workers.some((w) => w.worker_id === prev)) {
          return prev;
        }
        return res.workers[0]?.worker_id ?? null;
      });
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      setError(err instanceof Error ? err.message : 'Failed to load compute workers.');
    } finally {
      setLoading(false);
    }
  }, [client, onUnauthorized]);

  useEffect(() => {
    void loadWorkers();
  }, [loadWorkers, realtimeTick]);

  async function handleWorkerAction(workerId: string, drain: boolean) {
    setBusyWorkerId(workerId);
    setError(null);
    setNotice(null);
    try {
      await client.deleteWorker(workerId, { drain });
      if (drain) {
        setWorkers((prev) =>
          prev.map((w) => (w.worker_id === workerId ? { ...w, draining: true } : w)),
        );
        setNotice(`Marked worker "${workerId}" as draining.`);
      } else {
        setWorkers((prev) => prev.filter((w) => w.worker_id !== workerId));
        setSelectedId((prev) => (prev === workerId ? null : prev));
        setNotice(`Evicted worker "${workerId}" from active compute pool.`);
      }
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      setError(
        err instanceof Error
          ? err.message
          : `Failed to ${drain ? 'drain' : 'evict'} worker ${workerId}.`,
      );
    } finally {
      setBusyWorkerId(null);
    }
  }

  const selectedWorker = workers.find((w) => w.worker_id === selectedId) ?? null;

  return (
    <section className="page">
      <header className="page-header">
        <div>
          <h1 className="page-title">Compute Worker Fleet</h1>
          <p className="page-subtitle">
            Stateless Demux-at-Edge GPU/CPU workers registered via <code>GET /admin/v1/workers</code> with startup-probed hardware capability matrices.
          </p>
        </div>
        <div className="page-actions">
          <button
            type="button"
            className="btn btn-primary"
            onClick={() => void loadWorkers()}
            disabled={loading}
          >
            {loading ? 'Refreshing...' : 'Refresh'}
          </button>
        </div>
      </header>

      {error && <div className="alert alert-err" role="alert">{error}</div>}
      {notice && <div className="alert alert-ok" role="status">{notice}</div>}

      <div className="panel">
        <div className="panel-header">
          <div>
            <h2 className="panel-title">Registered Workers ({workers.length})</h2>
            <p className="panel-subtitle">
              Click a row to inspect verified decode/encode codecs and micro-probed GPU filter support.
            </p>
          </div>
        </div>

        {workers.length === 0 ? (
          <div className="empty-state">
            {loading
              ? 'Loading registered compute workers...'
              : 'No remote compute workers are currently registered.'}
          </div>
        ) : (
          <div className="table-wrap">
            <table className="data-table">
              <thead>
                <tr>
                  <th>Worker ID</th>
                  <th>Advertise URL</th>
                  <th>Backend / Vendor</th>
                  <th>Slots (Free / Total)</th>
                  <th>EWMA Load</th>
                  <th>Status</th>
                  <th>Last Heartbeat</th>
                  <th>Actions</th>
                </tr>
              </thead>
              <tbody>
                {workers.map((worker) => {
                  const busy = busyWorkerId === worker.worker_id;
                  const selected = selectedId === worker.worker_id;
                  return (
                    <tr
                      key={worker.worker_id}
                      className={selected ? 'is-selected' : undefined}
                      onClick={() => setSelectedId(worker.worker_id)}
                    >
                      <td className="mono"><strong>{worker.worker_id}</strong></td>
                      <td className="mono">{worker.advertise_url}</td>
                      <td>
                        <span className="badge badge-acc">
                          {worker.capabilities.backend || 'software'}
                        </span>
                        {worker.capabilities.vendor ? ` · ${worker.capabilities.vendor}` : ''}
                      </td>
                      <td className="mono">
                        {worker.free_slots} / {worker.encode_slots}
                      </td>
                      <td className="mono">{worker.ewma_load.toFixed(2)}</td>
                      <td>
                        <span className={`badge ${worker.draining ? 'badge-warn' : 'badge-ok'}`}>
                          {worker.draining ? 'draining' : 'active'}
                        </span>
                      </td>
                      <td className="mono">{formatHeartbeat(worker.last_heartbeat_at)}</td>
                      <td>
                        <div className="action-row" onClick={(e) => e.stopPropagation()}>
                          <button
                            type="button"
                            className="btn btn-ghost btn-sm"
                            disabled={busy || worker.draining}
                            onClick={() => void handleWorkerAction(worker.worker_id, true)}
                          >
                            Drain
                          </button>
                          <button
                            type="button"
                            className="btn btn-danger btn-sm"
                            disabled={busy}
                            onClick={() => void handleWorkerAction(worker.worker_id, false)}
                          >
                            Evict
                          </button>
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

      {selectedWorker && (
        <div className="panel panel-highlight">
          <div className="panel-header">
            <div>
              <h2 className="panel-title">
                Hardware Capability Matrix: {selectedWorker.worker_id}
              </h2>
              <p className="panel-subtitle">
                Backend <code>{selectedWorker.capabilities.backend || 'software'}</code>
                {selectedWorker.capabilities.device_path
                  ? ` on ${selectedWorker.capabilities.device_path}`
                  : ''}
              </p>
            </div>
          </div>

          <div className="matrix-grid">
            <div className="matrix-card">
              <div className="matrix-label">Verified Hardware Decode</div>
              <div className="matrix-value mono">
                {formatCodecCaps(selectedWorker.capabilities.decode)}
              </div>
            </div>

            <div className="matrix-card">
              <div className="matrix-label">Verified Hardware Encode</div>
              <div className="matrix-value mono">
                {formatCodecCaps(selectedWorker.capabilities.encode)}
              </div>
            </div>

            <div className="matrix-card matrix-card-wide">
              <div className="matrix-label">Startup Micro-Probed GPU Filters</div>
              <div className="tag-row">
                <span
                  className={`badge ${
                    selectedWorker.capabilities.filters.scale_vaapi ? 'badge-ok' : 'badge-neutral'
                  }`}
                >
                  scale_vaapi: {String(selectedWorker.capabilities.filters.scale_vaapi)}
                </span>
                <span
                  className={`badge ${
                    selectedWorker.capabilities.filters.deinterlace_vaapi
                      ? 'badge-ok'
                      : 'badge-warn'
                  }`}
                >
                  deinterlace_vaapi: {String(selectedWorker.capabilities.filters.deinterlace_vaapi)}
                </span>
                <span
                  className={`badge ${
                    selectedWorker.capabilities.filters.vulkan_libplacebo
                      ? 'badge-ok'
                      : 'badge-neutral'
                  }`}
                >
                  vulkan_libplacebo: {String(selectedWorker.capabilities.filters.vulkan_libplacebo)}
                </span>
                <span
                  className={`badge ${
                    selectedWorker.capabilities.filters.vulkan_yadif ? 'badge-ok' : 'badge-neutral'
                  }`}
                >
                  vulkan_yadif: {String(selectedWorker.capabilities.filters.vulkan_yadif)}
                </span>
              </div>
            </div>
          </div>
        </div>
      )}
    </section>
  );
}
