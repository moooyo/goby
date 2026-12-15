import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { AdminApiError } from '../api/adminClient';
import type {
  ActiveStream,
  AdminClient,
  BackgroundJob,
  HealthResponse,
  MediaDiagnosticsCategory,
  MediaDiagnosticsSummary,
} from '../api/adminClient';
import { pickPrimaryDiagnosticsCategory } from '../lib/adminHelpers';
import type { AdminRealtimeStatus } from '../lib/events';
import { formatBytes } from '../lib/format';
import {
  evaluateHealthAlerts,
  parseOpenMetrics,
  type HealthAlertSeverity,
  type OpenMetricSample,
} from '../lib/metrics';
import type { AdminSection } from '../router';
import { formatAdminHash } from '../router';

export interface OverviewPageProps {
  client: AdminClient;
  realtimeTick?: number;
  realtimeStatus?: AdminRealtimeStatus;
  onHealthUpdate: (health: HealthResponse) => void;
  onOpenSection?: (section: AdminSection) => void;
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

function findLabeledMetric(
  samples: readonly OpenMetricSample[],
  name: string,
  labelKey: string,
  labelValue: string,
): number | undefined {
  for (const s of samples) {
    if (s.name === name && s.labels[labelKey] === labelValue) {
      return s.value;
    }
  }
  return undefined;
}

export function OverviewPage({
  client,
  realtimeTick = 0,
  realtimeStatus = 'disconnected',
  onHealthUpdate,
  onOpenSection,
  onOpenDiagnostics,
  onUnauthorized,
}: OverviewPageProps) {
  const [health, setHealth] = useState<HealthResponse | null>(null);
  const [streams, setStreams] = useState<ActiveStream[]>([]);
  const [recentJobs, setRecentJobs] = useState<BackgroundJob[]>([]);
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
        const [healthRes, playbackRes, metricsRes, mediaDiagRes, jobsRes] = await Promise.all([
          client.getHealth(),
          client.listActivePlayback(),
          client.getMetrics(),
          client.getMediaDiagnostics({ limit: 1 }).catch((err: unknown) => {
            if (err instanceof AdminApiError && err.status === 401) {
              throw err;
            }
            return null;
          }),
          client.listJobs({ limit: 20 }).catch((err: unknown) => {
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
        if (jobsRes) {
          setRecentJobs(jobsRes.jobs ?? []);
        }
        setRefreshedAt(new Date().toLocaleTimeString());
        if (silent) {
          setError(null);
        }
      } catch (err: unknown) {
        if (err instanceof AdminApiError && err.status === 401) {
          onUnauthorized();
          return;
        }
        const msg = err instanceof Error ? err.message : 'Failed to load server overview.';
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
      setError(err instanceof Error ? err.message : 'Failed to refresh server telemetry.');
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

  // Live background queue counters (prefer OpenMetrics gauges, fallback to /jobs snapshot).
  const jobsRunning =
    metricByName.get('goby_jobs_running') ??
    recentJobs.filter((j) => j.state === 'running').length;
  const jobsQueued =
    metricByName.get('goby_jobs_queued') ??
    recentJobs.filter((j) => j.state === 'queued').length;
  const jobsFailed =
    metricByName.get('goby_jobs_failed') ??
    recentJobs.filter((j) => j.state === 'failed').length;

  // Engine & runtime structured telemetry.
  const schedUsed = metricByName.get('goby_scheduler_used_slots') ?? 0;
  const schedMax = metricByName.get('goby_scheduler_max_slots') ?? 0;
  const schedStreams = metricByName.get('goby_scheduler_active_streams') ?? 0;
  const schedRejects = metricByName.get('goby_scheduler_pool_busy_rejects_total') ?? 0;

  const searchReady = metricByName.get('goby_search_ready');
  const searchSeq = metricByName.get('goby_search_last_seq') ?? 0;
  const searchRestarts = metricByName.get('goby_search_restarts_total') ?? 0;

  const pgFgAcq = findLabeledMetric(parsedMetrics, 'goby_pg_pool_acquired_conns', 'pool', 'foreground');
  const pgFgMax = findLabeledMetric(parsedMetrics, 'goby_pg_pool_max_conns', 'pool', 'foreground');
  const pgBgAcq = findLabeledMetric(parsedMetrics, 'goby_pg_pool_acquired_conns', 'pool', 'background');
  const pgBgMax = findLabeledMetric(parsedMetrics, 'goby_pg_pool_max_conns', 'pool', 'background');

  const goGoroutines = metricByName.get('goby_go_goroutines');
  const goHeapBytes = metricByName.get('goby_go_heap_alloc_bytes');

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

  function handleJumpToSection(section: AdminSection) {
    if (onOpenSection) {
      onOpenSection(section);
    } else if (typeof window !== 'undefined') {
      window.location.hash = formatAdminHash(section);
    }
  }

  return (
    <section className="page">
      <header className="page-header">
        <div>
          <h1 className="page-title">Server Overview</h1>
          <p className="page-subtitle">
            Single-instance server health, active playback, transcode slots, search engine, and background job telemetry.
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

      {initialLoading && !health ? (
        <div className="kpi-grid" aria-busy="true" aria-label="Loading server overview">
          {[0, 1, 2, 3].map((idx) => (
            <div key={idx} className="kpi-card">
              <div className="skeleton-bar skeleton-bar--sm" />
              <div className="skeleton-bar skeleton-bar--lg" />
              <div className="skeleton-bar skeleton-bar--md" />
            </div>
          ))}
        </div>
      ) : (
        <div className="kpi-grid">
          <article className="kpi-card">
            <div className="kpi-label">Server Health (/healthz)</div>
            <div className="kpi-value">
              <span className={`badge ${health?.status === 'ok' ? 'badge-ok' : 'badge-warn'}`}>
                {health?.status ?? 'unknown'}
              </span>
            </div>
            <div className="kpi-detail mono">{health?.node_id ?? '—'}</div>
          </article>

          <button
            type="button"
            className="kpi-card kpi-card--interactive"
            onClick={() => handleJumpToSection('playback')}
          >
            <div className="kpi-label">Active Playback</div>
            <div className="kpi-value">{streams.length}</div>
            <div className="kpi-detail">
              {streams.filter((s) => !s.paused).length} playing, {streams.filter((s) => s.paused).length} paused
            </div>
          </button>

          <button
            type="button"
            className="kpi-card kpi-card--interactive"
            onClick={() => handleJumpToSection('libraries')}
          >
            <div className="kpi-label">Background Jobs</div>
            <div className="kpi-value">{jobsRunning + jobsQueued}</div>
            <div className="kpi-detail">
              {jobsRunning} running · {jobsQueued} queued
              {jobsFailed > 0 ? ` · ${jobsFailed} failed` : ''}
            </div>
          </button>

          <article className="kpi-card">
            <div className="kpi-label">CMAF Segment Cache</div>
            <div className="kpi-value">{segHitRate}</div>
            <div className="kpi-detail">
              {segEntries} entries · {formatBytes(segUsedBytes)}
              {segMaxBytes > 0 ? ` / ${formatBytes(segMaxBytes)}` : ''}
            </div>
          </article>
        </div>
      )}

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
                  title="Active assets not attached to any media version — open Media Health for remediation guidance"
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
            <h2 className="panel-title">Media Engine &amp; Runtime</h2>
            <p className="panel-subtitle">
              Structured single-instance snapshot of the transcode scheduler, Tantivy search worker, PostgreSQL 17 pools, and Go runtime.
            </p>
          </div>
        </div>
        <div className="engine-summary-grid">
          <div className="engine-metric-card">
            <div className="kpi-label">Transcode Pool</div>
            <div className="engine-metric-value mono">
              {schedMax > 0 ? `${schedUsed} / ${schedMax} slots` : `${schedUsed} active`}
            </div>
            <div className="kpi-detail">
              {schedStreams} active stream(s) · {schedRejects} busy reject(s)
            </div>
          </div>

          <div className="engine-metric-card">
            <div className="kpi-label">Search Engine (Tantivy)</div>
            <div className="engine-metric-value">
              <span
                className={`badge ${
                  searchReady === undefined
                    ? 'badge-neutral'
                    : searchReady >= 1
                      ? 'badge-ok'
                      : 'badge-warn'
                }`}
              >
                {searchReady === undefined
                  ? 'Unavailable'
                  : searchReady >= 1
                    ? 'Ready'
                    : 'Warming / Offline'}
              </span>
            </div>
            <div className="kpi-detail mono">
              seq #{searchSeq} · {searchRestarts} restart(s)
            </div>
          </div>

          <div className="engine-metric-card">
            <div className="kpi-label">PostgreSQL 17 Pools</div>
            <div className="engine-metric-value mono">
              {pgFgMax !== undefined ? `FG ${pgFgAcq ?? 0}/${pgFgMax}` : 'FG —'}
              {' · '}
              {pgBgMax !== undefined ? `BG ${pgBgAcq ?? 0}/${pgBgMax}` : 'BG —'}
            </div>
            <div className="kpi-detail">Foreground &amp; background connection pools</div>
          </div>

          <div className="engine-metric-card">
            <div className="kpi-label">Go Runtime</div>
            <div className="engine-metric-value mono">
              {goHeapBytes !== undefined ? formatBytes(goHeapBytes) : '—'}
            </div>
            <div className="kpi-detail mono">
              {goGoroutines !== undefined ? `${goGoroutines} goroutines` : 'Telemetry pending'}
            </div>
          </div>
        </div>
      </div>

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

      <details className="panel collapsible-panel">
        <summary className="collapsible-summary">
          <div>
            <span className="panel-title">OpenMetrics Telemetry</span>
            <span className="muted-mono" style={{ marginLeft: 10 }}>
              GET /admin/v1/metrics · {parsedMetrics.length} samples
            </span>
          </div>
          <span className="badge badge-neutral">Advanced</span>
        </summary>
        <div className="collapsible-body">
          <div className="panel-header" style={{ marginBottom: 10 }}>
            <span className="muted-mono">Raw Prometheus / OpenMetrics exposition</span>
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
      </details>
    </section>
  );
}
