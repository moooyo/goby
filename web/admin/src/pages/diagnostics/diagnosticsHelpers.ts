import type {
  JobSummary,
  MediaDiagnosticEntry,
  MediaDiagnosticsCategory,
  MediaDiagnosticsSummary,
  MediaDuplicateGroup,
  MediaDuplicateItem,
} from '../../api/adminClient.ts';

export const PAGE_LIMIT = 50;

export const KIND_OPTIONS: ReadonlyArray<{ value: string; label: string }> = [
  { value: '', label: '全部类型' },
  { value: 'movie', label: '电影' },
  { value: 'series', label: '剧集' },
  { value: 'episode', label: '单集' },
  { value: 'album', label: '专辑' },
  { value: 'track', label: '曲目' },
  { value: 'other', label: '其他' },
];

const KIND_LABELS: Readonly<Record<string, string>> = {
  movie: '电影',
  tv: '剧集',
  series: '剧集',
  season: '季',
  episode: '单集',
  music: '音乐',
  album: '专辑',
  track: '曲目',
  mixed: '混合',
  other: '其他',
};

const ISSUE_LABELS: Readonly<Record<string, string>> = {
  unmatched: '未识别',
  unmatched_external_id: '缺少外部编号',
  missing_external_id: '缺少外部编号',
  missing_external_ids: '缺少外部编号',
  missing_poster: '缺少海报',
  missing_poster_artwork: '缺少海报',
  missing_artwork: '缺少海报',
  missing_backdrop: '缺少背景图',
  missing_backdrop_artwork: '缺少背景图',
  missing_overview: '缺少简介',
  probe_failed: '探针失败',
  probe_pending: '等待探测',
  missing_file: '缺失文件',
  orphan_asset: '孤立文件',
};

const METADATA_COVERED_ISSUES = new Set([
  'unmatched',
  'unmatched_external_id',
  'missing_external_id',
  'missing_external_ids',
  'missing_poster',
  'missing_poster_artwork',
  'missing_artwork',
  'missing_backdrop',
  'missing_backdrop_artwork',
  'missing_overview',
]);

export interface CategoryMeta {
  id: MediaDiagnosticsCategory;
  label: string;
  summaryKey: keyof MediaDiagnosticsSummary;
  toneWhenNonZero: 'warn' | 'err';
  emptyMessage: string;
}

export const CATEGORY_TABS: ReadonlyArray<CategoryMeta> = [
  {
    id: 'unmatched',
    label: '待补全元数据',
    summaryKey: 'unmatched_items',
    toneWhenNonZero: 'warn',
    emptyMessage: '当前筛选下没有待补全元数据的条目，识别状态良好。',
  },
  {
    id: 'missing_artwork',
    label: '缺少海报',
    summaryKey: 'missing_artwork_items',
    toneWhenNonZero: 'warn',
    emptyMessage: '当前筛选下没有缺少海报的条目，封面完整度良好。',
  },
  {
    id: 'probe_failed',
    label: '探针失败',
    summaryKey: 'probe_failed_assets',
    toneWhenNonZero: 'err',
    emptyMessage: '当前筛选下没有探测失败的文件，所有媒体均已正常分析。',
  },
  {
    id: 'probe_pending',
    label: '等待探测',
    summaryKey: 'probe_pending_assets',
    toneWhenNonZero: 'warn',
    emptyMessage: '当前筛选下没有等待探测的文件，分析队列已全部完成。',
  },
  {
    id: 'missing_files',
    label: '缺失文件',
    summaryKey: 'missing_assets',
    toneWhenNonZero: 'err',
    emptyMessage: '当前筛选下未检测到缺失文件，所有索引媒体路径均可正常访问。',
  },
  {
    id: 'duplicates',
    label: '重复条目',
    summaryKey: 'duplicate_groups',
    toneWhenNonZero: 'warn',
    emptyMessage: '当前筛选下未检测到重复条目，媒体目录结构整洁。',
  },
];

export const EMPTY_SUMMARY: MediaDiagnosticsSummary = {
  unmatched_items: 0,
  missing_artwork_items: 0,
  probe_failed_assets: 0,
  probe_pending_assets: 0,
  missing_assets: 0,
  orphan_assets: 0,
  duplicate_groups: 0,
};

export interface DiagnosticsPagination {
  pageLimit: number;
  rangeStart: number;
  rangeEnd: number;
  showPagination: boolean;
  hasPrevPage: boolean;
  hasNextPage: boolean;
}

export interface MetadataSignalBadge {
  key: string;
  label: string;
  tone: 'ok' | 'warn' | 'err' | 'neutral';
}

