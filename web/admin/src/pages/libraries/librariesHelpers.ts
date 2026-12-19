import { formatBytes } from '../../lib/format.ts';
import type {
  JobSummary,
  JobState,
  LibraryKind,
  OrderingScheme,
  ScanLibraryResponse,
} from '../../api/adminClient.ts';

export type LibrariesTab = 'libraries' | 'jobs' | 'webhooks';

export type JobStateFilter = '' | 'active' | 'done' | 'failed' | 'cancelled';

export interface ScanHistoryEntry extends ScanLibraryResponse {
  libraryName?: string;
  requestedAt: string;
  force: boolean;
}

export interface LibraryJobStatus {
  running: number;
  queued: number;
  failed: number;
}

export interface LatestLibraryJob {
  id: number;
  kind: string;
  state: string;
  updatedAt: string;
  lastError?: string;
}

export interface JobStateCounts {
  all: number;
  active: number;
  running: number;
  queued: number;
  done: number;
  failed: number;
  cancelled: number;
}

export const JOB_STATE_PILLS: ReadonlyArray<{ value: JobStateFilter; label: string }> = [
  { value: '', label: '全部' },
  { value: 'active', label: '进行中' },
  { value: 'done', label: '已完成' },
  { value: 'failed', label: '失败' },
  { value: 'cancelled', label: '已取消' },
];

export const LIBRARY_KINDS: ReadonlyArray<{ value: LibraryKind; label: string }> = [
  { value: 'movie', label: '电影' },
  { value: 'tv', label: '剧集' },
  { value: 'music', label: '音乐' },
  { value: 'mixed', label: '混合' },
];

export const ORDERING_SCHEMES: ReadonlyArray<{ value: '' | OrderingScheme; label: string }> = [
  { value: '', label: '默认（保持不变）' },
  { value: 'aired', label: '播出顺序' },
  { value: 'dvd', label: 'DVD 顺序' },
  { value: 'absolute', label: '绝对集数' },
  { value: 'custom', label: '自定义顺序' },
];

export const STANDARD_JOB_KINDS: readonly string[] = [
  'library_scan',
  'sidecar_import',
  'metadata_scrape',
  'subtitle_extract',
  'probe_media',
  'media_analysis',
];

const LIBRARY_KIND_LABELS: Readonly<Record<string, string>> = {
  movie: '电影',
  tv: '剧集',
  music: '音乐',
  mixed: '混合',
};

const ORDERING_SCHEME_LABELS: Readonly<Record<string, string>> = {
  aired: '播出顺序',
  dvd: 'DVD 顺序',
  absolute: '绝对集数',
  custom: '自定义顺序',
};

const JOB_KIND_LABELS: Readonly<Record<string, string>> = {
  scan: '媒体库扫描',
  library_scan: '媒体库扫描',
  probe: '媒体探针',
  probe_media: '媒体探针',
  probe_asset: '单文件探针',
  asset_local_ingest: '本地资产入库',
  metadata: '元数据刮削',
  metadata_scrape: '元数据刮削',
  sidecar_import: '本地元数据导入',
  subtitle_extract: '字幕提取',
  media_analysis: '媒体分析',
  trickplay: '缩略图生成',
  bif_generate: '缩略图生成',
  thumbnail: '缩略图生成',
};

export function formatLibraryKind(kind: string): string {
  return LIBRARY_KIND_LABELS[kind.toLowerCase()] ?? kind;
}

export function formatOrderingScheme(scheme?: string): string {
  if (!scheme) {
    return '';
  }
  return ORDERING_SCHEME_LABELS[scheme.toLowerCase()] ?? scheme;
}

export function formatJobKind(kind: string): string {
  if (!kind) {
    return '未知任务';
  }
  return JOB_KIND_LABELS[kind.toLowerCase()] ?? kind;
}

export function formatJobState(state: string): string {
  switch (state.toLowerCase()) {
    case 'running':
    case 'claimed':
    case 'in_progress':
      return '进行中';
    case 'queued':
    case 'pending':
      return '排队中';
    case 'done':
    case 'completed':
    case 'succeeded':
      return '已完成';
    case 'failed':
    case 'dead':
    case 'error':
      return '失败';
    case 'cancelled':
    case 'canceled':
      return '已取消';
    default:
      return state;
  }
}

export function normalizeJobStateFilter(input?: '' | JobState | JobStateFilter): JobStateFilter {
  if (!input) {
    return '';
  }
  switch (input) {
    case 'active':
    case 'running':
    case 'queued':
      return 'active';
    case 'done':
      return 'done';
    case 'failed':
      return 'failed';
    case 'cancelled':
      return 'cancelled';
    default:
      return '';
  }
}

