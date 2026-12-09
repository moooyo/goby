import { ApiError, authenticatedRequest, authenticatedResponse } from './api.ts';
import { isNonNegativeInt, isRecord, isTimestamp } from './validation.ts';

export const LOGICAL_BACKUP_FORMAT_VERSION = 'goby.logical.v1' as const;
export const LOGICAL_BACKUP_MAX_BODY_BYTES = 64 * 1024 * 1024;
export const LOGICAL_BACKUP_MAX_PASSPHRASE_BYTES = 1024;
export const LOGICAL_BACKUP_PASSPHRASE_HEADER = 'X-Goby-Backup-Passphrase';
export const LOGICAL_BACKUP_VERSION_HEADER = 'X-Goby-Logical-Backup-Version';

export const LOGICAL_BACKUP_CANONICAL_STREAMS = [
  'users.ndjson',
  'watch_state.ndjson',
  'metadata_overrides.ndjson',
  'collections.ndjson',
  'settings.ndjson',
] as const;

export type LogicalBackupConflictStrategy = 'merge_latest' | 'skip' | 'overwrite';

const validStrategies: readonly LogicalBackupConflictStrategy[] = ['merge_latest', 'skip', 'overwrite'];

export interface LogicalBackupStreamSummary {
  record_count: number;
  sha256: string;
  bytes: number;
}

export interface LogicalBackupManifest {
  format_version: string;
  server_id: string;
  server_version: string;
  exported_at: string;
  encrypted: boolean;
  includes_secrets: boolean;
  includes_credentials?: boolean;
  streams: Record<string, LogicalBackupStreamSummary>;
}

export interface LogicalBackupCategoryReport {
  imported: number;
  updated: number;
  skipped: number;
  dry_run: number;
}

export interface LogicalBackupImportReport {
  manifest: LogicalBackupManifest;
  dry_run: boolean;
  strategy: LogicalBackupConflictStrategy;
  users: LogicalBackupCategoryReport;
  watch_states: LogicalBackupCategoryReport;
  metadata_overrides: LogicalBackupCategoryReport;
  collections: LogicalBackupCategoryReport;
  settings: LogicalBackupCategoryReport;
}

export interface LogicalBackupExportRequest {
  includeSecrets?: boolean;
  includeCredentials?: boolean;
  passphrase?: string;
}

export interface LogicalBackupExportResult {
  blob: Blob;
  filename: string;
  formatVersion: string;
}

export interface LogicalBackupImportOptions {
  dryRun: boolean;
  strategy: LogicalBackupConflictStrategy;
  passphrase?: string;
}

export type LogicalExportValidationError =
  | 'secrets_require_encryption'
  | 'passphrase_too_long'
  | 'invalid_passphrase';

function hasUnpairedSurrogate(value: string): boolean {
  for (let index = 0; index < value.length; index += 1) {
    const code = value.charCodeAt(index);
    if (code >= 0xd800 && code <= 0xdbff) {
      const next = value.charCodeAt(index + 1);
      if (!(next >= 0xdc00 && next <= 0xdfff)) return true;
      index += 1;
    } else if (code >= 0xdc00 && code <= 0xdfff) {
      return true;
    }
  }
  return false;
}

export function validateLogicalExportRequest(
  req: LogicalBackupExportRequest,
): LogicalExportValidationError | null {
  const passphrase = req.passphrase ?? '';
  if (hasUnpairedSurrogate(passphrase)) {
    return 'invalid_passphrase';
  }
  if (passphrase.length > 0 && new TextEncoder().encode(passphrase).byteLength > LOGICAL_BACKUP_MAX_PASSPHRASE_BYTES) {
    return 'passphrase_too_long';
  }
  if ((req.includeSecrets || req.includeCredentials) && passphrase.trim().length === 0) {
    return 'secrets_require_encryption';
  }
  return null;
}

export function formatBundleSize(bytes: number, locale = 'en-US'): string {
  if (!Number.isFinite(bytes) || bytes <= 0) return '0 B';
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB'] as const;
  let value = bytes;
  let unit = 0;
  while (unit < units.length - 1 && value >= 1024) {
    value /= 1024;
    unit += 1;
  }
  if (unit === 0) {
    return `${Math.round(value).toLocaleString(locale)} B`;
  }
  const rounded = Math.round(value * 10) / 10;
  return `${rounded.toLocaleString(locale, { maximumFractionDigits: 1 })} ${units[unit]}`;
}