export function diagnosticTabId(category: MediaDiagnosticsCategory): string {
  return `diag-tab-${category}`;
}

export function diagnosticTabPanelId(category: MediaDiagnosticsCategory): string {
  return `diag-panel-${category}`;
}

export function formatKindLabel(kind?: string): string {
  const normalized = (kind ?? '').trim().toLowerCase();
  if (!normalized) {
    return '其他';
  }
  return KIND_LABELS[normalized] ?? kind ?? '其他';
}

export function formatProbeStateLabel(state?: string): string {
  const normalized = (state ?? '').trim().toLowerCase();
  if (!normalized) return '未知';
  if (normalized === 'failed' || normalized === 'probe_failed') return '探针失败';
  if (normalized === 'pending' || normalized === 'probe_pending') return '等待探测';
  if (normalized === 'ok' || normalized === 'done' || normalized === 'ready') return '已探测';
  if (normalized === 'rust') return '内置探针';
  if (normalized === 'ffprobe' || normalized === 'ffmpeg') return 'FFprobe 探针';
  return state ?? '未知';
}

export function formatAssetStatusLabel(status?: string): string {
  const normalized = (status ?? '').trim().toLowerCase();
  if (normalized === 'active' || normalized === 'ready') return '正常';
  if (normalized === 'missing') return '已缺失';
  if (normalized === 'deleted') return '已删除';
  if (normalized === 'probe_failed' || normalized === 'failed') return '探针失败';
  if (normalized === 'pending' || normalized === 'probe_pending') return '等待探测';
  return status ?? '未知';
}

/**
 * Deduplicates boolean metadata flags and backend issue codes into a single
 * clean Chinese badge per metadata signal (never emitting duplicate missing pills).
 */
export function buildMetadataSignalBadges(entry: MediaDiagnosticEntry): MetadataSignalBadge[] {
  const badges: MetadataSignalBadge[] = [];
  const rawIssues = entry.issues ?? [];
  const issueSet = new Set(rawIssues.map((issue) => issue.trim().toLowerCase()));

  if (entry.external_id_count > 0) {
    badges.push({
      key: 'external_ids',
      label: `${entry.external_id_count} 个外部编号`,
      tone: 'ok',
    });
  } else if (issueSet.has('unmatched')) {
    badges.push({
      key: 'unmatched',
      label: '未识别',
      tone: 'warn',
    });
  } else {
    badges.push({
      key: 'missing_external_id',
      label: '缺少外部编号',
      tone: 'warn',
    });
  }

  const missingPoster =
    !entry.has_poster ||
    issueSet.has('missing_poster') ||
    issueSet.has('missing_poster_artwork') ||
    issueSet.has('missing_artwork');
  badges.push(
    missingPoster
      ? { key: 'missing_poster', label: '缺少海报', tone: 'warn' }
      : { key: 'has_poster', label: '已有海报', tone: 'ok' },
  );

  if (issueSet.has('missing_backdrop') || issueSet.has('missing_backdrop_artwork')) {
    badges.push({
      key: 'missing_backdrop',
      label: '缺少背景图',
      tone: 'warn',
    });
  }

  const missingOverview = !entry.has_overview || issueSet.has('missing_overview');
  badges.push(
    missingOverview
      ? { key: 'missing_overview', label: '缺少简介', tone: 'neutral' }
      : { key: 'has_overview', label: '已有简介', tone: 'ok' },
  );

  const seenExtra = new Set<string>();
  for (const issue of rawIssues) {
    const normalized = issue.trim().toLowerCase();
    if (!normalized || METADATA_COVERED_ISSUES.has(normalized) || seenExtra.has(normalized)) {
      continue;
    }
    seenExtra.add(normalized);
    badges.push({
      key: `issue:${normalized}`,
      label: formatIssueLabel(issue),
      tone: 'err',
    });
  }

  return badges;
}

export function duplicateGroupKey(group: MediaDuplicateGroup): string {
  return `${group.library_id}:${group.kind}:${group.match_type}:${group.match_key}`;
}

export function pickDefaultDuplicateTarget(items: MediaDuplicateItem[]): number {
  if (items.length === 0) {
    return 0;
  }
  let best = items[0];
  for (let i = 1; i < items.length; i++) {
    const candidate = items[i];
    if (candidate.version_count !== best.version_count) {
      if (candidate.version_count > best.version_count) {
        best = candidate;
      }
      continue;
    }
    if (candidate.has_poster !== best.has_poster) {
      if (candidate.has_poster) {
        best = candidate;
      }
      continue;
    }
    if (candidate.asset_count > best.asset_count) {
      best = candidate;
    }
  }
  return best.item_id;
}