export function jobStateBadgeClass(state: string): string {
  switch (state.toLowerCase()) {
    case 'completed':
    case 'succeeded':
    case 'done':
      return 'badge-ok';
    case 'running':
    case 'claimed':
    case 'in_progress':
      return 'badge-acc';
    case 'failed':
    case 'dead':
    case 'error':
      return 'badge-err';
    case 'cancelled':
    case 'canceled':
      return 'badge-neutral';
    default:
      return 'badge-warn';
  }
}

export function formatJobTimestamp(iso: string): string {
  if (!iso) {
    return '—';
  }
  const parsed = Date.parse(iso);
  if (!Number.isFinite(parsed)) {
    return iso;
  }
  return new Date(parsed).toLocaleTimeString('zh-CN', { hour12: false });
}

export function summarizeJobPayload(payload?: Record<string, unknown>): string[] {
  if (!payload || typeof payload !== 'object') {
    return [];
  }
  const parts: string[] = [];
  if (typeof payload.library_id === 'number' && payload.library_id > 0) {
    parts.push(`媒体库 #${payload.library_id}`);
  }
  if (typeof payload.prefix === 'string' && payload.prefix.trim()) {
    parts.push(`子路径：${payload.prefix.trim()}`);
  }
  if (payload.force === true) {
    parts.push('强制刷新');
  }
  if (typeof payload.codec === 'string' && payload.codec.trim()) {
    parts.push(`格式：${payload.codec.trim()}`);
  }
  if (typeof payload.size_bytes === 'number' && payload.size_bytes > 0) {
    parts.push(formatBytes(payload.size_bytes));
  }
  if (typeof payload.blob_key === 'string' && payload.blob_key.trim()) {
    parts.push(`对象：${payload.blob_key.trim().slice(0, 12)}…`);
  }
  return parts;
}

export function collectAvailableJobKinds(jobs: ReadonlyArray<Pick<JobSummary, 'kind'>>): string[] {
  const set = new Set<string>(STANDARD_JOB_KINDS);
  for (const job of jobs) {
    if (job.kind) {
      set.add(job.kind);
    }
  }
  return Array.from(set).sort();
}

export function parseWebhookPaths(raw: string): string[] {
  return raw
    .split(/\r?\n/)
    .map((line) => line.trim())
    .filter((line) => line.length > 0);
}

export function buildWebhookEndpointSnippet(endpointUrl: string, sampleLibraryId: number): string {
  return [
    `POST ${endpointUrl}`,
    'Content-Type: application/json',
    '# 鉴权方式（三选一）：',
    'X-Webhook-Token: <GOBY_WEBHOOK_TOKEN>',
    'X-Api-Key: <GOBY_WEBHOOK_TOKEN>',
    'Authorization: Bearer <GOBY_WEBHOOK_TOKEN 或管理员令牌>',
    '',
    '# 原生定向扫描请求体示例：',
    JSON.stringify(
      {
        library_id: sampleLibraryId,
        paths: ['Movies/Dune (2021)/Dune.mkv'],
      },
      null,
      2,
    ),
    '',
    '# Radarr / Sonarr / Lidarr：直接将 Custom Webhook URL',
    '# 指向上述地址即可（支持 Download / Upgrade / Rename / Test 事件）。',
  ].join('\n');
}

function normalizeJobLifecycleBucket(
  state: string,
): 'running' | 'queued' | 'failed' | 'done' | 'cancelled' {
  switch (state.toLowerCase()) {
    case 'completed':
    case 'succeeded':
    case 'done':
      return 'done';
    case 'running':
    case 'claimed':
    case 'in_progress':
      return 'running';
    case 'failed':
    case 'dead':
    case 'error':
      return 'failed';
    case 'cancelled':
    case 'canceled':
      return 'cancelled';
    default:
      return 'queued';
  }
}

export function matchesJobStateFilter(state: string, filter: JobStateFilter): boolean {
  if (!filter) {
    return true;
  }
  const bucket = normalizeJobLifecycleBucket(state);
  if (filter === 'active') {
    return bucket === 'running' || bucket === 'queued';
  }
  return bucket === filter;
}

