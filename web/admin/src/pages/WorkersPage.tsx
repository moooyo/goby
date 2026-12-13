import { useCallback, useEffect, useRef, useState } from 'react';
import { AdminApiError } from '../api/adminClient';
import type { AdminClient, CodecCap, WorkerRecord } from '../api/adminClient';
import { ConfirmDialog } from '../components/ConfirmDialog';
import { useToast } from '../components/ToastStack';
import type { AdminRealtimeStatus } from '../lib/events';

export interface WorkersPageProps {
  client: AdminClient;
  realtimeTick?: number;
  realtimeStatus?: AdminRealtimeStatus;
  onUnauthorized: () => void;
}

interface PendingWorkerAction {
  workerId: string;
  drain: boolean;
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

export function WorkersPage({
  client,
  realtimeTick = 0,
  realtimeStatus = 'disconnected',
  onUnauthorized,
}: WorkersPageProps) {
  const { pushToast } = useToast();
  const [workers, setWorkers] = useState<WorkerRecord[]>([]);
  const [selectedId, setSelectedId] = useState<string | null>(null);
  const [initialLoading, setInitialLoading] = useState(true);
  const [manualRefreshing, setManualRefreshing] = useState(false);
  const [busyWorkerId, setBusyWorkerId] = useState<string | null>(null);
  const [pendingAction, setPendingAction] = useState<PendingWorkerAction | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [notice, setNotice] = useState<string | null>(null);
  const hasLoadedRef = useRef(false);

  const loadWorkers = useCallback(
    async (opts: { silent?: boolean } = {}) => {
      const silent = opts.silent ?? false;
      if (!silent) {
        if (hasLoadedRef.current) {
          setManualRefreshing(true);
        } else {
          setInitialLoading(true);
        }
        setError(null);
      }
      try {
        const res = await client.listWorkers();
        hasLoadedRef.current = true;
        setWorkers(res.workers);
        setSelectedId((prev) => {
          if (prev && res.workers.some((w) => w.worker_id === prev)) {
            return prev;
          }
          return res.workers[0]?.worker_id ?? null;
        });
        if (silent) {
          setError(null);
        }
      } catch (err: unknown) {
        if (err instanceof AdminApiError && err.status === 401) {
          onUnauthorized();
          return;
        }
        setError(err instanceof Error ? err.message : 'Failed to load compute workers.');
      } finally {
        setInitialLoading(false);
        setManualRefreshing(false);
      }
    },
    [client, onUnauthorized],
  );

  useEffect(() => {
    void loadWorkers({ silent: false });
  }, [loadWorkers]);

  useEffect(() => {
    if (realtimeTick > 0) {
      void loadWorkers({ silent: true });
    }
  }, [realtimeTick, loadWorkers]);

  // Run 10s fallback polling while WebSocket is disconnected and tab is visible.
  useEffect(() => {
    if (realtimeStatus === 'connected') {
      return undefined;
    }
    const timer = window.setInterval(() => {
      if (!document.hidden) {
        void loadWorkers({ silent: true });
      }
    }, 10_000);
    return () => window.clearInterval(timer);
  }, [realtimeStatus, loadWorkers]);

  async function executeWorkerAction(action: PendingWorkerAction) {
    const { workerId, drain } = action;
    setBusyWorkerId(workerId);
    setError(null);
    setNotice(null);
    try {
      await client.deleteWorker(workerId, { drain });
      if (drain) {
        setWorkers((prev) =>
          prev.map((w) => (w.worker_id === workerId ? { ...w, draining: true } : w)),
        );
        const msg = `Marked worker "${workerId}" as draining.`;
        setNotice(msg);
        pushToast('ok', msg);
      } else {
        setWorkers((prev) => prev.filter((w) => w.worker_id !== workerId));
        setSelectedId((prev) => (prev === workerId ? null : prev));
        const msg = `Evicted worker "${workerId}" from active compute pool.`;
        setNotice(msg);
        pushToast('ok', msg);
      }
      setPendingAction(null);
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      const msg =
        err instanceof Error
          ? err.message
          : `Failed to ${drain ? 'drain' : 'evict'} worker ${workerId}.`;
      setError(msg);
      pushToast('err', msg);
      setPendingAction(null);
    } finally {
      setBusyWorkerId(null);
    }
  }

  const selectedWorker = workers.find((w) => w.worker_id === selectedId) ?? null;
  const refreshBusy = initialLoading || manualRefreshing;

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
            onClick={() => void loadWorkers({ silent: false })}
            disabled={refreshBusy}
          >
            {refreshBusy ? 'Refreshing...' : 'Refresh'}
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
            {initialLoading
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
                      tabIndex={0}
                      aria-selected={selected}
                      className={`is-clickable${selected ? ' is-selected' : ''}`}
                      onClick={() => setSelectedId(worker.worker_id)}
                      onKeyDown={(e) => {
                        if (e.target !== e.currentTarget) {
                          return;
                        }
                        if (e.key === 'Enter' || e.key === ' ') {
                          e.preventDefault();
                          setSelectedId(worker.worker_id);
                        }
                      }}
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
                            onClick={() =>
                              setPendingAction({ workerId: worker.worker_id, drain: true })
                            }
                          >
                            Drain
                          </button>
                          <button
                            type="button"
                            className="btn btn-danger btn-sm"
                            disabled={busy}
                            onClick={() =>
                              setPendingAction({ workerId: worker.worker_id, drain: false })
                            }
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

      <ConfirmDialog
        open={pendingAction !== null}
        title={
          pendingAction?.drain
            ? `Drain Worker "${pendingAction.workerId}"?`
            : `Evict Worker "${pendingAction?.workerId ?? ''}"?`
        }
        description={
          pendingAction?.drain ? (
            <>
              Marking <code>{pendingAction.workerId}</code> as draining stops the scheduler from
              dispatching new transcode windows to it while allowing in-flight work to finish.
            </>
          ) : (
            <>
              Evicting <code>{pendingAction?.workerId}</code> immediately removes it from the active
              compute worker registry. New segments will fail over to remaining workers or local
              transcode.
            </>
          )
        }
        confirmLabel={pendingAction?.drain ? 'Drain Worker' : 'Evict Worker'}
        variant={pendingAction?.drain ? 'primary' : 'danger'}
        busy={busyWorkerId !== null}
        onConfirm={() => {
          if (pendingAction) {
            void executeWorkerAction(pendingAction);
          }
        }}
        onCancel={() => setPendingAction(null)}
      />
    </section>
  );
}
