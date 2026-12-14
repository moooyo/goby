import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import {
  AdminApiError,
  evaluateHealthAlerts,
  formatBytes,
  parseOpenMetrics,
} from '../api/adminClient';
import type {
  ActiveStream,
  AdminClient,
  HealthAlertSeverity,
  HealthResponse,
  MediaDiagnosticsCategory,
  MediaDiagnosticsSummary,
} from '../api/adminClient';
import { pickPrimaryDiagnosticsCategory } from '../lib/adminHelpers';
import type { AdminRealtimeStatus } from '../lib/events';
import { formatAdminHash } from '../router';

export interface OverviewPageProps {
  client: AdminClient;
  realtimeTick?: number;
  realtimeStatus?: AdminRealtimeStatus;
  onHealthUpdate: (health: HealthResponse) => void;
  onOpenDiagnostics?: (category?: MediaDiagnosticsCategory) => void;
  onUnauthorized: () => void;
}

function severityBadgeClass(sev: HealthAlertSeverity): string {
  switch (sev) {
    case 'err':
      return 'badge-err';
    case 'warn':
      return 'badge-warn';
    default:
      return 'badge-ok';
  }
}

export function OverviewPage({
  client,
  realtimeTick = 0,
  realtimeStatus = 'disconnected',
  onHealthUpdate,
  onOpenDiagnostics,
  onUnauthorized,
}: OverviewPageProps) {
  const [health, setHealth] = useState<HealthResponse | null>(null);
  const [streams, setStreams] = useState<ActiveStream[]>([]);
  const [metricsText, setMetricsText] = useState('');
  const [mediaDiagSummary, setMediaDiagSummary] = useState<MediaDiagnosticsSummary | null>(null);
  const [metricFilter, setMetricFilter] = useState('');
  const [autoRefresh, setAutoRefresh] = useState(true);
  const [initialLoading, setInitialLoading] = useState(true);
  const [manualRefreshing, setManualRefreshing] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [refreshedAt, setRefreshedAt] = useState<string | null>(null);
  const hasLoadedRef = useRef(false);

  const loadOverview = useCallback(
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
        const [healthRes, playbackRes, metricsRes, mediaDiagRes] = await Promise.all([
          client.getHealth(),
          client.listActivePlayback(),
          client.getMetrics(),
          client.getMediaDiagnostics({ limit: 1 }).catch((err: unknown) => {
            if (err instanceof AdminApiError && err.status === 401) {
              throw err;
            }
            return null;
          }),
        ]);
        hasLoadedRef.current = true;
        setHealth(healthRes);
        onHealthUpdate(healthRes);
        setStreams(playbackRes.streams);
        setMetricsText(metricsRes);
        setMediaDiagSummary(mediaDiagRes ? mediaDiagRes.summary : null);
        setRefreshedAt(new Date().toLocaleTimeString());
        if (silent) {
          setError(null);
        }
      } catch (err: unknown) {
        if (err instanceof AdminApiError && err.status === 401) {
          onUnauthorized();
          return;
        }
        const msg = err instanceof Error ? err.message : 'Failed to load cluster overview.';
        setError(msg);
      } finally {
        setInitialLoading(false);
        setManualRefreshing(false);
      }
    },
    [client, onHealthUpdate, onUnauthorized],
  );

  const refreshTelemetry = useCallback(async () => {
    try {
      const [healthRes, metricsRes] = await Promise.all([
        client.getHealth(),
        client.getMetrics(),
      ]);
      setHealth(healthRes);
      onHealthUpdate(healthRes);
      setMetricsText(metricsRes);
      setRefreshedAt(new Date().toLocaleTimeString());
      setError(null);
    } catch (err: unknown) {
      if (err instanceof AdminApiError && err.status === 401) {
        onUnauthorized();
        return;
      }
      setError(err instanceof Error ? err.message : 'Failed to refresh node telemetry.');
    }
  }, [client, onHealthUpdate, onUnauthorized]);

  useEffect(() => {
    void loadOverview({ silent: false });
  }, [loadOverview]);

  useEffect(() => {
    if (realtimeTick > 0) {
      void loadOverview({ silent: true });
    }
  }, [realtimeTick, loadOverview]);

  // Run 10s fallback polling while WebSocket is disconnected and tab is visible.
  useEffect(() => {
    if (realtimeStatus === 'connected') {
      return undefined;
    }
    const timer = window.setInterval(() => {
      if (!document.hidden) {
        void loadOverview({ silent: true });
      }
    }, 10_000);
    return () => window.clearInterval(timer);
  }, [realtimeStatus, loadOverview]);

  // Keep /admin/v1/metrics and /healthz fresh while WebSocket is connected (toggleable 15s interval).
  useEffect(() => {
    if (!autoRefresh || realtimeStatus !== 'connected') {
      return undefined;
    }
    const timer = window.setInterval(() => {
      if (!document.hidden) {
        void refreshTelemetry();
      }
    }, 15_000);
    return () => window.clearInterval(timer);
  }, [autoRefresh, realtimeStatus, refreshTelemetry]);

  const parsedMetrics = useMemo(() => parseOpenMetrics(metricsText), [metricsText]);
  const healthAlerts = useMemo(
    () => evaluateHealthAlerts(parsedMetrics, health),
    [parsedMetrics, health],
  );

  const overallHealthSeverity: HealthAlertSeverity = useMemo(() => {
    if (healthAlerts.some((a) => a.severity === 'err')) {
      return 'err';
    }
    if (healthAlerts.some((a) => a.severity === 'warn')) {
      return 'warn';
    }
    return 'ok';
  }, [healthAlerts]);

  const metricByName = useMemo(() => {
    const map = new Map<string, number>();
    for (const sample of parsedMetrics) {
      if (Object.keys(sample.labels).length === 0) {
        map.set(sample.name, sample.value);
      }
    }
    return map;
  }, [parsedMetrics]);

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

  const refreshBusy = initialLoading || manualRefreshing;

  const hasMediaHealthFindings =
    mediaDiagSummary !== null &&
    (mediaDiagSummary.unmatched_items > 0 ||
      mediaDiagSummary.missing_artwork_items > 0 ||
      mediaDiagSummary.probe_failed_assets > 0 ||
      mediaDiagSummary.probe_pending_assets > 0 ||
      mediaDiagSummary.missing_assets > 0 ||
      mediaDiagSummary.duplicate_groups > 0 ||
      mediaDiagSummary.orphan_assets > 0);

  function handleJumpToDiagnostics(category?: MediaDiagnosticsCategory) {
    if (onOpenDiagnostics) {
      onOpenDiagnostics(category);
    } else if (typeof window !== 'undefined') {
      window.location.hash = formatAdminHash('diagnostics', { category });
    }
  }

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
          {realtimeStatus === 'connected' ? (
            <label className="checkbox-row" htmlFor="overview-auto-refresh">
              <input
                id="overview-auto-refresh"
                type="checkbox"
                checked={autoRefresh}
                onChange={(e) => setAutoRefresh(e.target.checked)}
              />
              <span>Auto-refresh metrics (15s)</span>
            </label>
          ) : (
            <span
              className="badge badge-warn"
              title="WebSocket disconnected; Overview polls every 10s while this tab is visible"
            >
              Polling fallback (10s)
            </span>
          )}
          {refreshedAt && <span className="muted-mono">Updated {refreshedAt}</span>}
          <button
            type="button"
            className="btn btn-primary"
            onClick={() => void loadOverview({ silent: false })}
            disabled={refreshBusy}
          >
            {refreshBusy ? 'Refreshing...' : 'Refresh'}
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
          <div className="kpi-label">CMAF Segment Cache</div>
          <div className="kpi-value">{segHitRate}</div>
          <div className="kpi-detail">
            {segEntries} entries · {formatBytes(segUsedBytes)}
            {segMaxBytes > 0 ? ` / ${formatBytes(segMaxBytes)}` : ''}
          </div>
        </article>
      </div>

      {hasMediaHealthFindings && mediaDiagSummary && (
        <div className="media-health-callout" role="region" aria-label="Media Health Summary">
          <div className="media-health-callout-body">
            <div className="media-health-callout-title">Media Health Summary</div>
            <div className="tag-row">
              {mediaDiagSummary.probe_failed_assets > 0 && (
                <button
                  type="button"
                  className="badge badge-err badge-interactive"
                  onClick={() => handleJumpToDiagnostics('probe_failed')}
                >
                  {mediaDiagSummary.probe_failed_assets} probe failed
                </button>
              )}
              {mediaDiagSummary.missing_assets > 0 && (
                <button
                  type="button"
                  className="badge badge-err badge-interactive"
                  onClick={() => handleJumpToDiagnostics('missing_files')}
                >
                  {mediaDiagSummary.missing_assets} missing files
                </button>
              )}
              {mediaDiagSummary.unmatched_items > 0 && (
                <button
                  type="button"
                  className="badge badge-warn badge-interactive"
                  onClick={() => handleJumpToDiagnostics('unmatched')}
                >
                  {mediaDiagSummary.unmatched_items} unmatched
                </button>
              )}
              {mediaDiagSummary.missing_artwork_items > 0 && (
                <button
                  type="button"
                  className="badge badge-warn badge-interactive"
                  onClick={() => handleJumpToDiagnostics('missing_artwork')}
                >
                  {mediaDiagSummary.missing_artwork_items} missing poster
                </button>
              )}
              {mediaDiagSummary.probe_pending_assets > 0 && (
                <button
                  type="button"
                  className="badge badge-warn badge-interactive"
                  onClick={() => handleJumpToDiagnostics('probe_pending')}
                >
                  {mediaDiagSummary.probe_pending_assets} probe pending
                </button>
              )}
              {mediaDiagSummary.duplicate_groups > 0 && (
                <button
                  type="button"
                  className="badge badge-warn badge-interactive"
                  onClick={() => handleJumpToDiagnostics('duplicates')}
                >
                  {mediaDiagSummary.duplicate_groups} duplicate group(s)
                </button>
              )}
              {mediaDiagSummary.orphan_assets > 0 && (
                <button
                  type="button"
                  className="badge badge-neutral badge-interactive"
                  title="Active assets not attached to any media version — inspect Media Health for remediation"
                  onClick={() =>
                    handleJumpToDiagnostics(pickPrimaryDiagnosticsCategory(mediaDiagSummary))
                  }
                >
                  {mediaDiagSummary.orphan_assets} orphan asset(s)
                </button>
              )}
            </div>
          </div>
          <button
            type="button"
            className="btn btn-primary btn-sm"
            onClick={() =>
              handleJumpToDiagnostics(pickPrimaryDiagnosticsCategory(mediaDiagSummary))
            }
          >
            Inspect Media Health
          </button>
        </div>
      )}

      <div className="panel">
        <div className="panel-header">
          <div>
            <h2 className="panel-title">System Health &amp; Alerts</h2>
            <p className="panel-subtitle">
              Structured health indicators evaluated from live <code>/admin/v1/metrics</code> gauges and counters.
            </p>
          </div>
          <span className={`badge ${severityBadgeClass(overallHealthSeverity)}`}>
            {overallHealthSeverity === 'err'
              ? 'Degraded'
              : overallHealthSeverity === 'warn'
                ? 'Warnings'
                : 'All Systems Healthy'}
          </span>
        </div>

        {healthAlerts.length === 0 ? (
          <div className="empty-state">
            {initialLoading ? 'Evaluating system health...' : 'No health indicators available yet.'}
          </div>
        ) : (
          <div className="health-alerts-grid">
            {healthAlerts.map((alert) => (
              <div key={alert.id} className={`health-alert-card is-${alert.severity}`}>
                <div className="health-alert-top">
                  <span className="health-alert-label">{alert.label}</span>
                  <span className={`badge ${severityBadgeClass(alert.severity)}`}>
                    {alert.value}
                  </span>
                </div>
                <div className="health-alert-detail">{alert.detail}</div>
              </div>
            ))}
          </div>
        )}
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
        <pre className="code-viewer">
          {filteredMetrics || (initialLoading ? 'Loading metrics...' : 'No metrics returned.')}
        </pre>
      </div>
    </section>
  );
}
