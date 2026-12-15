// Clean-room Goby Admin API v1 client.
// Strictly targets /admin/v1/*, /api/v1/auth/*, /api/v1/search, /api/v1/items/*, and /healthz.
// Bearer credentials stay in volatile process/React memory only and are never
// written to browser storage.

import {
  ApiError,
  HttpClient,
  buildPathWithQuery,
  nonNegativeInt,
  positiveInt,
  trimNonEmpty,
  type FetchFn,
} from '../../../shared/httpClient.ts';
import type {
  ActivePlaybackResponse,
  AdminV1Operations,
  CanonicalMetadata,
  CreateLibraryInput,
  CreateUserRequest,
  EditionState,
  EditionUpdate,
  HealthResponse,
  InitializeSetupRequest,
  InitializeSetupResponse,
  JobsResponse,
  JobSummary,
  LibrariesResponse,
  LibrarySummary,
  MediaDiagnosticsReport,
  MergeItemsRequest,
  MergeItemsResult,
  MetadataDocument,
  MetadataProvidersResponse,
  MetadataSearchResponse,
  PlaybackDiagnosticsResponse,
  ReimportSidecarsResponse,
  ReprobeAssetResponse,
  ReprobeLibraryRequest,
  ReprobeLibraryResponse,
  RescrapeItemResponse,
  ScanLibraryRequest,
  ScanLibraryResponse,
  ScrapeMetadataRequest,
  SetupStatusResponse,
  SplitVersionRequest,
  SplitVersionResult,
  UnlockMetadataFieldsRequest,
  UpdateLibraryInput,
  UpdateMetadataRequest,
  UpdatePolicyRequest,
  User,
  UserSessionsResponse,
  UserSessionSummary,
  UsersResponse,
  WebhookIngestRequest,
  WebhookIngestResponse,
} from '../../../shared/generated/adminV1Types.ts';

export { ApiError };
export type { FetchFn };

export type {
  ActivePlaybackResponse,
  ActiveStream,
  AdminV1OperationId,
  AdminV1Operations,
  AdminV1RouteKey,
  AdminV1Routes,
  BufferingPolicy,
  CanonicalMetadata,
  CodecCap,
  CreateLibraryInput,
  CreateUserRequest,
  EditionState,
  EditionUpdate,
  ErrorEnvelope,
  FilterCap,
  HardwareMatrix,
  HealthResponse,
  InitializeSetupRequest,
  InitializeSetupResponse,
  JobsResponse,
  JobSummary,
  LibrariesResponse,
  LibrarySummary,
  MediaDiagnosticEntry,
  MediaDiagnosticsReport,
  MediaDiagnosticsSummary,
  MediaDuplicateGroup,
  MediaDuplicateItem,
  MergeItemsRequest,
  MergeItemsResult,
  MetadataCandidate,
  MetadataDocument,
  MetadataEntityRef,
  MetadataOrdering,
  MetadataProvidersResponse,
  MetadataSearchResponse,
  PlaybackDecisionSummary,
  PlaybackDecisionTrace,
  PlaybackDiagnosticsResponse,
  ReimportSidecarsResponse,
  ReprobeAssetResponse,
  ReprobeLibraryRequest,
  ReprobeLibraryResponse,
  RescrapeItemResponse,
  ResetPasswordRequest,
  RotateKeysRequest,
  RotateKeysResponse,
  ScanLibraryRequest,
  ScanLibraryResponse,
  ScrapeMetadataRequest,
  SetupStatusResponse,
  SplitVersionRequest,
  SplitVersionResult,
  UnlockMetadataFieldsRequest,
  UpdateLibraryInput,
  UpdateMetadataRequest,
  UpdatePolicyRequest,
  UserSessionsResponse,
  UserSessionSummary,
  UsersResponse,
  WebhookFileRef,
  WebhookFolderRef,
  WebhookIngestRequest,
  WebhookIngestResponse,
  WebhookPathRef,
  WorkerRecord,
  WorkersResponse,
} from '../../../shared/generated/adminV1Types.ts';

export type AdminUser = User;
export type UserRole = AdminUser['role'];
export type UserStatusFilter = NonNullable<
  AdminV1Operations['listUsers']['queryParams']['status']
