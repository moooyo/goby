export interface RootRelocationRegisteredRoot {
  Id: string;
  LibraryId: string;
  Path: string;
  AllowedPath: string;
  RelativePath: string;
  Revision: string;
}

export interface RootRelocationPreview {
  RootId: string;
  LibraryId: string;
  Revision: string;
  LibraryRevision: string;
  CurrentPath: string;
  NewPath: string;
  NewAllowedPath: string;
  NewRelativePath: string;
  ItemCount: number;
  ImageCount: number;
  SubtitleCount: number;
  DetachedSubtitleCount: number;
  DetachedMetadataEnabled: boolean;
  OverlappingLibraries: string[];
  Busy: boolean;
}

export interface RootRelocationInput {
  Revision: string;
  NewPath: string;
  Scan?: boolean;
}

export interface RootRelocationResult {
  Root: RootRelocationRegisteredRoot;
  LibraryRevision: string;
  PreviousPath: string;
  RemappedItems: number;
  PreservedItems: number;
  DetachedMetadataEnabled: boolean;
}

export interface RootRelocationScanError {
  Code: string;
  Message: string;
}

const maximumRevision = '9223372036854775807';
const rootFields = ['Id', 'LibraryId', 'Path', 'AllowedPath', 'RelativePath', 'Revision'];
const previewFields = [
  'RootId', 'LibraryId', 'Revision', 'LibraryRevision',
  'CurrentPath', 'NewPath', 'NewAllowedPath', 'NewRelativePath',
  'ItemCount', 'ImageCount', 'SubtitleCount', 'DetachedSubtitleCount',
  'DetachedMetadataEnabled', 'OverlappingLibraries', 'Busy',
];
const resultFields = [
  'Root', 'LibraryRevision', 'PreviousPath', 'RemappedItems', 'PreservedItems', 'DetachedMetadataEnabled',
];

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

function hasAllowedFields(value: Record<string, unknown>, allowed: string[]): boolean {
  return Object.keys(value).every((key) => allowed.includes(key));
}

function isBoundedText(value: unknown, maximum: number): value is string {
  return typeof value === 'string' && value.length > 0 && value.length <= maximum
    && !/[\uD800-\uDBFF](?![\uDC00-\uDFFF])|(^|[^\uD800-\uDBFF])[\uDC00-\uDFFF]/.test(value)
    && new TextEncoder().encode(value).length <= maximum;
}

function isIdentifier(value: unknown): value is string {
  return isBoundedText(value, 256) && value.trim() === value && !/[\u0000-\u001f\u007f-\u009f]/u.test(value);
}

export function isValidRelocationRevision(value: unknown): value is string {
  return typeof value === 'string' && /^[1-9][0-9]*$/.test(value) && value.length <= maximumRevision.length
    && (value.length < maximumRevision.length || value <= maximumRevision);
}

export function isValidRelocationPath(value: unknown, absolute: boolean): value is string {
  if (!isBoundedText(value, 4096) || value.includes('\0') || value.startsWith('/') !== absolute) return false;
  if (value === (absolute ? '/' : '.')) return true;
  return (absolute ? value.slice(1) : value).split('/').every((part) => part !== '' && part !== '.' && part !== '..');
}

function isNonNegativeInt(value: unknown): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value >= 0;
}

function isRegisteredRoot(value: unknown): value is RootRelocationRegisteredRoot {
  if (!isRecord(value) || !hasAllowedFields(value, rootFields) || !isIdentifier(value.Id)
    || !isIdentifier(value.LibraryId) || !isValidRelocationRevision(value.Revision)
    || !isValidRelocationPath(value.Path, true) || !isValidRelocationPath(value.AllowedPath, true)
    || !isValidRelocationPath(value.RelativePath, false)) return false;
  return value.Path === (value.RelativePath === '.'
    ? value.AllowedPath
    : `${value.AllowedPath === '/' ? '' : value.AllowedPath}/${value.RelativePath}`);
}

export function normalizeRelocationPathInput(raw: string): string {
  const trimmed = raw.trim();
  if (!trimmed) return '';
  if (trimmed === '/') return '/';
  return trimmed.replace(/\/+$/, '');
}