export function resolveDuplicateTargetId(
  group: MediaDuplicateGroup,
  selectedTargets: Record<string, number>,
): number {
  const key = duplicateGroupKey(group);
  const chosen = selectedTargets[key];
  if (chosen !== undefined && group.items.some((item) => item.item_id === chosen)) {
    return chosen;
  }
  return pickDefaultDuplicateTarget(group.items);
}

export function formatLastSeen(iso: string): string {
  if (!iso) {
    return '—';
  }
  const parsed = Date.parse(iso);
  if (!Number.isFinite(parsed)) {
    return iso;
  }
  return new Date(parsed).toLocaleString();
}

export function formatIssueLabel(issue: string): string {
  const normalized = issue.trim().toLowerCase();
  if (ISSUE_LABELS[normalized]) {
    return ISSUE_LABELS[normalized];
  }
  return issue.replace(/_/g, ' ');
}

export function probeStateBadgeClass(state: string): string {
  const normalized = state.toLowerCase();
  if (normalized.includes('fail') || normalized.includes('err')) {
    return 'badge-err';
  }
  if (normalized.includes('pend')) {
    return 'badge-warn';
  }
  return 'badge-neutral';
}

export function parsePositiveIntFilter(raw: string): number | undefined {
  const trimmed = raw.trim();
  if (!/^\d+$/.test(trimmed)) {
    return undefined;
  }
  const parsed = Number.parseInt(trimmed, 10);
  return Number.isSafeInteger(parsed) && parsed > 0 ? parsed : undefined;
}

export function rescanActionKey(
  entry: Pick<MediaDiagnosticEntry, 'library_id' | 'asset_id' | 'rel_path'>,
): string {
  return `rescan:${entry.library_id}:${entry.asset_id ?? entry.rel_path ?? ''}`;
}

export function computePagination(
  totalCount: number,
  reportLimit: number | undefined,
  currentCount: number,
  offset: number,
): DiagnosticsPagination {
  const pageLimit = reportLimit && reportLimit > 0 ? reportLimit : PAGE_LIMIT;
  const rangeStart = totalCount === 0 || currentCount === 0 ? 0 : offset + 1;
  const rangeEnd =
    totalCount === 0 || currentCount === 0 ? 0 : Math.min(offset + currentCount, totalCount);
  return {
    pageLimit,
    rangeStart,
    rangeEnd,
    showPagination: totalCount > pageLimit || offset > 0,
    hasPrevPage: offset > 0,
    hasNextPage: offset + pageLimit < totalCount,
  };
}

export function collectSelectableItemIds(items: readonly MediaDiagnosticEntry[]): number[] {
  const seen = new Set<number>();
  const ids: number[] = [];
  for (const entry of items) {
    const id = entry.item_id;
    if (id !== undefined && Number.isSafeInteger(id) && id > 0 && !seen.has(id)) {
      seen.add(id);
      ids.push(id);
    }
  }
  return ids;
}

export function formatBatchRescrapeSummary(
  queued: number,
  failed: number,
  skipped = 0,
): { tone: 'ok' | 'warn' | 'err'; message: string } {
  if (skipped > 0) {
    const failPart = failed > 0 ? `，失败 ${failed} 项` : '';
    return {
      tone: 'warn',
      message: `已停止批量刮削：已入队 ${queued} 项，跳过 ${skipped} 项${failPart}。`,
    };
  }
  if (failed <= 0) {
    return { tone: 'ok', message: `已入队 ${queued} 项元数据刮削任务。` };
  }
  if (queued > 0) {
    return { tone: 'warn', message: `已入队 ${queued} 项元数据刮削任务（${failed} 项失败）。` };
  }
  return { tone: 'err', message: `批量刮削未能入队（${failed} 项失败）。` };
}

export interface FailedProbeJobInfo {
  jobId: number;
  kind: string;
  error: string;
  attempts: number;
  maxAttempts: number;
  updatedAt: string;
}

export interface ProbeFailureDetail {
  preview: string;
  fullText: string;
  hasJobError: boolean;
  headerMeta: string;
}