>;
export type ListUsersOptions = AdminV1Operations['listUsers']['queryParams'];
export type UpdateUserPolicyRequest = UpdatePolicyRequest;
export type UserSession = UserSessionSummary;
export type LibraryKind = LibrarySummary['kind'];
export type OrderingScheme = NonNullable<LibrarySummary['default_ordering_scheme']>;
export type CreateLibraryRequest = CreateLibraryInput;
export type UpdateLibraryRequest = UpdateLibraryInput;
export type BackgroundJob = JobSummary;
export type JobState = JobSummary['state'];
export type MergeItemsResponse = MergeItemsResult;
export type SplitVersionResponse = SplitVersionResult;
export type CanonicalKind = Exclude<CanonicalMetadata['kind'], ''>;
export type MetadataFormat = NonNullable<
  AdminV1Operations['importItemMetadata']['queryParams']['format']
>;
export type ArtworkSlot = AdminV1Operations['uploadItemArtwork']['pathParams']['slot'];
export type MediaDiagnosticsCategory = MediaDiagnosticsReport['category'];
export type ReprobeLibraryScope = NonNullable<ReprobeLibraryRequest['scope']>;

export interface GetMediaDiagnosticsOptions {
  libraryId?: number;
  category?: MediaDiagnosticsCategory;
  kind?: string;
  q?: string;
  limit?: number;
  offset?: number;
}

export interface ListJobsOptions {
  limit?: number;
  state?: JobState;
  kind?: string;
}

export interface MetadataExportDownload {
  blob: Blob;
  filename: string;
  contentType: string;
}

export interface LoginResponse {
  access_token: string;
  token_type: string;
  session_id: number;
  user: AdminUser;
}

export interface CatalogSearchItem {
  id: number;
  library_id: number;
  kind: CanonicalKind;
  title: string;
  sort_title?: string;
  original_title?: string;
  release_year?: number;
}

export interface CatalogSearchResponse {
  items: CatalogSearchItem[];
  total: number;
}

export interface CatalogMediaStream {
  asset_id: number;
  stream_index: number;
  kind: string;
  codec: string;
  profile?: string;
  bit_depth?: number;
  chroma?: string;
  width?: number;
  height?: number;
  color_space?: string;
  color_transfer?: string;
  dv_profile?: number;
  channels?: number;
  channel_layout?: string;
  language?: string;
  title?: string;
  is_default?: boolean;
  is_forced?: boolean;
  is_external?: boolean;
}

export interface CatalogMediaAsset {
  id: number;
  version_id: number;
  part_index: number;
  library_id: number;
  rel_path: string;
  file_size: number;
  container?: string;
  duration_ms: number;
  bitrate_bps: number;
  status: string;
  probe_source: string;
  streams?: CatalogMediaStream[];
}

export interface CatalogMediaVersion extends EditionState {
  id: number;
  item_id: number;
  label: string;
  is_default: boolean;
  assets?: CatalogMediaAsset[];
}

export interface CatalogItemDetail {
  id: number;
  library_id: number;
  kind: CanonicalKind;
  title: string;
  sort_title?: string;
  original_title?: string;
  release_year?: number;
  premiere_date?: string;
  parental_rating?: number;
  community_rating?: number;
  duration_ms?: number;
  poster_blob_key?: string;
  backdrop_blob_key?: string;
  poster_url?: string;
  backdrop_url?: string;
  artwork_urls?: Record<string, string>;
  overview?: string;
  tagline?: string;
  versions?: CatalogMediaVersion[];
}

export const LOCKABLE_METADATA_FIELDS = [
  'title',
  'sort_title',
  'original_title',
  'overview',
  'tagline',
  'release_year',
  'premiere_date',
  'parental_rating',
  'community_rating',
  'genres',
  'tags',
  'studios',
  'external_ids',
  'ratings',
  'entities',
  'orderings',
  'artwork',
] as const;

export interface OpenMetricSample {
  name: string;
  labels: Record<string, string>;
  value: number;
}

export class AdminApiError extends ApiError {
  constructor(status: number, code: string, message: string) {
    super(status, code, message, 'AdminApiError');
  }
}

export class AdminClient {
  private readonly http: HttpClient;

  constructor(baseUrl = '', fetchImpl?: FetchFn) {
    this.http = new HttpClient({
      baseUrl,
      fetchImpl,
      createError: (status, code, message) => new AdminApiError(status, code, message),
    });
  }

  hasSession(): boolean {
    return this.http.hasToken();
  }

  setSession(credential: string | null): void {
    this.http.setToken(credential);
  }