function sanitizeFilename(candidate: string): string | null {
  const trimmed = candidate.trim();
  if (!trimmed || trimmed === '.' || trimmed === '..') return null;
  if (/[\\/\u0000-\u001f\u007f]/.test(trimmed)) return null;
  return trimmed;
}

export function parseContentDispositionFilename(
  header: string | null | undefined,
  fallback = 'goby-logical-backup.tar.gz',
): string {
  if (!header) return fallback;

  const starMatch = /;\s*filename\*\s*=\s*(?:UTF-8''|utf-8'')([^;]+)/i.exec(header);
  if (starMatch?.[1]) {
    try {
      const decoded = decodeURIComponent(starMatch[1].trim().replace(/^"(.*)"$/, '$1'));
      const clean = sanitizeFilename(decoded);
      if (clean) return clean;
    } catch {
      // Fall through to standard filename parameter parsing.
    }
  }

  const quotedMatch = /;\s*filename\s*=\s*"((?:\\.|[^"\\])*)"/i.exec(header);
  if (quotedMatch?.[1]) {
    const unescaped = quotedMatch[1].replace(/\\(.)/g, '$1');
    const clean = sanitizeFilename(unescaped);
    if (clean) return clean;
  }

  const tokenMatch = /;\s*filename\s*=\s*([^;\s]+)/i.exec(header);
  if (tokenMatch?.[1]) {
    const clean = sanitizeFilename(tokenMatch[1]);
    if (clean) return clean;
  }

  return fallback;
}

function invalidResponse(): ApiError {
  return new ApiError('The server returned an invalid response. Please try again.', {
    status: 200,
    code: 'invalid_response',
  });
}

function payloadByteLength(file: Blob | ArrayBuffer): number {
  if (file instanceof ArrayBuffer) return file.byteLength;
  return file.size;
}

function parseStreamSummary(value: unknown): LogicalBackupStreamSummary | null {
  if (!isRecord(value)) return null;
  if (
    !isNonNegativeInt(value.record_count)
    || !isNonNegativeInt(value.bytes)
    || typeof value.sha256 !== 'string'
    || !/^[0-9a-f]{64}$/i.test(value.sha256)
  ) {
    return null;
  }
  return {
    record_count: value.record_count,
    sha256: value.sha256,
    bytes: value.bytes,
  };
}

export function parseLogicalBackupManifest(value: unknown): LogicalBackupManifest | null {
  if (!isRecord(value)) return null;
  if (
    typeof value.format_version !== 'string'
    || value.format_version.length === 0
    || typeof value.server_id !== 'string'
    || typeof value.server_version !== 'string'
    || !isTimestamp(value.exported_at)
    || typeof value.encrypted !== 'boolean'
    || typeof value.includes_secrets !== 'boolean'
    || (value.includes_credentials !== undefined && typeof value.includes_credentials !== 'boolean')
    || !isRecord(value.streams)
  ) {
    return null;
  }
  const streams: Record<string, LogicalBackupStreamSummary> = {};
  for (const [name, entry] of Object.entries(value.streams)) {
    const parsed = parseStreamSummary(entry);
    if (!parsed) return null;
    streams[name] = parsed;
  }
  return {
    format_version: value.format_version,
    server_id: value.server_id,
    server_version: value.server_version,
    exported_at: value.exported_at,
    encrypted: value.encrypted,
    includes_secrets: value.includes_secrets,
    ...(value.includes_credentials !== undefined ? { includes_credentials: value.includes_credentials } : {}),
    streams,
  };
}

function parseCategoryReport(value: unknown): LogicalBackupCategoryReport | null {
  if (!isRecord(value)) return null;
  if (
    !isNonNegativeInt(value.imported)
    || !isNonNegativeInt(value.updated)
    || !isNonNegativeInt(value.skipped)
    || !isNonNegativeInt(value.dry_run)
  ) {
    return null;
  }
  return {
    imported: value.imported,
    updated: value.updated,
    skipped: value.skipped,
    dry_run: value.dry_run,
  };
}