export function extractAssetIdFromJob(
  job: Pick<JobSummary, 'payload' | 'resource_key'>,
): number | undefined {
  const payloadAssetId = job.payload?.asset_id;
  if (
    typeof payloadAssetId === 'number' &&
    Number.isSafeInteger(payloadAssetId) &&
    payloadAssetId > 0
  ) {
    return payloadAssetId;
  }
  if (typeof payloadAssetId === 'string') {
    const parsed = parsePositiveIntFilter(payloadAssetId);
    if (parsed !== undefined) {
      return parsed;
    }
  }
  const match = /(?:^|:)asset:(\d+)(?::|$)/.exec(job.resource_key ?? '');
  if (!match) {
    return undefined;
  }
  return parsePositiveIntFilter(match[1]);
}

function isProbeJobKind(kind: string): boolean {
  const normalized = kind.trim().toLowerCase();
  return (
    normalized === 'probe_media' ||
    normalized === 'media_analysis' ||
    normalized.includes('probe')
  );
}

export function indexFailedProbeJobsByAsset(
  jobs: readonly JobSummary[],
): Map<number, FailedProbeJobInfo> {
  const indexed = new Map<number, FailedProbeJobInfo>();
  for (const job of jobs) {
    if (job.state !== 'failed' || !isProbeJobKind(job.kind)) {
      continue;
    }
    const errText = job.last_error?.trim() ?? '';
    if (!errText) {
      continue;
    }
    const assetId = extractAssetIdFromJob(job);
    if (assetId === undefined) {
      continue;
    }
    const existing = indexed.get(assetId);
    if (existing) {
      const prevTs = Date.parse(existing.updatedAt);
      const nextTs = Date.parse(job.updated_at);
      const isNewer =
        Number.isFinite(nextTs) && Number.isFinite(prevTs)
          ? nextTs > prevTs || (nextTs === prevTs && job.id > existing.jobId)
          : job.id > existing.jobId;
      if (!isNewer) {
        continue;
      }
    }
    indexed.set(assetId, {
      jobId: job.id,
      kind: job.kind,
      error: errText,
      attempts: job.attempts,
      maxAttempts: job.max_attempts,
      updatedAt: job.updated_at,
    });
  }
  return indexed;
}

export function truncateErrorPreview(errorText: string, maxLen = 84): string {
  const lines = errorText
    .split(/\r?\n/)
    .map((line) => line.trim())
    .filter((line) => line.length > 0);
  if (lines.length === 0) {
    return '';
  }
  const firstLine = lines[0];
  if (firstLine.length > maxLen) {
    return `${firstLine.slice(0, maxLen).trimEnd()}…`;
  }
  return lines.length > 1 ? `${firstLine}…` : firstLine;
}

export function resolveProbeFailureDetail(
  entry: MediaDiagnosticEntry,
  failedJob?: FailedProbeJobInfo,
): ProbeFailureDetail {
  const entryRecord = entry as MediaDiagnosticEntry & {
    probe_error?: unknown;
    last_error?: unknown;
  };
  const inlineError =
    typeof entryRecord.probe_error === 'string' && entryRecord.probe_error.trim()
      ? entryRecord.probe_error.trim()
      : typeof entryRecord.last_error === 'string' && entryRecord.last_error.trim()
        ? entryRecord.last_error.trim()
        : '';
  const errorText = inlineError || failedJob?.error || '';
  if (errorText) {
    return {
      preview: truncateErrorPreview(errorText),
      fullText: errorText,
      hasJobError: true,
      headerMeta: failedJob
        ? `任务 #${failedJob.jobId} (${failedJob.kind}) · 重试 ${failedJob.attempts}/${failedJob.maxAttempts}`
        : `资源 #${entry.asset_id ?? '—'}`,
    };
  }

  const lines = [
    `资源编号：${entry.asset_id ?? '—'}`,
    `条目编号：${entry.item_id ?? '—'}`,
    `所属媒体库：${entry.library_name} (#${entry.library_id})`,
    `文件路径：${entry.rel_path || '—'}`,
    `文件状态：${formatAssetStatusLabel(entry.status)}`,
    `探测状态：${formatProbeStateLabel(entry.probe_source || 'failed')}`,
    `诊断标记：${entry.issues.length > 0 ? entry.issues.map(formatIssueLabel).join('、') : '探针失败'}`,
    `更新时间：${entry.updated_at ? formatLastSeen(entry.updated_at) : '—'}`,
    '',
    '后台任务队列中未保留最近一次探针失败的错误日志。',
    '可点击“重新探测”以重新采集探测输出，或前往媒体库查看后台任务详情。',
  ];
  return {
    preview: '探测失败，点击“查看详情”排查原因或前往后台任务查看。',
    fullText: lines.join('\n'),
    hasJobError: false,
    headerMeta: `资源 #${entry.asset_id ?? '—'}`,
  };
}
