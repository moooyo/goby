import { useEffect, useMemo, useState, type MutableRefObject } from 'react';
import { useQuery } from '@goby/shared/queryCache';
import type { RealtimeStatus } from '@goby/shared/realtimeEvents';
import type { AdminClient, HealthResponse } from '../../api/adminClient';
import { formatBytes, formatCountZh } from '../../lib/format';
import {
  evaluateHealthAlerts,
  parseOpenMetrics,
  type HealthAlertSeverity,
  type OpenMetricSample,
} from '../../lib/metrics';

export interface OverviewMetricsPanelProps {
  client: AdminClient;
  health: HealthResponse | null;
  realtimeStatus: RealtimeStatus;
  refreshedAt: string | null;
  refreshRef?: MutableRefObject<(() => Promise<void>) | null>;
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

export function OverviewMetricsPanel({
  client,
  health,
  realtimeStatus,
  refreshedAt,
  refreshRef,
}: OverviewMetricsPanelProps) {
  const [open, setOpen] = useState(false);
  const [metricFilter, setMetricFilter] = useState('');
  const [autoRefresh, setAutoRefresh] = useState(true);

  const telemetryPollMs = !open
    ? undefined
    : realtimeStatus === 'connected'
      ? (autoRefresh ? 15_000 : undefined)
      : 10_000;

  // Only fetch, poll, and parse /admin/v1/metrics while the advanced <details> panel is open.
  const metricsQuery = useQuery(
    ['overview', 'metrics'] as const,
    (signal) => client.getMetrics(signal),
    { enabled: open, staleTimeMs: 10_000, pollIntervalMs: telemetryPollMs },
  );

  useEffect(() => {
    if (!refreshRef) return undefined;
    refreshRef.current = open
      ? async () => {
          await metricsQuery.refetch();
        }
      : null;
    return () => {
      refreshRef.current = null;
    };
  }, [refreshRef, open, metricsQuery.refetch]);

  const metricsText = open ? (metricsQuery.data ?? '') : '';

  const parsedMetrics = useMemo(
    () => (open && metricsText ? parseOpenMetrics(metricsText) : []),
    [open, metricsText],
  );
  const healthAlerts = useMemo(
    () => (open ? evaluateHealthAlerts(parsedMetrics, health) : []),
    [open, parsedMetrics, health],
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
    if (!open) return '';
    const q = metricFilter.trim().toLowerCase();
    if (!q) {
      return metricsText;
    }
    return metricsText
      .split(/\r?\n/)
      .filter((line) => line.toLowerCase().includes(q))
      .join('\n');
  }, [open, metricsText, metricFilter]);

  const panelRefreshedAt =
    metricsQuery.updatedAt > 0
      ? new Date(metricsQuery.updatedAt).toLocaleTimeString('zh-CN', {
          hour: '2-digit',
          minute: '2-digit',
          second: '2-digit',
        })
      : refreshedAt;

  const segHits = metricByName.get('goby_segcache_hits_total') ?? 0;
  const segMisses = metricByName.get('goby_segcache_misses_total') ?? 0;
  const segHitRate =
    segHits + segMisses > 0 ? `${((segHits / (segHits + segMisses)) * 100).toFixed(1)}%` : '暂无数据';
  const segUsedBytes = metricByName.get('goby_segcache_used_bytes') ?? 0;
  const segMaxBytes = metricByName.get('goby_segcache_max_bytes') ?? 0;
  const segEntries = metricByName.get('goby_segcache_entries') ?? 0;

  const schedUsed = metricByName.get('goby_scheduler_used_slots') ?? 0;
  const schedMax = metricByName.get('goby_scheduler_max_slots') ?? 0;
  const schedStreams = metricByName.get('goby_scheduler_active_streams') ?? 0;
  const schedRejects = metricByName.get('goby_scheduler_pool_busy_rejects_total') ?? 0;

  const searchReady = metricByName.get('goby_search_ready');
  const searchSeq = metricByName.get('goby_search_last_seq') ?? 0;
  const searchRestarts = metricByName.get('goby_search_restarts_total') ?? 0;

  const pgFgAcq = findLabeledMetric(
    parsedMetrics,
    'goby_pg_pool_acquired_conns',
    'pool',
    'foreground',
  );
  const pgFgMax = findLabeledMetric(
    parsedMetrics,
    'goby_pg_pool_max_conns',
    'pool',
    'foreground',
  );
  const pgBgAcq = findLabeledMetric(
    parsedMetrics,
    'goby_pg_pool_acquired_conns',
    'pool',
    'background',
  );
  const pgBgMax = findLabeledMetric(
    parsedMetrics,
    'goby_pg_pool_max_conns',
    'pool',
    'background',
  );

  const goGoroutines = metricByName.get('goby_go_goroutines');
  const goHeapBytes = metricByName.get('goby_go_heap_alloc_bytes');

