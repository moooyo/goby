import { ApiError, authenticatedRequest } from './api.ts';
import { hasOnlyFields, isNonNegativeInt, isRecord, isTimestamp } from './validation.ts';

export type NodeRole = 'all' | 'control' | 'dataplane';

export interface RuntimeNodeStatus {
  Role: NodeRole;
  ControlPlane: boolean;
  DataPlane: boolean;
  SharedMediaTicketSecretConfigured: boolean;
  RemoteWorkersEnabled: boolean;
}

export interface RuntimeCQRSStatus {
  Enabled: boolean;
  Ready: boolean;
  DocCount: number;
  TrigramCount: number;
  TrackedUsers: number;
  CatalogEpoch: number;
  Hits: number;
  Fallbacks: number;
  UserSeeds: number;
  NotifyReceived: number;
  NotifyPublished: number;
  NotifyErrors: number;
  Rebuilds: number;
}

export interface RuntimePipeFMP4Status {
  Enabled: boolean;
  SessionsStarted: number;
  SessionsActive: number;
  InitServed: number;
  SegmentsServed: number;
  Fallbacks: number;
  BytesServed: number;
}

export interface RuntimeRemoteTranscodeStatus {
  Enabled: boolean;
  Dispatched: number;
  Active: number;
  ArtifactsServed: number;
  Fallbacks: number;
  Errors: number;
}

export interface RuntimeObservabilitySummary {
  Node: RuntimeNodeStatus;
  CQRS: RuntimeCQRSStatus;
  PipeFMP4: RuntimePipeFMP4Status;
  RemoteTranscode: RuntimeRemoteTranscodeStatus;
}

export interface RemoteWorkerInfo {
  WorkerId: string;
  BaseUrl: string;
  Backends: string[];
  Encoders: string[];
  Decoders: string[];
  MaxEncodeSlots: number;
  MaxAnalysisSlots: number;
  ActiveEncode: number;
  ActiveAnalysis: number;
  ReservedEncode: number;
  ReservedAnalysis: number;
  LoadAverage: number;
  Healthy: boolean;
  FFmpegSha256?: string;
  RegisteredAt: string;
  LastHeartbeatAt: string;
}

export interface RemoteWorkersResponse {
  Enabled: boolean;
  Workers: RemoteWorkerInfo[];
}

const VALID_NODE_ROLES: readonly NodeRole[] = ['all', 'control', 'dataplane'];

const SUMMARY_FIELDS = ['Node', 'CQRS', 'PipeFMP4', 'RemoteTranscode'] as const;
const NODE_FIELDS = [
  'Role',
  'ControlPlane',
  'DataPlane',
  'SharedMediaTicketSecretConfigured',
  'RemoteWorkersEnabled',
] as const;
const CQRS_FIELDS = [
  'Enabled',
  'Ready',
  'DocCount',
  'TrigramCount',
  'TrackedUsers',
  'CatalogEpoch',
  'Hits',
  'Fallbacks',
  'UserSeeds',
  'NotifyReceived',
  'NotifyPublished',
  'NotifyErrors',
  'Rebuilds',
] as const;
const PIPE_FMP4_FIELDS = [
  'Enabled',
  'SessionsStarted',
  'SessionsActive',
  'InitServed',
  'SegmentsServed',
  'Fallbacks',
  'BytesServed',
] as const;
const REMOTE_TRANSCODE_FIELDS = [
  'Enabled',
  'Dispatched',
  'Active',
  'ArtifactsServed',
  'Fallbacks',
  'Errors',
] as const;
const WORKERS_RESPONSE_FIELDS = ['Enabled', 'Workers'] as const;
const WORKER_INFO_FIELDS = [
  'WorkerId',
  'BaseUrl',
  'Backends',
  'Encoders',
  'Decoders',
  'MaxEncodeSlots',
  'MaxAnalysisSlots',
  'ActiveEncode',
  'ActiveAnalysis',
  'ReservedEncode',
  'ReservedAnalysis',
  'LoadAverage',
  'Healthy',
  'FFmpegSha256',
  'RegisteredAt',
  'LastHeartbeatAt',
] as const;

const WORKER_ID_PATTERN = /^[A-Za-z0-9._:-]{1,128}$/;

function invalidResponse(): ApiError {
  return new ApiError('The server returned an invalid response. Please try again.', {
    status: 200,
    code: 'invalid_response',
  });
}

function isStringArray(value: unknown): value is string[] {
  return Array.isArray(value) && value.every((entry) => typeof entry === 'string');
}