export function extractJobLibraryId(
  job: Pick<JobSummary, 'resource_key' | 'payload'>,
): number | null {
  const rawPayloadId = job.payload?.library_id;
  if (typeof rawPayloadId === 'number' && Number.isSafeInteger(rawPayloadId) && rawPayloadId > 0) {
    return rawPayloadId;
  }
  if (typeof rawPayloadId === 'string' && /^\d+$/.test(rawPayloadId.trim())) {
    const parsed = Number.parseInt(rawPayloadId.trim(), 10);
    if (Number.isSafeInteger(parsed) && parsed > 0) {
      return parsed;
    }
  }
  if (typeof job.resource_key === 'string') {
    const match = /^library:(\d+)(?:$|:)/i.exec(job.resource_key.trim());
    if (match) {
      const parsed = Number.parseInt(match[1], 10);
      if (Number.isSafeInteger(parsed) && parsed > 0) {
        return parsed;
      }
    }
  }
  return null;
}

export function summarizeLibraryJobStatuses(
  jobs: ReadonlyArray<Pick<JobSummary, 'state' | 'resource_key' | 'payload'>>,
): Record<number, LibraryJobStatus> {
  const result: Record<number, LibraryJobStatus> = {};
  for (const job of jobs) {
    const libId = extractJobLibraryId(job);
    if (libId === null) {
      continue;
    }
    const bucket = normalizeJobLifecycleBucket(job.state);
    if (bucket === 'done' || bucket === 'cancelled') {
      continue;
    }
    const entry = result[libId] ?? { running: 0, queued: 0, failed: 0 };
    entry[bucket] += 1;
    result[libId] = entry;
  }
  return result;
}

export function summarizeLatestLibraryJobs(
  jobs: ReadonlyArray<
    Pick<JobSummary, 'id' | 'kind' | 'state' | 'updated_at' | 'last_error' | 'resource_key' | 'payload'>
  >,
): Record<number, LatestLibraryJob> {
  const result: Record<number, LatestLibraryJob> = {};
  for (const job of jobs) {
    const libId = extractJobLibraryId(job);
    if (libId === null) {
      continue;
    }
    const existing = result[libId];
    const jobTs = Date.parse(job.updated_at) || 0;
    const existingTs = existing ? Date.parse(existing.updatedAt) || 0 : -1;
    if (!existing || jobTs > existingTs || (jobTs === existingTs && job.id > existing.id)) {
      result[libId] = {
        id: job.id,
        kind: job.kind,
        state: job.state,
        updatedAt: job.updated_at,
        lastError: job.last_error,
      };
    }
  }
  return result;
}

export function countJobsByState(
  jobs: ReadonlyArray<Pick<JobSummary, 'state' | 'kind'>>,
  kindFilter = '',
): JobStateCounts {
  const counts: JobStateCounts = {
    all: 0,
    active: 0,
    running: 0,
    queued: 0,
    done: 0,
    failed: 0,
    cancelled: 0,
  };
  const trimmedKind = kindFilter.trim();
  for (const job of jobs) {
    if (trimmedKind && job.kind !== trimmedKind) {
      continue;
    }
    counts.all += 1;
    const bucket = normalizeJobLifecycleBucket(job.state);
    counts[bucket] += 1;
    if (bucket === 'running' || bucket === 'queued') {
      counts.active += 1;
    }
  }
  return counts;
}

export function formatLibraryScanToast(
  libraryName: string,
  jobId: number,
  enqueued: boolean,
  prefix?: string,
): string {
  const trimmedPrefix = prefix?.trim();
  if (trimmedPrefix) {
    return enqueued
      ? `已受理扫描「${libraryName}」子路径「${trimmedPrefix}」的请求（任务 #${jobId}）。`
      : `「${libraryName}」子路径「${trimmedPrefix}」已有扫描任务排队中（任务 #${jobId}）。`;
  }
  return enqueued
    ? `已受理扫描「${libraryName}」的请求（任务 #${jobId}）。`
    : `「${libraryName}」已有扫描任务排队中（任务 #${jobId}）。`;
}

export function formatScanAllSummary(
  enqueued: number,
  deduplicated: number,
  failed: number,
): { tone: 'ok' | 'warn' | 'err'; message: string } {
  const succeeded = enqueued + deduplicated;
  if (failed > 0 && succeeded === 0) {
    return {
      tone: 'err',
      message: `全部 ${failed} 个媒体库的扫描请求均失败。`,
    };
  }
  const parts: string[] = [];
  if (enqueued > 0) {
    parts.push(`已入队 ${enqueued} 个`);
  }
  if (deduplicated > 0) {
    parts.push(`已在队列 ${deduplicated} 个`);
  }
  if (failed > 0) {
    parts.push(`失败 ${failed} 个`);
    return {
      tone: 'warn',
      message: `全部媒体库扫描已提交，部分出错：${parts.join('，')}。`,
    };
  }
  return {
    tone: 'ok',
    message: `已发起全部媒体库扫描：${parts.join('，') || '无媒体库'}。`,
  };
}
