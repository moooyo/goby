// Pure, side-effect-free admin UX logic helpers shared between React pages and unit tests.

import { AdminApiError } from '../api/adminClient.ts';
import { mbpsInputToBps } from './presets.ts';
import type {
  AdminClient,
  HealthResponse,
  JobSummary,
  LibraryKind,
  LibrarySummary,
  MediaDiagnosticsCategory,
  MediaDiagnosticsSummary,
  ScanLibraryResponse,
  UpdatePolicyRequest,
  UserRole,
} from '../api/adminClient.ts';
import type { AdminSection } from '../router.ts';

export interface ExternalIdsParseResult {
  value: Record<string, string> | undefined;
  errors: string[];
}

/**
 * Strictly parse newline-delimited external ID entries ("provider=id").
 * Rejects malformed lines missing '=', missing a key, or missing a value instead of
 * silently dropping them.
 */
export function parseExternalIdsStrict(raw: string): ExternalIdsParseResult {
  const out: Record<string, string> = {};
  const errors: string[] = [];
  const lines = raw.split(/\r?\n/);

  for (let idx = 0; idx < lines.length; idx++) {
    const trimmed = lines[idx].trim();
    if (!trimmed) {
      continue;
    }
    const lineNo = idx + 1;
    const eq = trimmed.indexOf('=');
    if (eq === -1) {
      errors.push(`第 ${lineNo} 行缺少 "=" 分隔符（需为 key=value 格式，当前为 "${trimmed}"）。`);
      continue;
    }
    const key = trimmed.slice(0, eq).trim();
    const value = trimmed.slice(eq + 1).trim();
    if (!key) {
      errors.push(`第 ${lineNo} 行 "=" 左侧的外部 ID 来源键不能为空。`);
      continue;
    }
    if (!value) {
      errors.push(`第 ${lineNo} 行 "${key}" 在 "=" 右侧的外部 ID 值不能为空。`);
      continue;
    }
    out[key] = value;
  }

  return {
    value: Object.keys(out).length > 0 ? out : undefined,
    errors,
  };
}

export type LibraryAccessMode = 'all' | 'restricted';

export interface UserPolicyFormValues {
  role: UserRole;
  maxBitrateMbps: string;
  maxActiveSessions: string;
  allowTranscode: boolean;
  allowDownload: boolean;
  maxParentalRating: string;
  blockedTags: string;
  libraryAccessMode: LibraryAccessMode;
  allowedLibraryIds: number[];
}

export type PolicyPayloadBuildResult =
  | { ok: true; request: UpdatePolicyRequest }
  | { ok: false; error: string };

/**
 * Build a validated UpdatePolicyRequest from UsersPage form state.
 * - Automatically sends clear_max_parental=true when the user previously had a
 *   parental rating limit and the admin selects Unlimited (blank).
 * - Prevents silent escalation to unrestricted access when restricted library mode
 *   is chosen with zero libraries selected.
 */
