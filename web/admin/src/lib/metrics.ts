// OpenMetrics text parser and operational health-alert evaluator for OverviewPage.

import type { HealthResponse } from '../../../shared/generated/adminV1Types.ts';
import { formatBytes } from './format.ts';

export interface OpenMetricSample {
  name: string;
  labels: Record<string, string>;
  value: number;
}

export type HealthAlertSeverity = 'ok' | 'warn' | 'err';

export interface HealthAlert {
  id: string;
  label: string;
  severity: HealthAlertSeverity;
  value: string;
  detail: string;
}

export function parseOpenMetrics(text: string): OpenMetricSample[] {
  const samples: OpenMetricSample[] = [];
  for (const rawLine of text.split(/\r?\n/)) {
    const line = rawLine.trim();
    if (!line || line.startsWith('#')) {
      continue;
    }
    const match =
      /^([a-zA-Z_:][a-zA-Z0-9_:]*)(?:\{([^}]*)\})?\s+([+-]?(?:\d+\.?\d*|\.\d+)(?:[eE][+-]?\d+)?)$/.exec(
        line,
      );
    if (!match) {
      continue;
    }
    const name = match[1];
    const labelStr = match[2] ?? '';
    const value = Number(match[3]);
    if (!Number.isFinite(value)) {
      continue;
    }
    const labels: Record<string, string> = {};
    if (labelStr) {
      const labelRe = /([a-zA-Z_][a-zA-Z0-9_]*)="((?:\\.|[^"\\])*)"/g;
      let labelMatch: RegExpExecArray | null = labelRe.exec(labelStr);
      while (labelMatch !== null) {
        labels[labelMatch[1]] = labelMatch[2].replace(/\\"/g, '"').replace(/\\\\/g, '\\');
        labelMatch = labelRe.exec(labelStr);
      }
    }
    samples.push({ name, labels, value });
  }
  return samples;
}

/**
 * Evaluate structured operational health alerts from parsed /admin/v1/metrics samples
 * and /healthz status for OverviewPage's System Health & Alerts strip.
 */
export function evaluateHealthAlerts(
  samples: OpenMetricSample[],
  health: HealthResponse | null,
): HealthAlert[] {
  const byName = new Map<string, number>();
  for (const s of samples) {
    if (Object.keys(s.labels).length === 0) {
      byName.set(s.name, s.value);
    }
  }

  const alerts: HealthAlert[] = [];

  if (health && health.status !== 'ok') {
    alerts.push({
      id: 'node_health',
      label: 'Node Readiness',
      severity: 'err',
      value: health.status,
      detail: `Node ${health.node_id} reported non-ok health status`,
    });
  }

  if (
    byName.has('goby_jobs_failed') ||
    byName.has('goby_jobs_queued') ||
    byName.has('goby_jobs_running')
  ) {
    const failed = byName.get('goby_jobs_failed') ?? 0;
    const queued = byName.get('goby_jobs_queued') ?? 0;
    const running = byName.get('goby_jobs_running') ?? 0;
    alerts.push({
      id: 'jobs',
      label: 'Background Jobs',
      severity: failed > 0 ? 'err' : 'ok',
      value: failed > 0 ? `${failed} failed` : 'Healthy',
      detail: `${running} running · ${queued} queued · ${failed} failed`,
    });
  }

  if (byName.has('goby_search_ready')) {
    const ready = (byName.get('goby_search_ready') ?? 0) >= 1;
    const restarts = byName.get('goby_search_restarts_total') ?? 0;
    const severity: HealthAlertSeverity = !ready ? 'err' : restarts > 0 ? 'warn' : 'ok';
    alerts.push({
      id: 'search',
      label: 'Search Index',
      severity,
      value: ready ? 'Ready' : 'Not Ready',
      detail:
        restarts > 0
          ? `Tantivy subprocess restarted ${restarts} time(s)`
          : 'Tantivy index caught up',
    });
  }

  if (byName.has('goby_identity_revocation_stale')) {
    const stale = (byName.get('goby_identity_revocation_stale') ?? 0) >= 1;
    alerts.push({
      id: 'revocation',
      label: 'Revocation Cache',
      severity: stale ? 'err' : 'ok',
      value: stale ? 'Stale' : 'Fresh',
      detail: stale
        ? 'Freshness fuse tripped — ticket validation is failing closed'
        : 'Cross-node revocation bus synchronized',
    });
  }

  if (byName.has('goby_scheduler_pool_busy_rejects_total')) {
    const rejects = byName.get('goby_scheduler_pool_busy_rejects_total') ?? 0;
    const used = byName.get('goby_scheduler_used_slots');
    const max = byName.get('goby_scheduler_max_slots');
    const slotDetail =
      used !== undefined && max !== undefined ? `${used}/${max} slots busy · ` : '';
    alerts.push({
      id: 'scheduler',
      label: 'Transcode Pool',
      severity: rejects > 0 ? 'warn' : 'ok',
      value: rejects > 0 ? `${rejects} rejects` : 'Nominal',
      detail: `${slotDetail}${rejects} pool-busy rejection(s)`,
    });
  }

  if (byName.has('goby_go_heap_alloc_bytes') || byName.has('goby_go_goroutines')) {
    const heapBytes = byName.get('goby_go_heap_alloc_bytes') ?? 0;
    const goroutines = byName.get('goby_go_goroutines') ?? 0;
    const heapWarn = heapBytes >= 768 * 1024 * 1024;
    const goroutineWarn = goroutines >= 2000;
    alerts.push({
      id: 'go_runtime',
      label: 'Go Runtime',
      severity: heapWarn || goroutineWarn ? 'warn' : 'ok',
      value: formatBytes(heapBytes),
      detail: `${goroutines.toLocaleString()} goroutines · heap ${formatBytes(heapBytes)}`,
    });
  }

  return alerts;
}
