import { useCallback, useEffect, useMemo, useState } from 'react';
import {
  AdminApiError,
  formatBytes,
  parseOpenMetrics,
} from '../api/adminClient';
import type {
  ActiveStream,
  AdminClient,
  HealthResponse,
  WorkerRecord,
} from '../api/adminClient';

export interface OverviewPageProps {
  client: AdminClient;
  realtimeTick?: number;
  onHealthUpdate: (health: HealthResponse) => void;
  onUnauthorized: () => void;
}

export function OverviewPage({
  client,
  realtimeTick = 0,
  onHealthUpdate,
  onUnauthorized,
}: OverviewPageProps) {
  const [health, setHealth] = useState<HealthResponse | null>(null);
  const [streams, setStreams] = useState<ActiveStream[]>([]);
  const [workers, setWorkers] = useState<WorkerRecord[]>([]);
  const [metricsText, setMetricsText] = useState('');
  const [metricFilter, setMetricFilter] = useState('');
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [refreshedAt, setRefreshedAt] = useState<string | null>(null);

  const loadOverview = useCallback(async () => {
    setLoading(true);
    setError(null);
    try {
      const [healthRes, playbackRes, workersRes, metricsRes] = await Promise.all([
        client.getHealth(),
        client.listActivePlayback(),
        client.listWorkers(),
        client.getMetrics(),
      ]);
      setHealth(healthRes);
      onHealthUpdate(healthRes);
      setStreams(playbackRes.streams);
      setWorkers(workersRes.workers);
      setMetricsText(metricsRes);
      setRefreshedAt(new Date().toLocaleTimeString());
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      setError(err instanceof Error ? err.message : 'Failed to load cluster overview.');
    } finally {
      setLoading(false);
    }
  }, [client, onHealthUpdate, onUnauthorized]);

  useEffect(() => {
    void loadOverview();
  }, [loadOverview, realtimeTick]);

  const parsedMetrics = useMemo(() => parseOpenMetrics(metricsText), [metricsText]);

  const metricByName = useMemo(() => {
    const map = new Map<string, number>();
    for (const sample of parsedMetrics) {
      if (Object.keys(sample.labels).length === 0) {
        map.set(sample.name, sample.value);
      }
    }
    return map;
  }, [parsedMetrics]);

  const totalEncodeSlots = useMemo(
    () => workers.reduce((sum, w) => sum + w.encode_slots, 0),
    [workers],
  );
  const totalFreeSlots = useMemo(
    () => workers.reduce((sum, w) => sum + w.free_slots, 0),
    [workers],
  );
  const drainingWorkers = useMemo(
    () => workers.filter((w) => w.draining).length,
    [workers],
  );

  const filteredMetrics = useMemo(() => {
    const q = metricFilter.trim().toLowerCase();
    if (!q) {
      return metricsText;
    }
    return metricsText
      .split(/\r?\n/)
      .filter((line) => line.toLowerCase().includes(q))
      .join('\n');
  }, [metricsText, metricFilter]);

  const segHits = metricByName.get('goby_segcache_hits_total') ?? 0;
  const segMisses = metricByName.get('goby_segcache_misses_total') ?? 0;
  const segHitRate =
    segHits + segMisses > 0 ? `${((segHits / (segHits + segMisses)) * 100).toFixed(1)}%` : 'N/A';
  const segUsedBytes = metricByName.get('goby_segcache_used_bytes') ?? 0;
  const segMaxBytes = metricByName.get('goby_segcache_max_bytes') ?? 0;
  const segEntries = metricByName.get('goby_segcache_entries') ?? 0;

  return (
    <section className="page">
      <header className="page-header">
        <div>
          <h1 className="page-title">Cluster Overview</h1>
          <p className="page-subtitle">
            Homogeneous stateless node health, active playback count, worker fleet headroom, and OpenMetrics telemetry.
          </p>
        </div>
        <div className="page-actions">
          {refreshedAt && <span className="muted-mono">Updated {refreshedAt}</span>}
          <button
            type="button"
            className="btn btn-primary"
            onClick={() => void loadOverview()}
            disabled={loading}
          >
            {loading ? 'Refreshing...' : 'Refresh'}
          </button>
        </div>
      </header>

      {error && <div className="alert alert-err" role="alert">{error}</div>}

      <div className="kpi-grid">
        <article className="kpi-card">
          <div className="kpi-label">Node Health (/healthz)</div>
          <div className="kpi-value">
            <span className={`badge ${health?.status === 'ok' ? 'badge-ok' : 'badge-warn'}`}>
              {health?.status ?? 'unknown'}
            </span>
          </div>
          <div className="kpi-detail mono">{health?.node_id ?? '—'}</div>
        </article>

        <article className="kpi-card">
          <div className="kpi-label">Active Playback</div>
          <div className="kpi-value">{streams.length}</div>
          <div className="kpi-detail">
            {streams.filter((s) => !s.paused).length} playing, {streams.filter((s) => s.paused).length} paused
          </div>
        </article>

        <article className="kpi-card">
          <div className="kpi-label">Worker Fleet</div>
          <div className="kpi-value">{workers.length}</div>
          <div className="kpi-detail">
            {totalFreeSlots} / {totalEncodeSlots} encode slots free
            {drainingWorkers > 0 ? ` (${drainingWorkers} draining)` : ''}
          </div>
        </article>

        <article className="kpi-card">
          <div className="kpi-label">CMAF Segment Cache</div>
          <div className="kpi-value">{segHitRate}</div>
          <div className="kpi-detail">
            {segEntries} entries · {formatBytes(segUsedBytes)}
            {segMaxBytes > 0 ? ` / ${formatBytes(segMaxBytes)}` : ''}
          </div>
        </article>
      </div>

      <div className="panel">
        <div className="panel-header">
          <div>
            <h2 className="panel-title">OpenMetrics Telemetry</h2>
            <p className="panel-subtitle">
              Live output from <code>GET /admin/v1/metrics</code> ({parsedMetrics.length} samples)
            </p>
          </div>
          <input
            type="search"
            className="search-input"
            aria-label="Filter OpenMetrics lines"
            placeholder="Filter metrics..."
            value={metricFilter}
            onChange={(e) => setMetricFilter(e.target.value)}
          />
        </div>
        <pre className="code-viewer">{filteredMetrics || (loading ? 'Loading metrics...' : 'No metrics returned.')}</pre>
      </div>
    </section>
  );
}
