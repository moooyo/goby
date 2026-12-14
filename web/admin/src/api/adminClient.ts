// Clean-room Goby Admin API v1 client.
// Strictly targets /admin/v1/*, /api/v1/auth/*, /api/v1/search, /api/v1/items/*, and /healthz.
// Bearer credentials stay in volatile process/React memory only and are never
// written to browser storage.

import type {
  ActivePlaybackResponse,
  BufferingPolicy,
  ActiveStream,
  AdminV1OperationId,
  AdminV1Operations,
  AdminV1RouteKey,
  AdminV1Routes,
  CanonicalMetadata,
  CodecCap,
  CreateLibraryInput,
  CreateUserRequest,
  ErrorEnvelope,
  ExportLibraryMetadataRequest,
  ExportLibraryMetadataResponse,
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
  RecoveryKeyRingSummary,
  RecoveryReadinessResponse,
  RecoverySearchStatus,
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
  EditionState,
  EditionUpdate,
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
  WebhookFileRef,
  WebhookFolderRef,
  WebhookIngestRequest,
  WebhookIngestResponse,
  WebhookPathRef,
  WorkerRecord,
  WorkersResponse,
} from '../../../shared/generated/adminV1Types.ts';

export type {
  ActivePlaybackResponse,
  BufferingPolicy,
  ActiveStream,
  AdminV1OperationId,
  AdminV1Operations,
  AdminV1RouteKey,
  AdminV1Routes,
  CanonicalMetadata,
  CodecCap,
  CreateLibraryInput,
  CreateUserRequest,
  ErrorEnvelope,
  ExportLibraryMetadataRequest,
  ExportLibraryMetadataResponse,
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
  RecoveryKeyRingSummary,
  RecoveryReadinessResponse,
  RecoverySearchStatus,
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
  EditionState,
  EditionUpdate,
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
};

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
  AdminV1Operations['exportItemMetadata']['queryParams']['format']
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

export class AdminApiError extends Error {
  readonly status: number;
  readonly code: string;

  constructor(status: number, code: string, message: string) {
    super(message);
    this.name = 'AdminApiError';
    this.status = status;
    this.code = code;
  }
}

export type FetchFn = (input: string, init?: RequestInit) => Promise<Response>;

export class AdminClient {
  private readonly baseUrl: string;
  private readonly fetchImpl: FetchFn;
  private bearerCredential: string | null = null;

  constructor(baseUrl = '', fetchImpl?: FetchFn) {
    this.baseUrl = baseUrl.replace(/\/+$/, '');
    this.fetchImpl = fetchImpl ?? ((input, init) => globalThis.fetch(input, init));
  }

  hasSession(): boolean {
    return this.bearerCredential !== null && this.bearerCredential.length > 0;
  }

  setSession(credential: string | null): void {
    this.bearerCredential = credential && credential.trim().length > 0 ? credential.trim() : null;
  }

  clearSession(): void {
    this.bearerCredential = null;
  }