  clearSession(): void {
    this.http.setToken(null);
  }

  getEventsUrl(locationOrigin?: string): string | null {
    return this.http.buildEventsUrl(locationOrigin);
  }

  async login(
    username: string,
    password: string,
    opts: { clientName?: string; deviceId?: string } = {},
  ): Promise<LoginResponse> {
    const payload = {
      username: username.trim(),
      password,
      client_name: opts.clientName ?? 'goby-admin-web',
      device_id: opts.deviceId ?? 'admin-browser',
    };
    const res = await this.http.requestJson<LoginResponse>('POST', '/api/v1/auth/login', payload, {
      anonymous: true,
    });
    this.http.setToken(res.access_token);
    return res;
  }

  async logout(): Promise<void> {
    try {
      if (this.http.hasToken()) {
        await this.http.requestVoid('POST', '/api/v1/auth/logout');
      }
    } finally {
      this.http.setToken(null);
    }
  }

  async getSetupStatus(): Promise<SetupStatusResponse> {
    return this.http.requestJson<SetupStatusResponse>('GET', '/admin/v1/setup/status', undefined, {
      anonymous: true,
    });
  }

  async initializeSetup(req: InitializeSetupRequest): Promise<InitializeSetupResponse> {
    const payload: InitializeSetupRequest = {
      username: req.username.trim(),
      password: req.password,
    };
    const libName = trimNonEmpty(req.library_name);
    const libPath = trimNonEmpty(req.library_path);
    if (libName) {
      payload.library_name = libName;
    }
    if (req.library_kind && (libName || libPath)) {
      payload.library_kind = req.library_kind;
    }
    if (libPath) {
      payload.library_path = libPath;
    }
    const res = await this.http.requestJson<InitializeSetupResponse>(
      'POST',
      '/admin/v1/setup/initialize',
      payload,
      { anonymous: true },
    );
    this.http.setToken(res.access_token);
    return res;
  }

  async getHealth(): Promise<HealthResponse> {
    return this.http.requestJson<HealthResponse>('GET', '/healthz', undefined, {
      anonymous: true,
    });
  }

  async listUsers(options?: ListUsersOptions): Promise<UsersResponse> {
    const path = buildPathWithQuery('/admin/v1/users', {
      q: trimNonEmpty(options?.q),
      role: options?.role,
      status: options?.status,
      limit: positiveInt(options?.limit),
      cursor: trimNonEmpty(options?.cursor),
    });
    return this.http.requestJson<UsersResponse>('GET', path);
  }

  async createUser(req: CreateUserRequest): Promise<AdminUser> {
    return this.http.requestJson<AdminUser>('POST', '/admin/v1/users', req);
  }

  async updateUserPolicy(userId: number, req: UpdateUserPolicyRequest): Promise<AdminUser> {
    return this.http.requestJson<AdminUser>(
      'PATCH',
      `/admin/v1/users/${encodeId(userId)}/policy`,
      req,
    );
  }

  async disableUser(userId: number): Promise<void> {
    await this.http.requestVoid('POST', `/admin/v1/users/${encodeId(userId)}/disable`);
  }

  async enableUser(userId: number): Promise<AdminV1Operations['enableUser']['responses'][204]> {
    await this.http.requestVoid('POST', `/admin/v1/users/${encodeId(userId)}/enable`);
  }

  async resetUserPassword(userId: number, password: string): Promise<void> {
    await this.http.requestVoid('POST', `/admin/v1/users/${encodeId(userId)}/password`, {
      password,
    });
  }

  async listUserSessions(userId: number): Promise<UserSessionsResponse> {
    return this.http.requestJson<UserSessionsResponse>(
      'GET',
      `/admin/v1/users/${encodeId(userId)}/sessions`,
    );
  }

  async revokeSession(sessionId: number): Promise<void> {
    await this.http.requestVoid('DELETE', `/admin/v1/sessions/${encodeId(sessionId)}`);
  }

  async listLibraries(): Promise<LibrariesResponse> {
    return this.http.requestJson<LibrariesResponse>('GET', '/admin/v1/libraries');
  }

  async createLibrary(req: CreateLibraryRequest): Promise<LibrarySummary> {
    return this.http.requestJson<LibrarySummary>('POST', '/admin/v1/libraries', {
      name: req.name.trim(),
      kind: req.kind,
      storage_uri: req.storage_uri.trim(),
    });
  }