export function parseLogicalBackupImportReport(value: unknown): LogicalBackupImportReport | null {
  if (!isRecord(value)) return null;
  const manifest = parseLogicalBackupManifest(value.manifest);
  const users = parseCategoryReport(value.users);
  const watchStates = parseCategoryReport(value.watch_states);
  const metadataOverrides = parseCategoryReport(value.metadata_overrides);
  const collections = parseCategoryReport(value.collections);
  const settings = parseCategoryReport(value.settings);
  if (
    !manifest
    || typeof value.dry_run !== 'boolean'
    || typeof value.strategy !== 'string'
    || !(validStrategies as readonly string[]).includes(value.strategy)
    || !users
    || !watchStates
    || !metadataOverrides
    || !collections
    || !settings
  ) {
    return null;
  }
  return {
    manifest,
    dry_run: value.dry_run,
    strategy: value.strategy as LogicalBackupConflictStrategy,
    users,
    watch_states: watchStates,
    metadata_overrides: metadataOverrides,
    collections,
    settings,
  };
}

function buildBinaryHeaders(passphrase?: string): Record<string, string> {
  const headers: Record<string, string> = {
    'Content-Type': 'application/octet-stream',
  };
  if (passphrase && passphrase.length > 0) {
    headers[LOGICAL_BACKUP_PASSPHRASE_HEADER] = passphrase;
  }
  return headers;
}

export async function exportLogicalBackup(
  req: LogicalBackupExportRequest,
  signal?: AbortSignal,
): Promise<LogicalBackupExportResult> {
  const validationError = validateLogicalExportRequest(req);
  if (validationError === 'secrets_require_encryption') {
    throw new ApiError('Exporting secrets or credentials requires an age passphrase.', {
      status: 400,
      code: 'secrets_require_encryption',
    });
  }
  if (validationError === 'passphrase_too_long') {
    throw new ApiError('The encryption passphrase must be at most 1,024 UTF-8 bytes.', {
      status: 400,
      code: 'invalid_input',
    });
  }
  if (validationError === 'invalid_passphrase') {
    throw new ApiError('The encryption passphrase contains an invalid Unicode character.', {
      status: 400,
      code: 'invalid_input',
    });
  }

  const passphrase = req.passphrase ?? '';
  const body = {
    includeSecrets: Boolean(req.includeSecrets),
    includeCredentials: Boolean(req.includeCredentials),
    passphrase,
  };

  const response = await authenticatedResponse('/logical-backups/export', {
    method: 'POST',
    body,
    headers: {
      Accept: 'application/octet-stream, application/gzip, application/json',
    },
    signal,
  });

  const blob = await response.blob();
  const fallbackName = passphrase.length > 0
    ? 'goby-logical-backup.tar.gz.age'
    : 'goby-logical-backup.tar.gz';
  const filename = parseContentDispositionFilename(
    response.headers.get('Content-Disposition'),
    fallbackName,
  );
  const formatVersion = response.headers.get(LOGICAL_BACKUP_VERSION_HEADER) || LOGICAL_BACKUP_FORMAT_VERSION;
  return { blob, filename, formatVersion };
}

export async function inspectLogicalBackup(
  file: Blob | ArrayBuffer,
  passphrase?: string,
  signal?: AbortSignal,
): Promise<LogicalBackupManifest> {
  if (payloadByteLength(file) < 1) {
    throw new ApiError('Select a nonempty logical backup bundle file.', {
      status: 400,
      code: 'invalid_input',
    });
  }
  const result = await authenticatedRequest<unknown>('/logical-backups/inspect', {
    method: 'POST',
    rawBody: file,
    headers: buildBinaryHeaders(passphrase),
    signal,
  });
  const manifest = parseLogicalBackupManifest(result);
  if (!manifest) throw invalidResponse();
  return manifest;
}

export async function importLogicalBackup(
  file: Blob | ArrayBuffer,
  opts: LogicalBackupImportOptions,
  signal?: AbortSignal,
): Promise<LogicalBackupImportReport> {
  if (payloadByteLength(file) < 1) {
    throw new ApiError('Select a nonempty logical backup bundle file.', {
      status: 400,
      code: 'invalid_input',
    });
  }
  if (!(validStrategies as readonly string[]).includes(opts.strategy)) {
    throw new ApiError('Choose a valid conflict strategy.', {
      status: 400,
      code: 'invalid_input',
    });
  }

  const query = new URLSearchParams({
    dryRun: String(Boolean(opts.dryRun)),
    strategy: opts.strategy,
  });

  const result = await authenticatedRequest<unknown>(`/logical-backups/import?${query}`, {
    method: 'POST',
    rawBody: file,
    headers: buildBinaryHeaders(opts.passphrase),
    signal,
  });
  const report = parseLogicalBackupImportReport(result);
  if (!report) throw invalidResponse();
  return report;
}