  return (
    <details
      className="panel collapsible-panel overview-advanced-panel"
      open={open}
      onToggle={(e) => setOpen(e.currentTarget.open)}
    >
      <summary className="collapsible-summary">
        <div className="overview-advanced-summary-copy">
          <span className="panel-title">运行引擎与 OpenMetrics 遥测</span>
          <span className="muted-mono">
            {open && parsedMetrics.length > 0
              ? `Tantivy · PostgreSQL 17 · Go 运行时 · ${parsedMetrics.length} 项指标`
              : 'Tantivy · PostgreSQL 17 · Go 运行时 · 展开查看实时遥测'}
          </span>
        </div>
        <span className="badge badge-neutral">高级</span>
      </summary>

      {open && (
        <div className="collapsible-body overview-advanced-body">
          <div className="overview-advanced-toolbar">
            <div className="overview-advanced-toolbar-left">
              {realtimeStatus === 'connected' ? (
                <label className="checkbox-row" htmlFor="overview-auto-refresh">
                  <input
                    id="overview-auto-refresh"
                    type="checkbox"
                    checked={autoRefresh}
                    onChange={(e) => setAutoRefresh(e.target.checked)}
                  />
                  <span>自动刷新遥测指标（每 15 秒）</span>
                </label>
              ) : (
                <span className="badge badge-warn">轮询回退（每 10 秒）</span>
              )}
              {panelRefreshedAt && <span className="muted-mono">上次更新 {panelRefreshedAt}</span>}
            </div>
            <span className={`badge ${severityBadgeClass(overallHealthSeverity)}`}>
              {overallHealthSeverity === 'err'
                ? '部分指标异常'
                : overallHealthSeverity === 'warn'
                  ? '存在告警项'
                  : '指标运行正常'}
            </span>
          </div>

          <div className="overview-advanced-section">
            <h3 className="overview-advanced-heading">媒体引擎与运行时快照</h3>
            <div className="engine-summary-grid">
              <div className="engine-metric-card">
                <div className="kpi-label">转码调度池</div>
                <div className="engine-metric-value mono">
                  {schedMax > 0 ? `${schedUsed} / ${schedMax} 路` : `${schedUsed} 路活跃`}
                </div>
                <div className="kpi-detail">
                  {schedStreams} 路活跃流 · {schedRejects} 次繁忙拒绝
                </div>
              </div>

              <div className="engine-metric-card">
                <div className="kpi-label">搜索引擎 (Tantivy)</div>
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
                      ? '不可用'
                      : searchReady >= 1
                        ? '已就绪'
                        : '预热中 / 离线'}
                  </span>
                </div>
                <div className="kpi-detail mono">
                  seq #{searchSeq} · 重启 {searchRestarts} 次
                </div>
              </div>

              <div className="engine-metric-card">
                <div className="kpi-label">PostgreSQL 17 连接池</div>
                <div className="engine-metric-value mono">
                  {pgFgMax !== undefined ? `前台 ${pgFgAcq ?? 0}/${pgFgMax}` : '前台 —'}
                  {' · '}
                  {pgBgMax !== undefined ? `后台 ${pgBgAcq ?? 0}/${pgBgMax}` : '后台 —'}
                </div>
                <div className="kpi-detail">前台请求与后台任务连接池</div>
              </div>

              <div className="engine-metric-card">
                <div className="kpi-label">Go 运行时</div>
                <div className="engine-metric-value mono">
                  {goHeapBytes !== undefined ? formatBytes(goHeapBytes) : '—'}
                </div>
                <div className="kpi-detail mono">
                  {goGoroutines !== undefined
                    ? `${goGoroutines.toLocaleString('zh-CN')} 个协程`
                    : '等待遥测数据'}
                </div>
              </div>

              <div className="engine-metric-card">
                <div className="kpi-label">CMAF 分片缓存</div>
                <div className="engine-metric-value mono">{segHitRate}</div>
                <div className="kpi-detail">
                  {formatCountZh(segEntries)} 条 · {formatBytes(segUsedBytes)}
                  {segMaxBytes > 0 ? ` / ${formatBytes(segMaxBytes)}` : ''}
                </div>
              </div>
            </div>
          </div>

          {healthAlerts.length > 0 && (
            <div className="overview-advanced-section">
              <h3 className="overview-advanced-heading">系统健康指标评估</h3>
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
            </div>
          )}

          <div className="overview-advanced-section">
            <div className="overview-metrics-head">
              <h3 className="overview-advanced-heading">原始 OpenMetrics 输出</h3>
              <input
                type="search"
                className="search-input"
                aria-label="筛选 OpenMetrics 指标"
                placeholder="筛选指标名称或标签…"
                value={metricFilter}
                onChange={(e) => setMetricFilter(e.target.value)}
              />
            </div>
            <pre className="code-viewer">
              {filteredMetrics || (metricsQuery.isLoading ? '正在加载指标…' : '暂无指标数据。')}
            </pre>
          </div>
        </div>
      )}
    </details>
  );
}