  async updateLibrary(libraryId: number, req: UpdateLibraryRequest): Promise<LibrarySummary> {
    const payload: UpdateLibraryRequest = {};
    if (req.name !== undefined) {
      payload.name = req.name.trim();
    }
    if (req.default_ordering_scheme) {
      payload.default_ordering_scheme = req.default_ordering_scheme;
    }
    return this.http.requestJson<LibrarySummary>(
      'PATCH',
      `/admin/v1/libraries/${encodeId(libraryId)}`,
      payload,
    );
  }

  async deleteLibrary(libraryId: number): Promise<void> {
    await this.http.requestVoid('DELETE', `/admin/v1/libraries/${encodeId(libraryId)}`);
  }

  async enqueueLibraryScan(
    libraryId: number,
    req: ScanLibraryRequest = {},
  ): Promise<ScanLibraryResponse> {
    const payload: ScanLibraryRequest = {};
    if (req.force !== undefined) {
      payload.force = req.force;
    }
    const trimmedPrefix = trimNonEmpty(req.prefix);
    if (trimmedPrefix) {
      payload.prefix = trimmedPrefix;
    }
    return this.http.requestJson<ScanLibraryResponse>(
      'POST',
      `/admin/v1/libraries/${encodeId(libraryId)}/scan`,
      payload,
    );
  }

  async triggerLibraryScan(
    libraryId: number,
    req: ScanLibraryRequest = {},
  ): Promise<ScanLibraryResponse> {
    return this.enqueueLibraryScan(libraryId, req);
  }

  async listJobs(opts: number | ListJobsOptions = 50): Promise<JobsResponse> {
    const normalized: ListJobsOptions = typeof opts === 'number' ? { limit: opts } : opts;
    const path = buildPathWithQuery('/admin/v1/jobs', {
      limit: positiveInt(normalized.limit) ?? 50,
      state: normalized.state,
      kind: trimNonEmpty(normalized.kind),
    });
    return this.http.requestJson<JobsResponse>('GET', path);
  }

  async listActivePlayback(): Promise<ActivePlaybackResponse> {
    return this.http.requestJson<ActivePlaybackResponse>('GET', '/admin/v1/playback/active');
  }

  async getPlaybackDiagnostics(limit = 50): Promise<PlaybackDiagnosticsResponse> {
    const safeLimit = positiveInt(limit) ?? 50;
    return this.http.requestJson<PlaybackDiagnosticsResponse>(
      'GET',
      `/admin/v1/playback/diagnostics?limit=${safeLimit}`,
    );
  }

  async stopActiveStream(sessionId: number): Promise<void> {
    await this.http.requestVoid('POST', `/admin/v1/playback/active/${encodeId(sessionId)}/stop`);
  }

  async searchCatalog(
    query: string,
    opts: { limit?: number; kinds?: CanonicalKind[] } = {},
  ): Promise<CatalogSearchResponse> {
    const params = new URLSearchParams({ q: query.trim() });
    const limit = positiveInt(opts.limit);
    if (limit !== undefined) {
      params.set('limit', String(limit));
    }
    if (opts.kinds && opts.kinds.length > 0) {
      params.set('kinds', opts.kinds.join(','));
    }
    return this.http.requestJson<CatalogSearchResponse>('GET', `/api/v1/search?${params.toString()}`);
  }

  async getCatalogItem(itemId: number): Promise<CatalogItemDetail> {
    return this.http.requestJson<CatalogItemDetail>('GET', `/api/v1/items/${encodeId(itemId)}`);
  }

  async getItemMetadata(itemId: number): Promise<MetadataDocument> {
    return this.http.requestJson<MetadataDocument>(
      'GET',
      `/admin/v1/items/${encodeId(itemId)}/metadata`,
    );
  }

  async updateItemMetadata(
    itemId: number,
    req: UpdateMetadataRequest,
  ): Promise<MetadataDocument> {
    return this.http.requestJson<MetadataDocument>(
      'PUT',
      `/admin/v1/items/${encodeId(itemId)}/metadata`,
      req,
    );
  }

  async importItemMetadata(
    itemId: number,
    format: MetadataFormat,
    payload: string,
  ): Promise<MetadataDocument> {
    const contentType =
      format === 'emby_nfo'
        ? 'application/xml; charset=utf-8'
        : 'application/json; charset=utf-8';
    const resp = await this.http.requestRaw(
      'POST',
      `/admin/v1/items/${encodeId(itemId)}/metadata/import?format=${encodeURIComponent(format)}`,
      payload,
      {
        headers: {
          Accept: 'application/json',
          'Content-Type': contentType,
        },
      },
    );
    return (await resp.json()) as MetadataDocument;
  }