function parseNodeStatus(value: unknown): RuntimeNodeStatus | null {
  if (!isRecord(value) || !hasOnlyFields(value, NODE_FIELDS)) return null;
  if (
    typeof value.Role !== 'string'
    || !(VALID_NODE_ROLES as readonly string[]).includes(value.Role)
    || typeof value.ControlPlane !== 'boolean'
    || typeof value.DataPlane !== 'boolean'
    || typeof value.SharedMediaTicketSecretConfigured !== 'boolean'
    || typeof value.RemoteWorkersEnabled !== 'boolean'
  ) {
    return null;
  }
  return {
    Role: value.Role as NodeRole,
    ControlPlane: value.ControlPlane,
    DataPlane: value.DataPlane,
    SharedMediaTicketSecretConfigured: value.SharedMediaTicketSecretConfigured,
    RemoteWorkersEnabled: value.RemoteWorkersEnabled,
  };
}

function parseCQRSStatus(value: unknown): RuntimeCQRSStatus | null {
  if (!isRecord(value) || !hasOnlyFields(value, CQRS_FIELDS)) return null;
  if (
    typeof value.Enabled !== 'boolean'
    || typeof value.Ready !== 'boolean'
    || !isNonNegativeInt(value.DocCount)
    || !isNonNegativeInt(value.TrigramCount)
    || !isNonNegativeInt(value.TrackedUsers)
    || !isNonNegativeInt(value.CatalogEpoch)
    || !isNonNegativeInt(value.Hits)
    || !isNonNegativeInt(value.Fallbacks)
    || !isNonNegativeInt(value.UserSeeds)
    || !isNonNegativeInt(value.NotifyReceived)
    || !isNonNegativeInt(value.NotifyPublished)
    || !isNonNegativeInt(value.NotifyErrors)
    || !isNonNegativeInt(value.Rebuilds)
  ) {
    return null;
  }
  return {
    Enabled: value.Enabled,
    Ready: value.Ready,
    DocCount: value.DocCount,
    TrigramCount: value.TrigramCount,
    TrackedUsers: value.TrackedUsers,
    CatalogEpoch: value.CatalogEpoch,
    Hits: value.Hits,
    Fallbacks: value.Fallbacks,
    UserSeeds: value.UserSeeds,
    NotifyReceived: value.NotifyReceived,
    NotifyPublished: value.NotifyPublished,
    NotifyErrors: value.NotifyErrors,
    Rebuilds: value.Rebuilds,
  };
}

function parsePipeFMP4Status(value: unknown): RuntimePipeFMP4Status | null {
  if (!isRecord(value) || !hasOnlyFields(value, PIPE_FMP4_FIELDS)) return null;
  if (
    typeof value.Enabled !== 'boolean'
    || !isNonNegativeInt(value.SessionsStarted)
    || !isNonNegativeInt(value.SessionsActive)
    || !isNonNegativeInt(value.InitServed)
    || !isNonNegativeInt(value.SegmentsServed)
    || !isNonNegativeInt(value.Fallbacks)
    || !isNonNegativeInt(value.BytesServed)
  ) {
    return null;
  }
  return {
    Enabled: value.Enabled,
    SessionsStarted: value.SessionsStarted,
    SessionsActive: value.SessionsActive,
    InitServed: value.InitServed,
    SegmentsServed: value.SegmentsServed,
    Fallbacks: value.Fallbacks,
    BytesServed: value.BytesServed,
  };
}

function parseRemoteTranscodeStatus(value: unknown): RuntimeRemoteTranscodeStatus | null {
  if (!isRecord(value) || !hasOnlyFields(value, REMOTE_TRANSCODE_FIELDS)) return null;
  if (
    typeof value.Enabled !== 'boolean'
    || !isNonNegativeInt(value.Dispatched)
    || !isNonNegativeInt(value.Active)
    || !isNonNegativeInt(value.ArtifactsServed)
    || !isNonNegativeInt(value.Fallbacks)
    || !isNonNegativeInt(value.Errors)
  ) {
    return null;
  }
  return {
    Enabled: value.Enabled,
    Dispatched: value.Dispatched,
    Active: value.Active,
    ArtifactsServed: value.ArtifactsServed,
    Fallbacks: value.Fallbacks,
    Errors: value.Errors,
  };
}

export function parseRuntimeObservabilitySummary(value: unknown): RuntimeObservabilitySummary | null {
  if (!isRecord(value) || !hasOnlyFields(value, SUMMARY_FIELDS)) return null;
  const node = parseNodeStatus(value.Node);
  const cqrs = parseCQRSStatus(value.CQRS);
  const pipeFMP4 = parsePipeFMP4Status(value.PipeFMP4);
  const remoteTranscode = parseRemoteTranscodeStatus(value.RemoteTranscode);
  if (!node || !cqrs || !pipeFMP4 || !remoteTranscode) return null;
  return {
    Node: node,
    CQRS: cqrs,
    PipeFMP4: pipeFMP4,
    RemoteTranscode: remoteTranscode,
  };
}

