export type DetachedMetadataSyncDirection = 'import' | 'export';
export type DetachedMetadataRestoreConflictPolicy = 'skip' | 'overwrite';

export interface DetachedMetadataBucketStats {
  Files: number;
  Bytes: number;
}

export interface DetachedMetadataStatus {
  Enabled: boolean;
  TotalFiles: number;
  TotalBytes: number;
  Artwork: DetachedMetadataBucketStats;
  BackgroundClips: DetachedMetadataBucketStats;
  AudioWaveforms: DetachedMetadataBucketStats;
  SubtitleTimelines: DetachedMetadataBucketStats;
  Subtitles: DetachedMetadataBucketStats;
}

export interface DetachedMetadataSyncBucketSummary {
  Scanned: number;
  ToCopy: number;
  Copied: number;
  Skipped: number;
  Missing: number;
  Failed: number;
  Bytes: number;
}

export interface DetachedMetadataSyncIssue {
  Bucket: string;
  ItemId?: string;
  Reason: string;
}

export interface DetachedMetadataSyncReport {
  Direction: DetachedMetadataSyncDirection;
  DryRun: boolean;
  Artwork: DetachedMetadataSyncBucketSummary;
  BackgroundClips: DetachedMetadataSyncBucketSummary;
  AudioWaveforms: DetachedMetadataSyncBucketSummary;
  SubtitleTimelines: DetachedMetadataSyncBucketSummary;
  Subtitles: DetachedMetadataSyncBucketSummary;
  Issues: DetachedMetadataSyncIssue[];
  IssuesTruncated: boolean;
}

export interface DetachedMetadataRestoreReport {
  ConflictPolicy: DetachedMetadataRestoreConflictPolicy;
  ArchiveCreatedAt: string;
  TotalFiles: number;
  RestoredFiles: number;
  SkippedFiles: number;
  OverwrittenFiles: number;
  ConflictFiles: number;
  RestoredBytes: number;
  ReconciledSubtitles: number;
  Artwork: DetachedMetadataBucketStats;
  BackgroundClips: DetachedMetadataBucketStats;
  AudioWaveforms: DetachedMetadataBucketStats;
  SubtitleTimelines: DetachedMetadataBucketStats;
  Subtitles: DetachedMetadataBucketStats;
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

function hasOnlyFields(value: Record<string, unknown>, allowed: readonly string[]): boolean {
  return Object.keys(value).every((key) => allowed.includes(key));
}

function nonNegativeInt(value: unknown): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value >= 0;
}

function validTimestamp(value: unknown): value is string {
  return typeof value === 'string' && value.length > 0 && Number.isFinite(Date.parse(value));
}

const bucketStatsFields = ['Files', 'Bytes'] as const;
const statusFields = [
  'Enabled', 'TotalFiles', 'TotalBytes',
  'Artwork', 'BackgroundClips', 'AudioWaveforms', 'SubtitleTimelines', 'Subtitles',
] as const;
const syncBucketFields = ['Scanned', 'ToCopy', 'Copied', 'Skipped', 'Missing', 'Failed', 'Bytes'] as const;
const syncIssueFields = ['Bucket', 'ItemId', 'Reason'] as const;
const syncReportFields = [
  'Direction', 'DryRun',
  'Artwork', 'BackgroundClips', 'AudioWaveforms', 'SubtitleTimelines', 'Subtitles',
  'Issues', 'IssuesTruncated',
] as const;
const restoreReportFields = [
  'ConflictPolicy', 'ArchiveCreatedAt', 'TotalFiles',
  'RestoredFiles', 'SkippedFiles', 'OverwrittenFiles', 'ConflictFiles',
  'RestoredBytes', 'ReconciledSubtitles',
  'Artwork', 'BackgroundClips', 'AudioWaveforms', 'SubtitleTimelines', 'Subtitles',
] as const;

function parseBucketStats(value: unknown): DetachedMetadataBucketStats | null {
  if (!isRecord(value) || !hasOnlyFields(value, bucketStatsFields)) return null;
  if (!nonNegativeInt(value.Files) || !nonNegativeInt(value.Bytes)) return null;
  return { Files: value.Files, Bytes: value.Bytes };
}

function parseSyncBucket(value: unknown): DetachedMetadataSyncBucketSummary | null {
  if (!isRecord(value) || !hasOnlyFields(value, syncBucketFields)) return null;
  if (
    !nonNegativeInt(value.Scanned)
    || !nonNegativeInt(value.ToCopy)
    || !nonNegativeInt(value.Copied)
    || !nonNegativeInt(value.Skipped)
    || !nonNegativeInt(value.Missing)
    || !nonNegativeInt(value.Failed)
    || !nonNegativeInt(value.Bytes)
  ) return null;
  return {
    Scanned: value.Scanned,
    ToCopy: value.ToCopy,
    Copied: value.Copied,
    Skipped: value.Skipped,
    Missing: value.Missing,
    Failed: value.Failed,
    Bytes: value.Bytes,
  };
}

function parseSyncIssue(value: unknown): DetachedMetadataSyncIssue | null {
  if (!isRecord(value) || !hasOnlyFields(value, syncIssueFields)) return null;
  if (typeof value.Bucket !== 'string' || !value.Bucket || typeof value.Reason !== 'string' || !value.Reason) return null;
  if (value.ItemId !== undefined && typeof value.ItemId !== 'string') return null;
  return {
    Bucket: value.Bucket,
    ...(value.ItemId ? { ItemId: value.ItemId } : {}),
    Reason: value.Reason,
  };
}