  async listMetadataProviders(): Promise<MetadataProvidersResponse> {
    return this.http.requestJson<MetadataProvidersResponse>('GET', '/admin/v1/metadata/providers');
  }

  async searchMetadataCandidates(
    query: string,
    opts: {
      kind?: CanonicalKind;
      year?: number;
      provider?: string;
      language?: string;
    } = {},
  ): Promise<MetadataSearchResponse> {
    const trimmed = trimNonEmpty(query);
    if (!trimmed) {
      throw new AdminApiError(400, 'invalid_request', 'Search query is required.');
    }
    const path = buildPathWithQuery('/admin/v1/metadata/search', {
      q: trimmed,
      kind: opts.kind,
      year: positiveInt(opts.year),
      provider: trimNonEmpty(opts.provider),
      language: trimNonEmpty(opts.language),
    });
    return this.http.requestJson<MetadataSearchResponse>('GET', path);
  }

  async scrapeItemMetadata(
    itemId: number,
    req: ScrapeMetadataRequest,
  ): Promise<MetadataDocument> {
    const provider = req.provider.trim();
    const externalId = req.external_id.trim();
    if (!provider || !externalId) {
      throw new AdminApiError(400, 'invalid_request', 'Provider and external_id are required.');
    }
    const payload: ScrapeMetadataRequest = {
      provider,
      external_id: externalId,
    };
    if (req.unlock_all !== undefined) {
      payload.unlock_all = req.unlock_all;
    }
    return this.http.requestJson<MetadataDocument>(
      'POST',
      `/admin/v1/items/${encodeId(itemId)}/metadata/scrape`,
      payload,
    );
  }

  async unlockItemMetadataFields(
    itemId: number,
    req: UnlockMetadataFieldsRequest,
  ): Promise<MetadataDocument> {
    const fields = (req.fields ?? []).map((f) => f.trim()).filter((f) => f.length > 0);
    if (!req.unlock_all && fields.length === 0) {
      throw new AdminApiError(
        400,
        'invalid_request',
        'At least one field or unlock_all=true is required.',
      );
    }
    const payload: UnlockMetadataFieldsRequest = {};
    if (fields.length > 0) {
      payload.fields = fields;
    }
    if (req.unlock_all) {
      payload.unlock_all = true;
    }
    return this.http.requestJson<MetadataDocument>(
      'POST',
      `/admin/v1/items/${encodeId(itemId)}/metadata/unlock`,
      payload,
    );
  }

  async uploadItemArtwork(
    itemId: number,
    slot: ArtworkSlot,
    file: Blob,
    contentType?: string,
  ): Promise<MetadataDocument> {
    const cleanSlot = slot.trim().toLowerCase() as ArtworkSlot;
    const resp = await this.http.requestRaw(
      'POST',
      `/admin/v1/items/${encodeId(itemId)}/artwork/${encodeURIComponent(cleanSlot)}`,
      file,
      {
        headers: {
          Accept: 'application/json',
          'Content-Type': contentType || file.type || 'application/octet-stream',
        },
      },
    );
    return (await resp.json()) as MetadataDocument;
  }

  async deleteItemArtwork(itemId: number, slot: ArtworkSlot): Promise<MetadataDocument> {
    const cleanSlot = slot.trim().toLowerCase() as ArtworkSlot;
    return this.http.requestJson<MetadataDocument>(
      'DELETE',
      `/admin/v1/items/${encodeId(itemId)}/artwork/${encodeURIComponent(cleanSlot)}`,
    );
  }

  async mergeItems(req: MergeItemsRequest): Promise<MergeItemsResponse> {
    encodeId(req.target_item_id);
    if (!Array.isArray(req.source_item_ids) || req.source_item_ids.length === 0) {
      throw new AdminApiError(
        400,
        'invalid_request',
        'At least one source item ID is required to merge.',
      );
    }
    for (const sourceId of req.source_item_ids) {
      encodeId(sourceId);
    }
    return this.http.requestJson<MergeItemsResponse>('POST', '/admin/v1/items/merge', {
      target_item_id: req.target_item_id,
      source_item_ids: req.source_item_ids,
    });
  }