export function parseRemoteWorkerInfo(value: unknown): RemoteWorkerInfo | null {
  if (!isRecord(value) || !hasOnlyFields(value, WORKER_INFO_FIELDS)) return null;
  if (
    typeof value.WorkerId !== 'string'
    || value.WorkerId.trim().length === 0
    || typeof value.BaseUrl !== 'string'
    || !isStringArray(value.Backends)
    || !isStringArray(value.Encoders)
    || !isStringArray(value.Decoders)
    || !isNonNegativeInt(value.MaxEncodeSlots)
    || !isNonNegativeInt(value.MaxAnalysisSlots)
    || !isNonNegativeInt(value.ActiveEncode)
    || !isNonNegativeInt(value.ActiveAnalysis)
    || !isNonNegativeInt(value.ReservedEncode)
    || !isNonNegativeInt(value.ReservedAnalysis)
    || typeof value.LoadAverage !== 'number'
    || !Number.isFinite(value.LoadAverage)
    || value.LoadAverage < 0
    || typeof value.Healthy !== 'boolean'
    || (value.FFmpegSha256 !== undefined && typeof value.FFmpegSha256 !== 'string')
    || !isTimestamp(value.RegisteredAt)
    || !isTimestamp(value.LastHeartbeatAt)
  ) {
    return null;
  }
  return {
    WorkerId: value.WorkerId,
    BaseUrl: value.BaseUrl,
    Backends: [...value.Backends],
    Encoders: [...value.Encoders],
    Decoders: [...value.Decoders],
    MaxEncodeSlots: value.MaxEncodeSlots,
    MaxAnalysisSlots: value.MaxAnalysisSlots,
    ActiveEncode: value.ActiveEncode,
    ActiveAnalysis: value.ActiveAnalysis,
    ReservedEncode: value.ReservedEncode,
    ReservedAnalysis: value.ReservedAnalysis,
    LoadAverage: value.LoadAverage,
    Healthy: value.Healthy,
    ...(value.FFmpegSha256 !== undefined ? { FFmpegSha256: value.FFmpegSha256 } : {}),
    RegisteredAt: value.RegisteredAt,
    LastHeartbeatAt: value.LastHeartbeatAt,
  };
}

export function parseRemoteWorkersResponse(value: unknown): RemoteWorkersResponse | null {
  if (!isRecord(value) || !hasOnlyFields(value, WORKERS_RESPONSE_FIELDS)) return null;
  if (typeof value.Enabled !== 'boolean' || !Array.isArray(value.Workers)) return null;
  const workers: RemoteWorkerInfo[] = [];
  const seenIds = new Set<string>();
  for (const entry of value.Workers) {
    const parsed = parseRemoteWorkerInfo(entry);
    if (!parsed || seenIds.has(parsed.WorkerId)) return null;
    seenIds.add(parsed.WorkerId);
    workers.push(parsed);
  }
  return {
    Enabled: value.Enabled,
    Workers: workers,
  };
}

export function formatHitRate(hits: number, fallbacks: number, locale = 'en-US'): string {
  if (!Number.isFinite(hits) || !Number.isFinite(fallbacks) || hits < 0 || fallbacks < 0) {
    return '—';
  }
  const total = hits + fallbacks;
  if (total === 0) return '—';
  const ratio = (hits / total) * 100;
  const rounded = Math.round(ratio * 10) / 10;
  return `${rounded.toLocaleString(locale, { maximumFractionDigits: 1 })}%`;
}

export function formatCompactBytes(bytes: number, locale = 'en-US'): string {
  if (!Number.isFinite(bytes) || bytes <= 0) return '0 B';
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB', 'PiB'] as const;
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

export async function getRuntimeObservability(signal?: AbortSignal): Promise<RuntimeObservabilitySummary> {
  const payload = await authenticatedRequest<unknown>('/observability/runtime', { signal });
  const parsed = parseRuntimeObservabilitySummary(payload);
  if (!parsed) throw invalidResponse();
  return parsed;
}

export async function listRemoteWorkers(signal?: AbortSignal): Promise<RemoteWorkersResponse> {
  const payload = await authenticatedRequest<unknown>('/workers', { signal });
  const parsed = parseRemoteWorkersResponse(payload);
  if (!parsed) throw invalidResponse();
  return parsed;
}

export async function evictRemoteWorker(workerId: string, signal?: AbortSignal): Promise<void> {
  if (!WORKER_ID_PATTERN.test(workerId)) {
    throw new ApiError('Supply a valid worker identifier.', {
      status: 400,
      code: 'invalid_worker_id',
    });
  }
  await authenticatedRequest<void>(`/workers/${encodeURIComponent(workerId)}`, {
    method: 'DELETE',
    signal,
  });
}
