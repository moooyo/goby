// OpenMetrics text parser and operational health-alert evaluator for OverviewPage.

import type { HealthResponse } from '@goby/shared/generated/adminV1Types';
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
      label: '节点就绪状态',
      severity: 'err',
      value: health.status,
      detail: `节点 ${health.node_id} 返回异常状态`,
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
      label: '后台任务队列',
      severity: failed > 0 ? 'err' : 'ok',
      value: failed > 0 ? `${failed} 个失败` : '运行正常',
      detail: `${running} 进行中 · ${queued} 排队中 · ${failed} 失败`,
    });
  }

  if (byName.has('goby_search_ready')) {
    const ready = (byName.get('goby_search_ready') ?? 0) >= 1;
    const restarts = byName.get('goby_search_restarts_total') ?? 0;
    const severity: HealthAlertSeverity = !ready ? 'err' : restarts > 0 ? 'warn' : 'ok';
    alerts.push({
      id: 'search',
      label: '搜索索引 (Tantivy)',
      severity,
      value: ready ? '已就绪' : '未就绪',
      detail:
        restarts > 0
          ? `Tantivy 索引进程已重启 ${restarts} 次`
          : 'Tantivy 索引已同步',
    });
  }

  if (byName.has('goby_identity_revocation_stale')) {
    const stale = (byName.get('goby_identity_revocation_stale') ?? 0) >= 1;
    alerts.push({
      id: 'revocation',
      label: '吊销状态缓存',
      severity: stale ? 'err' : 'ok',
      value: stale ? '已过期' : '已同步',
      detail: stale
        ? '新鲜度熔断已触发，令牌校验将按安全策略拒绝'
        : '跨节点吊销总线状态正常',
    });
  }

  if (byName.has('goby_scheduler_pool_busy_rejects_total')) {
    const rejects = byName.get('goby_scheduler_pool_busy_rejects_total') ?? 0;
    const used = byName.get('goby_scheduler_used_slots');
    const max = byName.get('goby_scheduler_max_slots');
    const slotDetail =
      used !== undefined && max !== undefined ? `已用 ${used}/${max} 路 · ` : '';
    alerts.push({
      id: 'scheduler',
      label: '转码调度池',
      severity: rejects > 0 ? 'warn' : 'ok',
      value: rejects > 0 ? `${rejects} 次繁忙拒绝` : '运行正常',
      detail: `${slotDetail}累计 ${rejects} 次槽位繁忙拒绝`,
    });
  }

  if (byName.has('goby_go_heap_alloc_bytes') || byName.has('goby_go_goroutines')) {
    const heapBytes = byName.get('goby_go_heap_alloc_bytes') ?? 0;
    const goroutines = byName.get('goby_go_goroutines') ?? 0;
    const heapWarn = heapBytes >= 768 * 1024 * 1024;
    const goroutineWarn = goroutines >= 2000;
    alerts.push({
      id: 'go_runtime',
      label: 'Go 运行时',
      severity: heapWarn || goroutineWarn ? 'warn' : 'ok',
      value: formatBytes(heapBytes),
      detail: `${goroutines.toLocaleString('zh-CN')} 个协程 · 堆内存 ${formatBytes(heapBytes)}`,
    });
  }

  return alerts;
}