  async updateEdition(itemId: number, change: EditionUpdate): Promise<EditionState> {
    return this.http.requestJson('PUT', `/admin/v1/items/${encodeId(itemId)}/edition`, change);
  }

  async splitVersion(itemId: number, req: SplitVersionRequest): Promise<SplitVersionResponse> {
    const encodedItemId = encodeId(itemId);
    encodeId(req.version_id);
    const payload: SplitVersionRequest = {
      version_id: req.version_id,
    };
    const trimmedTitle = trimNonEmpty(req.title);
    if (trimmedTitle) {
      payload.title = trimmedTitle;
    }
    return this.http.requestJson<SplitVersionResponse>(
      'POST',
      `/admin/v1/items/${encodedItemId}/split`,
      payload,
    );
  }

  async triggerWebhookIngest(
    payload: WebhookIngestRequest,
    webhookToken?: string,
  ): Promise<WebhookIngestResponse> {
    const trimmedToken = trimNonEmpty(webhookToken);
    return this.http.requestJson<WebhookIngestResponse>(
      'POST',
      '/admin/v1/webhooks/ingest',
      payload,
      {
        anonymous: Boolean(trimmedToken),
        headers: trimmedToken ? { 'X-Webhook-Token': trimmedToken } : undefined,
      },
    );
  }

  async getMediaDiagnostics(
    opts: GetMediaDiagnosticsOptions = {},
  ): Promise<MediaDiagnosticsReport> {
    const path = buildPathWithQuery('/admin/v1/diagnostics/media', {
      library_id: opts.libraryId !== undefined ? encodeId(opts.libraryId) : undefined,
      category: opts.category,
      kind: trimNonEmpty(opts.kind),
      q: trimNonEmpty(opts.q),
      limit: positiveInt(opts.limit),
      offset: nonNegativeInt(opts.offset),
    });
    return this.http.requestJson<MediaDiagnosticsReport>('GET', path);
  }

  async reprobeAsset(assetId: number): Promise<ReprobeAssetResponse> {
    return this.http.requestJson<ReprobeAssetResponse>(
      'POST',
      `/admin/v1/assets/${encodeId(assetId)}/reprobe`,
    );
  }

  async reprobeLibrary(
    libraryId: number,
    opts: ReprobeLibraryRequest = {},
  ): Promise<ReprobeLibraryResponse> {
    const payload: ReprobeLibraryRequest = {};
    if (opts.scope) {
      payload.scope = opts.scope;
    }
    const limit = positiveInt(opts.limit);
    if (limit !== undefined) {
      payload.limit = limit;
    }
    return this.http.requestJson<ReprobeLibraryResponse>(
      'POST',
      `/admin/v1/libraries/${encodeId(libraryId)}/reprobe`,
      payload,
    );
  }

  async rescrapeItem(itemId: number): Promise<RescrapeItemResponse> {
    return this.http.requestJson<RescrapeItemResponse>(
      'POST',
      `/admin/v1/items/${encodeId(itemId)}/rescrape`,
    );
  }

  async reimportItemSidecars(itemId: number): Promise<ReimportSidecarsResponse> {
    return this.http.requestJson<ReimportSidecarsResponse>(
      'POST',
      `/admin/v1/items/${encodeId(itemId)}/reimport-sidecars`,
    );
  }

  async getMetrics(): Promise<string> {
    return this.http.requestText('GET', '/admin/v1/metrics', {
      headers: { Accept: 'application/openmetrics-text; version=1.0.0, text/plain' },
    });
  }
}

function encodeId(id: number): string {
  if (!Number.isSafeInteger(id) || id <= 0) {
    throw new AdminApiError(
      400,
      'invalid_request',
      `Expected a positive integer ID, got ${String(id)}`,
    );
  }
  return String(id);
}

export function formatDurationMs(ms: number): string {
  if (!Number.isFinite(ms) || ms <= 0) {
    return '00:00';
  }
  const totalSeconds = Math.floor(ms / 1000);
  const hours = Math.floor(totalSeconds / 3600);
  const minutes = Math.floor((totalSeconds % 3600) / 60);
  const seconds = totalSeconds % 60;
  const mm = String(minutes).padStart(2, '0');
  const ss = String(seconds).padStart(2, '0');
  if (hours > 0) {
    return `${String(hours).padStart(2, '0')}:${mm}:${ss}`;
  }
  return `${mm}:${ss}`;
}