export function validateRelocationPathDraft(raw: string, currentPath: string): string | null {
  const normalized = normalizeRelocationPathInput(raw);
  if (!normalized) return 'Enter the new absolute Linux directory path.';
  if (!normalized.startsWith('/')) return 'Use an absolute Linux path beginning with /.';
  if (normalized.includes('\0') || normalized.split('/').some((part) => part === '..')) {
    return 'Directory paths must not contain parent-directory traversal.';
  }
  if (normalized === normalizeRelocationPathInput(currentPath)) {
    return 'Choose a path different from the current registered directory.';
  }
  return null;
}

export function parseRootRelocationPreview(
  payload: unknown,
  libraryId: string,
  rootId: string,
): RootRelocationPreview | null {
  if (!isRecord(payload) || !hasAllowedFields(payload, ['Preview']) || !isRecord(payload.Preview)) return null;
  const value = payload.Preview;
  if (!hasAllowedFields(value, previewFields)
    || value.RootId !== rootId
    || value.LibraryId !== libraryId
    || !isValidRelocationRevision(value.Revision)
    || !isValidRelocationRevision(value.LibraryRevision)
    || !isValidRelocationPath(value.CurrentPath, true)
    || !isValidRelocationPath(value.NewPath, true)
    || !isValidRelocationPath(value.NewAllowedPath, true)
    || !isValidRelocationPath(value.NewRelativePath, false)
    || !isNonNegativeInt(value.ItemCount)
    || !isNonNegativeInt(value.ImageCount)
    || !isNonNegativeInt(value.SubtitleCount)
    || !isNonNegativeInt(value.DetachedSubtitleCount)
    || typeof value.DetachedMetadataEnabled !== 'boolean'
    || typeof value.Busy !== 'boolean'
    || !Array.isArray(value.OverlappingLibraries)
    || !value.OverlappingLibraries.every((name: unknown) => typeof name === 'string' && name.length > 0)) {
    return null;
  }
  const expectedNewPath = value.NewRelativePath === '.'
    ? value.NewAllowedPath
    : `${value.NewAllowedPath === '/' ? '' : value.NewAllowedPath}/${value.NewRelativePath}`;
  if (value.NewPath !== expectedNewPath) return null;
  return value as unknown as RootRelocationPreview;
}

export function parseRootRelocationResponse(
  payload: unknown,
  libraryId: string,
  rootId: string,
  previousRevision: string,
): { Relocation: RootRelocationResult; ScanError?: RootRelocationScanError; HasJob: boolean } | null {
  if (!isRecord(payload) || !hasAllowedFields(payload, ['Relocation', 'Job', 'ScanError']) || !isRecord(payload.Relocation)) {
    return null;
  }
  const reloc = payload.Relocation;
  if (!hasAllowedFields(reloc, resultFields)
    || !isRegisteredRoot(reloc.Root)
    || reloc.Root.Id !== rootId
    || reloc.Root.LibraryId !== libraryId
    || !isValidRelocationRevision(reloc.LibraryRevision)
    || !isValidRelocationPath(reloc.PreviousPath, true)
    || !isNonNegativeInt(reloc.RemappedItems)
    || !isNonNegativeInt(reloc.PreservedItems)
    || typeof reloc.DetachedMetadataEnabled !== 'boolean') {
    return null;
  }
  if (isValidRelocationRevision(previousRevision)
    && reloc.Root.Revision !== (BigInt(previousRevision) + 1n).toString()) {
    return null;
  }
  let scanError: RootRelocationScanError | undefined;
  if (payload.ScanError !== undefined) {
    if (!isRecord(payload.ScanError) || !hasAllowedFields(payload.ScanError, ['Code', 'Message'])
      || typeof payload.ScanError.Code !== 'string' || typeof payload.ScanError.Message !== 'string') {
      return null;
    }
    scanError = { Code: payload.ScanError.Code, Message: payload.ScanError.Message };
  }
  return {
    Relocation: reloc as unknown as RootRelocationResult,
    ScanError: scanError,
    HasJob: payload.Job !== undefined,
  };
}