  getEventsWebSocketUrl(locationOrigin?: string): string | null {
    if (!this.bearerCredential) {
      return null;
    }
    const origin =
      this.baseUrl ||
      locationOrigin ||
      (typeof location !== 'undefined' && location.origin ? location.origin : '');
    if (!origin) {
      return null;
    }
    const wsOrigin = origin
      .replace(/^https:\/\//i, 'wss://')
      .replace(/^http:\/\//i, 'ws://')
      .replace(/\/+$/, '');
    return `${wsOrigin}/api/v1/events?access_token=${encodeURIComponent(this.bearerCredential)}`;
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
    const res = await this.requestJson<LoginResponse>('POST', '/api/v1/auth/login', payload, false);
    this.bearerCredential = res.access_token;
    return res;
  }

  async logout(): Promise<void> {
    try {
      if (this.bearerCredential) {
        await this.requestEmpty('POST', '/api/v1/auth/logout');
      }
    } finally {
      this.bearerCredential = null;
    }
  }

  async getSetupStatus(): Promise<SetupStatusResponse> {
    return this.requestJson<SetupStatusResponse>('GET', '/admin/v1/setup/status', undefined, false);
  }

  async initializeSetup(req: InitializeSetupRequest): Promise<InitializeSetupResponse> {
    const payload: InitializeSetupRequest = {
      username: req.username.trim(),
      password: req.password,
    };
    const libName = req.library_name?.trim();
    const libPath = req.library_path?.trim();
    if (libName) {
      payload.library_name = libName;
    }
    if (req.library_kind && (libName || libPath)) {
      payload.library_kind = req.library_kind;
    }
    if (libPath) {
      payload.library_path = libPath;
    }
    const res = await this.requestJson<InitializeSetupResponse>(
      'POST',
      '/admin/v1/setup/initialize',
      payload,
      false,
    );
    this.bearerCredential = res.access_token;
    return res;
  }

  async getHealth(): Promise<HealthResponse> {
    return this.requestJson<HealthResponse>('GET', '/healthz', undefined, false);
  }

  async listUsers(options?: ListUsersOptions): Promise<UsersResponse> {
    const params = new URLSearchParams();
    const q = options?.q?.trim();
    if (q) {
      params.set('q', q);
    }
    if (options?.role) {
      params.set('role', options.role);
    }
    if (options?.status) {
      params.set('status', options.status);
    }
    if (options?.limit !== undefined && Number.isFinite(options.limit) && options.limit > 0) {
      params.set('limit', String(Math.floor(options.limit)));
    }
    const cursor = options?.cursor?.trim();
    if (cursor) {
      params.set('cursor', cursor);
    }
    const qs = params.toString();
    return this.requestJson<UsersResponse>(
      'GET',
      qs ? `/admin/v1/users?${qs}` : '/admin/v1/users',
    );
  }

  async createUser(req: CreateUserRequest): Promise<AdminUser> {
    return this.requestJson<AdminUser>('POST', '/admin/v1/users', req);
  }

  async updateUserPolicy(userId: number, req: UpdateUserPolicyRequest): Promise<AdminUser> {
    return this.requestJson<AdminUser>(
      'PATCH',
      `/admin/v1/users/${encodeId(userId)}/policy`,
      req,
    );
  }

  async disableUser(userId: number): Promise<void> {
    await this.requestEmpty('POST', `/admin/v1/users/${encodeId(userId)}/disable`);
  }

  async enableUser(userId: number): Promise<AdminV1Operations['enableUser']['responses'][204]> {
    await this.requestEmpty('POST', `/admin/v1/users/${encodeId(userId)}/enable`);
  }

  async resetUserPassword(userId: number, password: string): Promise<void> {
    await this.requestEmptyWithBody(
      'POST',
      `/admin/v1/users/${encodeId(userId)}/password`,
      { password },
    );
  }

  async listUserSessions(userId: number): Promise<UserSessionsResponse> {
    return this.requestJson<UserSessionsResponse>(
      'GET',
      `/admin/v1/users/${encodeId(userId)}/sessions`,
    );
  }

  async revokeSession(sessionId: number): Promise<void> {
    await this.requestEmpty('DELETE', `/admin/v1/sessions/${encodeId(sessionId)}`);
  }

  async listLibraries(): Promise<LibrariesResponse> {
    return this.requestJson<LibrariesResponse>('GET', '/admin/v1/libraries');
  }

  async createLibrary(req: CreateLibraryRequest): Promise<LibrarySummary> {
    return this.requestJson<LibrarySummary>('POST', '/admin/v1/libraries', {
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
    return this.requestJson<LibrarySummary>(
      'PATCH',
      `/admin/v1/libraries/${encodeId(libraryId)}`,
      payload,
    );
  }

  async deleteLibrary(libraryId: number): Promise<void> {
    await this.requestEmpty('DELETE', `/admin/v1/libraries/${encodeId(libraryId)}`);
  }

  async enqueueLibraryScan(
    libraryId: number,
    req: ScanLibraryRequest = {},
  ): Promise<ScanLibraryResponse> {
    const payload: ScanLibraryRequest = {};
    if (req.force !== undefined) {
      payload.force = req.force;
    }
    const trimmedPrefix = req.prefix?.trim();
    if (trimmedPrefix) {
      payload.prefix = trimmedPrefix;
    }
    return this.requestJson<ScanLibraryResponse>(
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
    const rawLimit = normalized.limit ?? 50;
    const safeLimit = Number.isFinite(rawLimit) && rawLimit > 0 ? Math.floor(rawLimit) : 50;
    const params = new URLSearchParams({ limit: String(safeLimit) });
    if (normalized.state) {
      params.set('state', normalized.state);
    }
    const trimmedKind = normalized.kind?.trim();
    if (trimmedKind) {
      params.set('kind', trimmedKind);
    }
    return this.requestJson<JobsResponse>('GET', `/admin/v1/jobs?${params.toString()}`);
  }

  async exportLibraryMetadata(
    libraryId: number,
    req: ExportLibraryMetadataRequest = {},
  ): Promise<ExportLibraryMetadataResponse> {
    const payload: ExportLibraryMetadataRequest = {};
    if (req.codec) {
      payload.codec = req.codec;
    }
    return this.requestJson<ExportLibraryMetadataResponse>(
      'POST',
      `/admin/v1/libraries/${encodeId(libraryId)}/metadata/export`,
      payload,
    );
  }

  async downloadMetadataExport(blobKey: string): Promise<MetadataExportDownload> {
    const trimmed = blobKey.trim();
    if (!trimmed) {
      throw new AdminApiError(400, 'invalid_request', 'Export blobKey is required.');
    }
    const resp = await this.rawFetch(
      'GET',
      `/admin/v1/metadata/exports/${encodeURIComponent(trimmed)}`,
      { Accept: 'application/gzip, application/octet-stream' },
      undefined,
      true,
    );
    const contentType = resp.headers.get('Content-Type') ?? 'application/gzip';
    const disposition = resp.headers.get('Content-Disposition') ?? '';
    const match = /filename\*?=(?:UTF-8''|"?)([^";]+)/i.exec(disposition);
    const fallbackName = `goby-metadata-export-${trimmed.slice(0, 12)}.tar.gz`;
    const filename = match?.[1] ? match[1].replace(/^"+|"+$/g, '').trim() || fallbackName : fallbackName;
    const blob = await resp.blob();
    return { blob, filename, contentType };
  }

  async getBufferingPolicy(): Promise<BufferingPolicy> {
    return this.requestJson('GET', '/admin/v1/playback/buffering');
  }

  async setBufferingPolicy(policy: BufferingPolicy): Promise<BufferingPolicy> {
    return this.requestJson('PUT', '/admin/v1/playback/buffering', policy);
  }

  async listActivePlayback(): Promise<ActivePlaybackResponse> {
    return this.requestJson<ActivePlaybackResponse>('GET', '/admin/v1/playback/active');
  }

  async getPlaybackDiagnostics(limit = 50): Promise<PlaybackDiagnosticsResponse> {
    const safeLimit = Number.isFinite(limit) && limit > 0 ? Math.floor(limit) : 50;
    return this.requestJson<PlaybackDiagnosticsResponse>(
      'GET',
      `/admin/v1/playback/diagnostics?limit=${safeLimit}`,
    );
  }

  async stopActiveStream(sessionId: number): Promise<void> {
    await this.requestEmpty('POST', `/admin/v1/playback/active/${encodeId(sessionId)}/stop`);
  }

  async searchCatalog(
    query: string,
    opts: { limit?: number; kinds?: CanonicalKind[] } = {},
  ): Promise<CatalogSearchResponse> {
    const params = new URLSearchParams({ q: query.trim() });
    if (opts.limit !== undefined && Number.isFinite(opts.limit) && opts.limit > 0) {
      params.set('limit', String(Math.floor(opts.limit)));
    }
    if (opts.kinds && opts.kinds.length > 0) {
      params.set('kinds', opts.kinds.join(','));
    }
    return this.requestJson<CatalogSearchResponse>('GET', `/api/v1/search?${params.toString()}`);
  }

  async getCatalogItem(itemId: number): Promise<CatalogItemDetail> {
    return this.requestJson<CatalogItemDetail>('GET', `/api/v1/items/${encodeId(itemId)}`);
  }

  async listWorkers(): Promise<WorkersResponse> {
    return this.requestJson<WorkersResponse>('GET', '/admin/v1/workers');
  }

  async deleteWorker(workerId: string, opts: { drain?: boolean } = {}): Promise<void> {
    const qs = opts.drain ? '?drain=true' : '';
    await this.requestEmpty(
      'DELETE',
      `/admin/v1/workers/${encodeURIComponent(workerId.trim())}${qs}`,
    );
  }

  async getItemMetadata(itemId: number): Promise<MetadataDocument> {
    return this.requestJson<MetadataDocument>(
      'GET',
      `/admin/v1/items/${encodeId(itemId)}/metadata`,
    );
  }

  async updateItemMetadata(
    itemId: number,
    req: UpdateMetadataRequest,
  ): Promise<MetadataDocument> {
    return this.requestJson<MetadataDocument>(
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
    const resp = await this.rawFetch(
      'POST',
      `/admin/v1/items/${encodeId(itemId)}/metadata/import?format=${encodeURIComponent(format)}`,
      {
        Accept: 'application/json',
        'Content-Type': contentType,
      },
      payload,
      true,
    );
    return (await resp.json()) as MetadataDocument;
  }

  async exportItemMetadata(
    itemId: number,
    format: MetadataFormat = 'goby',
  ): Promise<{ contentType: string; body: string }> {
    const resp = await this.rawFetch(
      'GET',
      `/admin/v1/items/${encodeId(itemId)}/metadata/export?format=${encodeURIComponent(format)}`,
      { Accept: format === 'emby_nfo' ? 'application/xml, text/plain' : 'application/json, text/plain' },
      undefined,
      true,
    );
    return {
      contentType: resp.headers.get('Content-Type') ?? 'text/plain; charset=utf-8',
      body: await resp.text(),
    };
  }

  async listMetadataProviders(): Promise<MetadataProvidersResponse> {
    return this.requestJson<MetadataProvidersResponse>('GET', '/admin/v1/metadata/providers');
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
    const trimmed = query.trim();
    if (!trimmed) {
      throw new AdminApiError(400, 'invalid_request', 'Search query is required.');
    }
    const params = new URLSearchParams({ q: trimmed });
    if (opts.kind) {
      params.set('kind', opts.kind);
    }
    if (opts.year !== undefined && Number.isFinite(opts.year) && opts.year > 0) {
      params.set('year', String(Math.floor(opts.year)));
    }
    const trimmedProvider = opts.provider?.trim();
    if (trimmedProvider) {
      params.set('provider', trimmedProvider);
    }
    const trimmedLang = opts.language?.trim();
    if (trimmedLang) {
      params.set('language', trimmedLang);
    }
    return this.requestJson<MetadataSearchResponse>(
      'GET',
      `/admin/v1/metadata/search?${params.toString()}`,
    );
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
    return this.requestJson<MetadataDocument>(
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
    return this.requestJson<MetadataDocument>(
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
    const headers: Record<string, string> = {
      Accept: 'application/json',
      'Content-Type': contentType || file.type || 'application/octet-stream',
    };
    const resp = await this.rawFetch(
      'POST',
      `/admin/v1/items/${encodeId(itemId)}/artwork/${encodeURIComponent(cleanSlot)}`,
      headers,
      file,
      true,
    );
    return (await resp.json()) as MetadataDocument;
  }

  async deleteItemArtwork(itemId: number, slot: ArtworkSlot): Promise<MetadataDocument> {
    const cleanSlot = slot.trim().toLowerCase() as ArtworkSlot;
    return this.requestJson<MetadataDocument>(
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
    return this.requestJson<MergeItemsResponse>('POST', '/admin/v1/items/merge', {
      target_item_id: req.target_item_id,
      source_item_ids: req.source_item_ids,
    });
  }

  async updateEdition(itemId: number, change: EditionUpdate): Promise<EditionState> {
    return this.requestJson('PUT', `/admin/v1/items/${encodeId(itemId)}/edition`, change);
  }

  async splitVersion(itemId: number, req: SplitVersionRequest): Promise<SplitVersionResponse> {
    const encodedItemId = encodeId(itemId);
    encodeId(req.version_id);
    const payload: SplitVersionRequest = {
      version_id: req.version_id,
    };
    const trimmedTitle = req.title?.trim();
    if (trimmedTitle) {
      payload.title = trimmedTitle;
    }
    return this.requestJson<SplitVersionResponse>(
      'POST',
      `/admin/v1/items/${encodedItemId}/split`,
      payload,
    );
  }

  async triggerWebhookIngest(
    payload: WebhookIngestRequest,
    webhookToken?: string,
  ): Promise<WebhookIngestResponse> {
    const trimmedToken = webhookToken?.trim();
    const headers: Record<string, string> = {
      Accept: 'application/json',
      'Content-Type': 'application/json',
    };
    if (trimmedToken) {
      headers['X-Webhook-Token'] = trimmedToken;
    }
    const resp = await this.rawFetch(
      'POST',
      '/admin/v1/webhooks/ingest',
      headers,
      JSON.stringify(payload),
      !trimmedToken,
    );
    return (await resp.json()) as WebhookIngestResponse;
  }

  async getMediaDiagnostics(
    opts: GetMediaDiagnosticsOptions = {},
  ): Promise<MediaDiagnosticsReport> {
    const params = new URLSearchParams();
    if (opts.libraryId !== undefined) {
      params.set('library_id', encodeId(opts.libraryId));
    }
    if (opts.category) {
      params.set('category', opts.category);
    }
    const trimmedKind = opts.kind?.trim();
    if (trimmedKind) {
      params.set('kind', trimmedKind);
    }
    const trimmedQ = opts.q?.trim();
    if (trimmedQ) {
      params.set('q', trimmedQ);
    }
    if (opts.limit !== undefined && Number.isFinite(opts.limit) && opts.limit > 0) {
      params.set('limit', String(Math.floor(opts.limit)));
    }
    if (opts.offset !== undefined && Number.isFinite(opts.offset) && opts.offset >= 0) {
      params.set('offset', String(Math.floor(opts.offset)));
    }
    const qs = params.toString();
    return this.requestJson<MediaDiagnosticsReport>(
      'GET',
      qs ? `/admin/v1/diagnostics/media?${qs}` : '/admin/v1/diagnostics/media',
    );
  }

  async reprobeAsset(assetId: number): Promise<ReprobeAssetResponse> {
    return this.requestJson<ReprobeAssetResponse>(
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
    if (opts.limit !== undefined && Number.isFinite(opts.limit) && opts.limit > 0) {
      payload.limit = Math.floor(opts.limit);
    }
    return this.requestJson<ReprobeLibraryResponse>(
      'POST',
      `/admin/v1/libraries/${encodeId(libraryId)}/reprobe`,
      payload,
    );
  }

  async rescrapeItem(itemId: number): Promise<RescrapeItemResponse> {
    return this.requestJson<RescrapeItemResponse>(
      'POST',
      `/admin/v1/items/${encodeId(itemId)}/rescrape`,
    );
  }

  async reimportItemSidecars(itemId: number): Promise<ReimportSidecarsResponse> {
    return this.requestJson<ReimportSidecarsResponse>(
      'POST',
      `/admin/v1/items/${encodeId(itemId)}/reimport-sidecars`,
    );
  }

  async rotateSecurityKeys(req: RotateKeysRequest): Promise<RotateKeysResponse> {
    const ticketKeys = req.ticket_keys?.trim() ?? '';
    const workerKeys = req.worker_keys?.trim() ?? '';
    if (!ticketKeys && !workerKeys) {
      throw new AdminApiError(
        400,
        'invalid_request',
        'Provide at least one of ticket_keys or worker_keys to rotate.',
      );
    }
    const payload: RotateKeysRequest = {};
    if (ticketKeys) {
      payload.ticket_keys = ticketKeys;
    }
    if (workerKeys) {
      payload.worker_keys = workerKeys;
    }
    return this.requestJson<RotateKeysResponse>(
      'POST',
      '/admin/v1/security/rotate-keys',
      payload,
    );
  }

  async getRecoveryReadiness(): Promise<RecoveryReadinessResponse> {
    return this.requestJson<RecoveryReadinessResponse>(
      'GET',
      '/admin/v1/recovery/readiness',
    );
  }

  async getMetrics(): Promise<string> {
    const resp = await this.rawFetch(
      'GET',
      '/admin/v1/metrics',
      { Accept: 'application/openmetrics-text; version=1.0.0, text/plain' },
      undefined,
      true,
    );
    return resp.text();
  }

  private async requestJson<T>(
    method: string,
    path: string,
    body?: unknown,
    requireAuth = true,
  ): Promise<T> {
    const headers: Record<string, string> = { Accept: 'application/json' };
    let serialized: string | undefined;
    if (body !== undefined) {
      headers['Content-Type'] = 'application/json';
      serialized = JSON.stringify(body);
    }
    const resp = await this.rawFetch(method, path, headers, serialized, requireAuth);
    if (resp.status === 204) {
      return undefined as T;
    }
    return (await resp.json()) as T;
  }

  private async requestEmpty(
    method: string,
    path: string,
    requireAuth = true,
  ): Promise<void> {
    await this.rawFetch(method, path, { Accept: 'application/json' }, undefined, requireAuth);
  }

  private async requestEmptyWithBody(
    method: string,
    path: string,
    body: unknown,
    requireAuth = true,
  ): Promise<void> {
    await this.rawFetch(
      method,
      path,
      {
        Accept: 'application/json',
        'Content-Type': 'application/json',
      },
      JSON.stringify(body),
      requireAuth,
    );
  }

  private async rawFetch(
    method: string,
    path: string,
    headers: Record<string, string>,
    body: BodyInit | undefined,
    requireAuth: boolean,
  ): Promise<Response> {
    const finalHeaders: Record<string, string> = { ...headers };
    if (requireAuth && this.bearerCredential) {
      finalHeaders.Authorization = `Bearer ${this.bearerCredential}`;
    }
    const resp = await this.fetchImpl(`${this.baseUrl}${path}`, {
      method,
      headers: finalHeaders,
      body,
    });
    if (!resp.ok) {
      throw await parseApiError(resp);
    }
    return resp;
  }
}

function encodeId(id: number): string {
  if (!Number.isSafeInteger(id) || id <= 0) {
    throw new AdminApiError(400, 'invalid_request', `Expected a positive integer ID, got ${String(id)}`);
  }
  return String(id);
}

async function parseApiError(resp: Response): Promise<AdminApiError> {
  const raw = await resp.text();
  if (raw) {
    try {
      const parsed = JSON.parse(raw) as Partial<ErrorEnvelope>;
      if (parsed.error && (parsed.error.message || parsed.error.code)) {
        return new AdminApiError(
          resp.status,
          parsed.error.code ?? `http_${resp.status}`,
          parsed.error.message ?? `HTTP ${resp.status}`,
        );
      }
    } catch {
      // Fall through to raw text body.
    }
  }
  return new AdminApiError(
    resp.status,
    `http_${resp.status}`,
    raw.trim() || `Request failed with HTTP ${resp.status}`,
  );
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
    const match = /^([a-zA-Z_:][a-zA-Z0-9_:]*)(?:\{([^}]*)\})?\s+([+-]?(?:\d+\.?\d*|\.\d+)(?:[eE][+-]?\d+)?)$/.exec(line);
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

  if (byName.has('goby_jobs_failed') || byName.has('goby_jobs_queued') || byName.has('goby_jobs_running')) {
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