export function formatBitrate(bps: number): string {
  if (!Number.isFinite(bps) || bps <= 0) {
    return 'Unlimited';
  }
  if (bps >= 1_000_000) {
    return `${(bps / 1_000_000).toFixed(bps % 1_000_000 === 0 ? 0 : 1)} Mbps`;
  }
  if (bps >= 1_000) {
    return `${Math.round(bps / 1_000)} Kbps`;
  }
  return `${bps} bps`;
}

export function formatBytes(bytes: number): string {
  if (!Number.isFinite(bytes) || bytes <= 0) {
    return '0 B';
  }
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB'];
  let idx = 0;
  let value = bytes;
  while (value >= 1024 && idx < units.length - 1) {
    value /= 1024;
    idx++;
  }
  return `${value >= 10 || idx === 0 ? value.toFixed(0) : value.toFixed(1)} ${units[idx]}`;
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

export type HealthAlertSeverity = 'ok' | 'warn' | 'err';

export interface HealthAlert {
  id: string;
  label: string;
  severity: HealthAlertSeverity;
  value: string;
  detail: string;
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

export const BITRATE_PRESETS_MBPS: ReadonlyArray<{ label: string; mbps: string }> = [
  { label: 'Unlimited', mbps: '' },
  { label: '4 Mbps', mbps: '4' },
  { label: '8 Mbps', mbps: '8' },
  { label: '15 Mbps', mbps: '15' },
  { label: '25 Mbps', mbps: '25' },
];

/**
 * Convert a bps integer from the API into an editable Mbps string (0 => '' for Unlimited).
 */
export function bpsToMbpsInput(bps: number): string {
  if (!Number.isFinite(bps) || bps <= 0) {
    return '';
  }
  const mbps = bps / 1_000_000;
  return Number.isInteger(mbps) ? String(mbps) : String(Number(mbps.toFixed(2)));
}

/**
 * Convert a user-entered Mbps string (blank or '0' => 0 Unlimited) into an integer bps value.
 * Returns null if invalid or negative.
 */
export function mbpsInputToBps(raw: string): number | null {
  const trimmed = raw.trim();
  if (trimmed === '') {
    return 0;
  }
  const parsed = Number(trimmed);
  if (!Number.isFinite(parsed) || parsed < 0) {
    return null;
  }
  return Math.round(parsed * 1_000_000);
}

/**
 * Parental rating scale matching Goby's backend metadata/store.go certification mapping:
 * 0=G/TV-G/TV-Y, 7=TV-Y7, 10=PG/TV-PG, 13=PG-13, 14=TV-14, 17=R, 18=NC-17/TV-MA.
 */
export const PARENTAL_RATING_PRESETS: ReadonlyArray<{ label: string; value: string }> = [
  { label: 'Unlimited (Any)', value: '' },
  { label: 'G / All Ages (0)', value: '0' },
  { label: 'TV-Y7 (7)', value: '7' },
  { label: 'PG / TV-PG (10)', value: '10' },
  { label: 'PG-13 (13)', value: '13' },
  { label: 'TV-14 (14)', value: '14' },
  { label: 'R (17)', value: '17' },
  { label: 'NC-17 / TV-MA (18)', value: '18' },
];

const PARENTAL_LABEL_BY_SCORE: Readonly<Record<number, string>> = {
  0: 'G',
  7: 'TV-Y7',
  10: 'PG',
  13: 'PG-13',
  14: 'TV-14',
  17: 'R',
  18: 'NC-17',
};

export function formatParentalRatingLabel(rating?: number | null): string {
  if (rating === undefined || rating === null) {
    return 'Any';
  }
  const known = PARENTAL_LABEL_BY_SCORE[rating];
  return known ? `<= ${rating} (${known})` : `<= ${rating}`;
}

/**
 * Extract the parent folder path of a library-relative file path for targeted
 * folder rescan requests. Returns an empty string for root-level or blank paths.
 */
export function parentDirPrefix(relPath: string): string {
  const normalized = relPath
    .trim()
    .replace(/\\/g, '/')
    .replace(/^\/+|\/+$/g, '');
  if (!normalized) {
    return '';
  }
  const lastSlash = normalized.lastIndexOf('/');
  if (lastSlash <= 0) {
    return '';
  }
  return normalized.slice(0, lastSlash);
}