export function parseDetachedMetadataStatus(payload: unknown): DetachedMetadataStatus | null {
  if (!isRecord(payload) || !hasOnlyFields(payload, ['Status']) || !isRecord(payload.Status)) return null;
  const s = payload.Status;
  if (!hasOnlyFields(s, statusFields)) return null;
  if (typeof s.Enabled !== 'boolean' || !nonNegativeInt(s.TotalFiles) || !nonNegativeInt(s.TotalBytes)) return null;
  const artwork = parseBucketStats(s.Artwork);
  const backgroundClips = parseBucketStats(s.BackgroundClips);
  const audioWaveforms = parseBucketStats(s.AudioWaveforms);
  const subtitleTimelines = parseBucketStats(s.SubtitleTimelines);
  const subtitles = parseBucketStats(s.Subtitles);
  if (!artwork || !backgroundClips || !audioWaveforms || !subtitleTimelines || !subtitles) return null;
  return {
    Enabled: s.Enabled,
    TotalFiles: s.TotalFiles,
    TotalBytes: s.TotalBytes,
    Artwork: artwork,
    BackgroundClips: backgroundClips,
    AudioWaveforms: audioWaveforms,
    SubtitleTimelines: subtitleTimelines,
    Subtitles: subtitles,
  };
}

export function parseDetachedMetadataSyncReport(
  payload: unknown,
  expectedDirection: DetachedMetadataSyncDirection,
  expectedDryRun: boolean,
): DetachedMetadataSyncReport | null {
  if (!isRecord(payload) || !hasOnlyFields(payload, ['Report']) || !isRecord(payload.Report)) return null;
  const r = payload.Report;
  if (!hasOnlyFields(r, syncReportFields)) return null;
  if (r.Direction !== expectedDirection || r.DryRun !== expectedDryRun || typeof r.IssuesTruncated !== 'boolean') return null;
  const artwork = parseSyncBucket(r.Artwork);
  const backgroundClips = parseSyncBucket(r.BackgroundClips);
  const audioWaveforms = parseSyncBucket(r.AudioWaveforms);
  const subtitleTimelines = parseSyncBucket(r.SubtitleTimelines);
  const subtitles = parseSyncBucket(r.Subtitles);
  if (!artwork || !backgroundClips || !audioWaveforms || !subtitleTimelines || !subtitles) return null;
  if (!Array.isArray(r.Issues)) return null;
  const issues: DetachedMetadataSyncIssue[] = [];
  for (const item of r.Issues) {
    const parsed = parseSyncIssue(item);
    if (!parsed) return null;
    issues.push(parsed);
  }
  return {
    Direction: expectedDirection,
    DryRun: expectedDryRun,
    Artwork: artwork,
    BackgroundClips: backgroundClips,
    AudioWaveforms: audioWaveforms,
    SubtitleTimelines: subtitleTimelines,
    Subtitles: subtitles,
    Issues: issues,
    IssuesTruncated: r.IssuesTruncated,
  };
}

export function parseDetachedMetadataRestoreReport(
  payload: unknown,
  expectedPolicy: DetachedMetadataRestoreConflictPolicy,
): DetachedMetadataRestoreReport | null {
  if (!isRecord(payload) || !hasOnlyFields(payload, ['Report']) || !isRecord(payload.Report)) return null;
  const r = payload.Report;
  if (!hasOnlyFields(r, restoreReportFields)) return null;
  if (
    r.ConflictPolicy !== expectedPolicy
    || !validTimestamp(r.ArchiveCreatedAt)
    || !nonNegativeInt(r.TotalFiles)
    || !nonNegativeInt(r.RestoredFiles)
    || !nonNegativeInt(r.SkippedFiles)
    || !nonNegativeInt(r.OverwrittenFiles)
    || !nonNegativeInt(r.ConflictFiles)
    || !nonNegativeInt(r.RestoredBytes)
    || !nonNegativeInt(r.ReconciledSubtitles)
  ) return null;
  const artwork = parseBucketStats(r.Artwork);
  const backgroundClips = parseBucketStats(r.BackgroundClips);
  const audioWaveforms = parseBucketStats(r.AudioWaveforms);
  const subtitleTimelines = parseBucketStats(r.SubtitleTimelines);
  const subtitles = parseBucketStats(r.Subtitles);
  if (!artwork || !backgroundClips || !audioWaveforms || !subtitleTimelines || !subtitles) return null;
  return {
    ConflictPolicy: expectedPolicy,
    ArchiveCreatedAt: r.ArchiveCreatedAt,
    TotalFiles: r.TotalFiles,
    RestoredFiles: r.RestoredFiles,
    SkippedFiles: r.SkippedFiles,
    OverwrittenFiles: r.OverwrittenFiles,
    ConflictFiles: r.ConflictFiles,
    RestoredBytes: r.RestoredBytes,
    ReconciledSubtitles: r.ReconciledSubtitles,
    Artwork: artwork,
    BackgroundClips: backgroundClips,
    AudioWaveforms: audioWaveforms,
    SubtitleTimelines: subtitleTimelines,
    Subtitles: subtitles,
  };
}