export function buildUserPolicyUpdateRequest(
  originalMaxParentalRating: number | null | undefined,
  values: UserPolicyFormValues,
): PolicyPayloadBuildResult {
  const maxBitrate = mbpsInputToBps(values.maxBitrateMbps);
  if (maxBitrate === null) {
    return {
      ok: false,
      error: '码率上限（Mbps）必须为非负数字，留空表示不限制。',
    };
  }

  const maxSessions = Number.parseInt(values.maxActiveSessions.trim() || '0', 10);
  if (!Number.isFinite(maxSessions) || maxSessions < 0) {
    return {
      ok: false,
      error: '同时播放上限必须为非负整数。',
    };
  }

  if (values.libraryAccessMode === 'restricted' && values.allowedLibraryIds.length === 0) {
    return {
      ok: false,
      error: '限制媒体库访问时请至少选择一个媒体库，或切换为“允许全部媒体库”。',
    };
  }

  const blockedTags = values.blockedTags
    .split(',')
    .map((part) => part.trim())
    .filter((part) => part.length > 0);

  const allowedLibraries =
    values.libraryAccessMode === 'all'
      ? []
      : [...values.allowedLibraryIds].sort((a, b) => a - b);

  const request: UpdatePolicyRequest = {
    role: values.role,
    max_bitrate_bps: maxBitrate,
    max_active_sessions: maxSessions,
    allow_transcode: values.allowTranscode,
    allow_download: values.allowDownload,
    blocked_tags: blockedTags,
    allowed_libraries: allowedLibraries,
  };

  const trimmedRating = values.maxParentalRating.trim();
  const hadParentalLimit =
    originalMaxParentalRating !== undefined && originalMaxParentalRating !== null;

  if (trimmedRating === '') {
    if (hadParentalLimit) {
      request.clear_max_parental = true;
    }
  } else {
    const parsedRating = Number.parseInt(trimmedRating, 10);
    if (!Number.isFinite(parsedRating) || parsedRating < 0) {
      return {
        ok: false,
        error: '最高家长分级必须为非负整数。',
      };
    }
    request.max_parental_rating = parsedRating;
  }

  return { ok: true, request };
}

export interface WebhookErrorClassification {
  shouldLogout: boolean;
  message: string;
}

/**
 * Classify errors from POST /admin/v1/webhooks/ingest.
 * A 401 when a custom X-Webhook-Token was supplied means the webhook secret was rejected
 * and must NOT sign out the active administrator Bearer session.
 */
export function classifyWebhookIngestError(
  err: unknown,
  webhookTokenInput: string,
): WebhookErrorClassification {
  const usedCustomToken = webhookTokenInput.trim().length > 0;
  if (err instanceof AdminApiError && err.status === 401) {
    if (usedCustomToken) {
      return {
        shouldLogout: false,
        message: 'Webhook 令牌校验未通过（401）',
      };
    }
    return {
      shouldLogout: true,
      message: err.message || '管理员会话已失效（401）。',
    };
  }
  return {
    shouldLogout: false,
    message: err instanceof Error ? err.message : '触发 Webhook 入库失败。',
  };
}

/**
 * Pick the highest-severity non-zero Media Health diagnostics category for
 * OverviewPage's Media Health jump action.
 */
export function pickPrimaryDiagnosticsCategory(
  summary: MediaDiagnosticsSummary | null | undefined,
): MediaDiagnosticsCategory {
  if (!summary) {
    return 'unmatched';
  }
  if (summary.probe_failed_assets > 0) {
    return 'probe_failed';
  }
  if (summary.missing_assets > 0) {
    return 'missing_files';
  }
  if (summary.unmatched_items > 0) {
    return 'unmatched';
  }
  if (summary.missing_artwork_items > 0) {
    return 'missing_artwork';
  }
  if (summary.probe_pending_assets > 0) {
    return 'probe_pending';
  }
  if (summary.duplicate_groups > 0) {
    return 'duplicates';
  }
  return 'unmatched';
}

export function formatLibraryKindLabel(kind: LibraryKind | string): string {
  switch (kind.toLowerCase()) {
    case 'movie':
      return '电影';
    case 'tv':
      return '剧集';
    case 'music':
      return '音乐';
    case 'mixed':
      return '混合';
    default:
      return kind || '媒体库';
  }
}

export function formatJobKindLabel(kind: string): string {
  switch (kind.toLowerCase()) {
    case 'library_scan':
      return '媒体库扫描';
    case 'sidecar_import':
      return '本地元信息导入';
    case 'metadata_scrape':
      return '元数据刮削';
    case 'subtitle_extract':
      return '字幕提取';
    case 'probe_media':
    case 'media_probe':
    case 'probe_asset':
      return '媒体探测';
    case 'asset_local_ingest':
      return '本地资产入库';
    case 'media_analysis':
      return '媒体分析';
    case 'metadata_export':
      return '元数据导出';
    default:
      return kind || '后台任务';
  }
}

export type OverviewJobStateBucket = 'running' | 'queued' | 'done' | 'failed';

export function normalizeOverviewJobState(state: string): OverviewJobStateBucket {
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
    default:
      return 'queued';
  }
}

export function formatJobStateLabel(state: string): string {
  switch (normalizeOverviewJobState(state)) {
    case 'running':
      return '进行中';
    case 'queued':
      return '排队中';
    case 'done':
      return '已完成';
    case 'failed':
      return '失败';
  }
}

export function extractOverviewJobLibraryId(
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

export type OverviewPendingTarget =
  | { kind: 'diagnostics'; category: MediaDiagnosticsCategory }
  | { kind: 'section'; section: AdminSection }
  | { kind: 'refresh' };

export interface OverviewPendingItem {
  id: string;
  severity: 'err' | 'warn';
  categoryLabel: string;
  title: string;
  description: string;
  count: number;
  countLabel: string;
  actionLabel: string;
  target: OverviewPendingTarget;
}

export interface OverviewPendingInput {
  health: HealthResponse | null;
  healthError?: string | null;
  diagnostics: MediaDiagnosticsSummary | null;
  failedJobs: readonly JobSummary[];
}

/**
 * Build prioritized Design 3 pending action rows for OverviewPage from real
 * diagnostics summary, failed background jobs, and node health status.
 */
export function buildOverviewPendingItems(input: OverviewPendingInput): OverviewPendingItem[] {
  const items: OverviewPendingItem[] = [];
  const { health, healthError, diagnostics, failedJobs } = input;

  if (healthError || (health && health.status !== 'ok')) {
    items.push({
      id: 'pending:health',
      severity: 'err',
      categoryLabel: '服务',
      title: '服务器状态异常',
      description: healthError
        ? '最近一次服务检查失败，请确认后台进程与网络连通性。'
        : `节点 ${health?.node_id ?? ''} 返回异常状态（${health?.status ?? 'unknown'}）。`,
      count: 1,
      countLabel: '1 项',
      actionLabel: '重新检查',
      target: { kind: 'refresh' },
    });
  }

  if (diagnostics && diagnostics.missing_assets > 0) {
    const n = diagnostics.missing_assets;
    items.push({
      id: 'pending:missing_files',
      severity: 'err',
      categoryLabel: '存储',
      title: '缺失文件',
      description: `${n} 个媒体文件的存储路径已无法读取或已被移动，请核对媒体库挂载目录。`,
      count: n,
      countLabel: `${n} 项`,
      actionLabel: '去处理',
      target: { kind: 'diagnostics', category: 'missing_files' },
    });
  }

  if (diagnostics && diagnostics.probe_failed_assets > 0) {
    const n = diagnostics.probe_failed_assets;
    items.push({
      id: 'pending:probe_failed',
      severity: 'err',
      categoryLabel: '媒体',
      title: '探针失败',
      description: `${n} 个文件未能读取音视频流信息，可能导致无法播放，建议重新探测。`,
      count: n,
      countLabel: `${n} 项`,
      actionLabel: '去处理',
      target: { kind: 'diagnostics', category: 'probe_failed' },
    });
  }

  if (failedJobs.length > 0) {
    const latest = failedJobs[0];
    const kindLabel = latest ? formatJobKindLabel(latest.kind) : '后台任务';
    const errText = latest?.last_error?.trim();
    items.push({
      id: 'pending:failed_jobs',
      severity: 'warn',
      categoryLabel: '任务',
      title: '失败任务',
      description: errText
        ? `最近失败的“${kindLabel}”报错：${errText}`
        : `最近有 ${failedJobs.length} 个后台任务运行失败，请查看队列并按需重试。`,
      count: failedJobs.length,
      countLabel: `${failedJobs.length} 个`,
      actionLabel: '去处理',
      target: { kind: 'section', section: 'libraries' },
    });
  }

  if (diagnostics && diagnostics.unmatched_items > 0) {
    const n = diagnostics.unmatched_items;
    items.push({
      id: 'pending:unmatched',
      severity: 'warn',
      categoryLabel: '元数据',
      title: '待补全元数据',
      description: `${n} 部内容尚未匹配外部元数据标识，可前往媒体健康批量刮削或手动识别。`,
      count: n,
      countLabel: `${n} 项`,
      actionLabel: '去处理',
      target: { kind: 'diagnostics', category: 'unmatched' },
    });
  }

  if (diagnostics && diagnostics.missing_artwork_items > 0) {
    const n = diagnostics.missing_artwork_items;
    items.push({
      id: 'pending:missing_artwork',
      severity: 'warn',
      categoryLabel: '元数据',
      title: '缺少海报图片',
      description: `${n} 部内容缺少主封面海报，可在媒体健康中重新刮削或上传图片。`,
      count: n,
      countLabel: `${n} 项`,
      actionLabel: '去处理',
      target: { kind: 'diagnostics', category: 'missing_artwork' },
    });
  }

  if (diagnostics && diagnostics.duplicate_groups > 0) {
    const n = diagnostics.duplicate_groups;
    items.push({
      id: 'pending:duplicates',
      severity: 'warn',
      categoryLabel: '整理',
      title: '重复条目',
      description: `检测到 ${n} 组可能重复的媒体条目，可在媒体健康中合并版本或拆分管理。`,
      count: n,
      countLabel: `${n} 组`,
      actionLabel: '去处理',
      target: { kind: 'diagnostics', category: 'duplicates' },
    });
  }

  if (diagnostics && diagnostics.probe_pending_assets > 0) {
    const n = diagnostics.probe_pending_assets;
    items.push({
      id: 'pending:probe_pending',
      severity: 'warn',
      categoryLabel: '媒体',
      title: '待探测文件',
      description: `${n} 个文件仍在等待媒体探测，若长时间未完成可手动重新触发。`,
      count: n,
      countLabel: `${n} 项`,
      actionLabel: '去处理',
      target: { kind: 'diagnostics', category: 'probe_pending' },
    });
  }

  return items;
}

export interface RecentLibraryScanEntry {
  library: LibrarySummary;
  latestJob: JobSummary | null;
  stateBucket: OverviewJobStateBucket | 'never';
  statusLabel: string;
  timestamp: string | null;
  detail: string;
}

function jobTimestampMs(job: Pick<JobSummary, 'updated_at' | 'created_at'>): number {
  const updated = Date.parse(job.updated_at);
  if (Number.isFinite(updated)) {
    return updated;
  }
  const created = Date.parse(job.created_at);
  return Number.isFinite(created) ? created : 0;
}

/**
 * Derive latest scan status per library (up to `limit`, default 6) sorted by most recent scan first.
 */
export function deriveRecentLibraryScans(
  libraries: readonly LibrarySummary[],
  jobs: readonly JobSummary[],
  limit = 6,
): RecentLibraryScanEntry[] {
  const latestByLibrary = new Map<number, { job: JobSummary; ts: number }>();

  for (const job of jobs) {
    if (job.kind !== 'library_scan') {
      continue;
    }
    const libId = extractOverviewJobLibraryId(job);
    if (libId === null) {
      continue;
    }
    const ts = jobTimestampMs(job);
    const existing = latestByLibrary.get(libId);
    if (!existing || ts > existing.ts || (ts === existing.ts && job.id > existing.job.id)) {
      latestByLibrary.set(libId, { job, ts });
    }
  }

  const entries: Array<RecentLibraryScanEntry & { sortTs: number }> = libraries.map((library) => {
    const found = latestByLibrary.get(library.id);
    if (!found) {
      return {
        library,
        latestJob: null,
        stateBucket: 'never',
        statusLabel: '尚未扫描',
        timestamp: null,
        detail: `${formatLibraryKindLabel(library.kind)} · ${library.item_count.toLocaleString('zh-CN')} 部内容`,
        sortTs: -1,
      };
    }

    const { job, ts } = found;
    const bucket = normalizeOverviewJobState(job.state);
    const errSnippet = job.last_error?.trim();
    const detail =
      bucket === 'failed' && errSnippet
        ? errSnippet
        : `${formatLibraryKindLabel(library.kind)} · ${library.item_count.toLocaleString('zh-CN')} 部内容`;

    return {
      library,
      latestJob: job,
      stateBucket: bucket,
      statusLabel: formatJobStateLabel(job.state),
      timestamp: job.updated_at || job.created_at || null,
      detail,
      sortTs: ts,
    };
  });

  entries.sort((a, b) => {
    if (b.sortTs !== a.sortTs) {
      return b.sortTs - a.sortTs;
    }
    return a.library.id - b.library.id;
  });

  return entries.slice(0, Math.max(0, limit)).map(({ sortTs: _unused, ...entry }) => entry);
}

export function formatScanAllSummaryZh(
  enqueued: number,
  deduplicated: number,
  failed: number,
): { tone: 'ok' | 'warn' | 'err'; message: string } {
  const succeeded = enqueued + deduplicated;
  if (failed > 0 && succeeded === 0) {
    return {
      tone: 'err',
      message: `全部 ${failed} 个媒体库扫描触发失败，请稍后重试。`,
    };
  }
  const parts: string[] = [];
  if (enqueued > 0) {
    parts.push(`已加入扫描队列 ${enqueued} 个`);
  }
  if (deduplicated > 0) {
    parts.push(`${deduplicated} 个已在队列中`);
  }
  if (failed > 0) {
    parts.push(`${failed} 个失败`);
    return {
      tone: 'warn',
      message: `扫描全部媒体库部分完成：${parts.join('，')}。`,
    };
  }
  return {
    tone: 'ok',
    message:
      parts.length > 0
        ? `已请求扫描媒体库：${parts.join('，')}。`
        : '当前没有需要扫描的媒体库。',
  };
}

export interface EnqueueAllLibraryScansOptions {
  readonly force?: boolean;
  readonly onLibraryStart?: (library: LibrarySummary) => void;
  readonly onLibraryFinish?: (library: LibrarySummary, completed: number, total: number) => void;
}

export interface EnqueueAllLibraryScansResult {
  readonly enqueued: number;
  readonly deduplicated: number;
  readonly failed: number;
  readonly results: Array<{
    readonly library: LibrarySummary;
    readonly response: ScanLibraryResponse;
  }>;
}

/**
 * Concurrently enqueues scans for all supplied libraries via `Promise.all`,
 * aggregating enqueued/deduplicated/failed counts for OverviewPage and LibrariesPage.
 */
export async function enqueueAllLibraryScans(
  client: Pick<AdminClient, 'enqueueLibraryScan'>,
  libraries: readonly LibrarySummary[],
  opts: EnqueueAllLibraryScansOptions = {},
): Promise<EnqueueAllLibraryScansResult> {
  const force = Boolean(opts.force);
  let enqueued = 0;
  let deduplicated = 0;
  let failed = 0;
  let completed = 0;
  const results: Array<{ library: LibrarySummary; response: ScanLibraryResponse }> = [];

  await Promise.all(
    libraries.map(async (library) => {
      opts.onLibraryStart?.(library);
      try {
        const response = await client.enqueueLibraryScan(library.id, { force });
        results.push({ library, response });
        if (response.enqueued) {
          enqueued += 1;
        } else {
          deduplicated += 1;
        }
      } catch {
        failed += 1;
      } finally {
        completed += 1;
        opts.onLibraryFinish?.(library, completed, libraries.length);
      }
    }),
  );

  return { enqueued, deduplicated, failed, results };
}
