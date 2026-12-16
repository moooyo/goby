// Clean-room Goby Admin API v1 client.
// Strictly targets /admin/v1/*, /api/v1/auth/*, /api/v1/search, /api/v1/items/*, and /healthz.
// Bearer credentials stay in volatile process/React memory only and are never
// written to browser storage.

import {
  ApiError,
  HttpClient,
  buildOperationPath,
  nonNegativeInt,
  positiveInt,
  trimNonEmpty,
  type FetchFn,
  type OperationCaller,
} from '@goby/shared/httpClient';
import {
  ADMIN_V1_OPERATION_SPECS,
  type AdminV1Operations,
  type CanonicalMetadata,
  type CreateLibraryInput,
  type CreateUserRequest,
  type EditionUpdate,
  type InitializeSetupRequest,
  type InitializeSetupResponse,
  type JobSummary,
  type LibrarySummary,
  type MediaDiagnosticsReport,
  type MergeItemsRequest,
  type MetadataDocument,
  type ReprobeLibraryRequest,
  type ScanLibraryRequest,
  type ScrapeMetadataRequest,
  type SplitVersionRequest,
  type UnlockMetadataFieldsRequest,
  type UpdateLibraryInput,
  type UpdateMetadataRequest,
  type UpdatePolicyRequest,
  type User,
  type WebhookIngestRequest,
} from '@goby/shared/generated/adminV1Types';
import {
  V1_OPERATION_SPECS,
  type ItemDetail,
  type ItemListResponse,
  type ItemSummary,
  type LoginResponse,
  type MediaAsset,
  type MediaStream,
  type MediaVersion,
  type V1Operations,
} from '@goby/shared/generated/v1Types';

export { ADMIN_V1_OPERATION_SPECS, ApiError };
export type {
  FetchFn,
  ItemDetail,
  ItemListResponse,
  ItemSummary,
  LoginResponse,
  MediaAsset,
  MediaStream,
  MediaVersion,
  OperationCaller,
};
export type * from '@goby/shared/generated/adminV1Types';

export type UserRole = User['role'];
export type UserStatusFilter = NonNullable<
  AdminV1Operations['listUsers']['queryParams']['status']
>;
export type ListUsersOptions = AdminV1Operations['listUsers']['queryParams'];
export type ListJobsOptions = AdminV1Operations['listJobs']['queryParams'];
export type LibraryKind = LibrarySummary['kind'];
export type OrderingScheme = NonNullable<LibrarySummary['default_ordering_scheme']>;
export type JobState = JobSummary['state'];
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

export class AdminApiError extends ApiError {
  constructor(status: number, code: string, message: string) {
    super(status, code, message, 'AdminApiError');
  }
}

export class AdminClient {
  private readonly http: HttpClient;
  readonly admin: OperationCaller<AdminV1Operations>;
  readonly v1: OperationCaller<V1Operations>;

  constructor(baseUrl = '', fetchImpl?: FetchFn, onUnauthorized?: () => void) {
    this.http = new HttpClient({
      baseUrl,
      fetchImpl,
      onUnauthorized,
      createError: (status, code, message) => new AdminApiError(status, code, message),
    });
    this.admin = this.http.op<AdminV1Operations>(ADMIN_V1_OPERATION_SPECS);
    this.v1 = this.http.op<V1Operations>(V1_OPERATION_SPECS);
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

  setUnauthorizedHandler(handler: (() => void) | undefined): void {
    this.http.setUnauthorizedHandler(handler);
  }

  getEventsUrl(locationOrigin?: string): string | null {
    return this.http.buildEventsUrl(locationOrigin);
  }

  async login(
    username: string,
    password: string,
    opts: { clientName?: string; deviceId?: string } = {},
  ): Promise<LoginResponse> {
    const res = await this.v1('loginNative', {
      body: {
        username: username.trim(),
        password,
        client_name: opts.clientName ?? 'goby-admin-web',
        device_id: opts.deviceId ?? 'admin-browser',
      },
      options: { anonymous: true },
    });
    this.http.setToken(res.access_token);
    return res;
  }

  async logout(): Promise<void> {
    try {
      if (this.http.hasToken()) {
        await this.v1('logoutNative');
      }
    } finally {
      this.http.setToken(null);
    }
  }

  getSetupStatus(signal?: AbortSignal) {
    return this.admin('getSetupStatus', { options: { anonymous: true, signal } });
  }

  async initializeSetup(req: InitializeSetupRequest): Promise<InitializeSetupResponse> {
    const payload: InitializeSetupRequest = {
      username: req.username.trim(),
      password: req.password,
    };
    const libName = trimNonEmpty(req.library_name);
    const libPath = trimNonEmpty(req.library_path);
    if (libName) payload.library_name = libName;
    if (req.library_kind && (libName || libPath)) payload.library_kind = req.library_kind;
    if (libPath) payload.library_path = libPath;
    const res = await this.admin('initializeSetup', {
      body: payload,
      options: { anonymous: true },
    });
    this.http.setToken(res.access_token);
    return res;
  }

  getHealth(signal?: AbortSignal) {
    return this.admin('getHealthz', { options: { anonymous: true, signal } });
  }

  listUsers(options?: ListUsersOptions, signal?: AbortSignal) {
    return this.admin('listUsers', {
      query: {
        q: trimNonEmpty(options?.q),
        role: options?.role,
        status: options?.status,
        limit: positiveInt(options?.limit),
        cursor: trimNonEmpty(options?.cursor),
      },
      options: { signal },
    });
  }

  createUser(req: CreateUserRequest) {
    return this.admin('createUser', { body: req });
  }

  async updateUserPolicy(userId: number, req: UpdatePolicyRequest) {
    return this.admin('updateUserPolicy', { path: { userId: requirePositiveId(userId) }, body: req });
  }

  async disableUser(userId: number) {
    return this.admin('disableUser', { path: { userId: requirePositiveId(userId) } });
  }

  async enableUser(userId: number) {
    return this.admin('enableUser', { path: { userId: requirePositiveId(userId) } });
  }

  async resetUserPassword(userId: number, password: string) {
    return this.admin('resetUserPassword', {
      path: { userId: requirePositiveId(userId) },
      body: { password },
    });
  }

  async listUserSessions(userId: number, signal?: AbortSignal) {
    return this.admin('listUserSessions', {
      path: { userId: requirePositiveId(userId) },
      options: { signal },
    });
  }

  async revokeSession(sessionId: number) {
    return this.admin('revokeSession', { path: { sessionId: requirePositiveId(sessionId) } });
  }

  listLibraries(signal?: AbortSignal) {
    return this.admin('listLibraries', { options: { signal } });
  }

  createLibrary(req: CreateLibraryInput) {
    return this.admin('createLibrary', {
      body: {
        name: req.name.trim(),
        kind: req.kind,
        storage_uri: req.storage_uri.trim(),
      },
    });
  }

  async updateLibrary(libraryId: number, req: UpdateLibraryInput) {
    const payload: UpdateLibraryInput = {};
    if (req.name !== undefined) payload.name = req.name.trim();
    if (req.default_ordering_scheme) payload.default_ordering_scheme = req.default_ordering_scheme;
    return this.admin('updateLibrary', {
      path: { libraryId: requirePositiveId(libraryId) },
      body: payload,
    });
  }

  async deleteLibrary(libraryId: number) {
    return this.admin('deleteLibrary', { path: { libraryId: requirePositiveId(libraryId) } });
  }

  async enqueueLibraryScan(libraryId: number, req: ScanLibraryRequest = {}) {
    const payload: ScanLibraryRequest = {};
    if (req.force !== undefined) payload.force = req.force;
    const trimmedPrefix = trimNonEmpty(req.prefix);
    if (trimmedPrefix) payload.prefix = trimmedPrefix;
    return this.admin('enqueueLibraryScan', {
      path: { libraryId: requirePositiveId(libraryId) },
      body: payload,
    });
  }

  listJobs(opts: number | ListJobsOptions = 50, signal?: AbortSignal) {
    const normalized: ListJobsOptions = typeof opts === 'number' ? { limit: opts } : opts;
    return this.admin('listJobs', {
      query: {
        limit: positiveInt(normalized.limit) ?? 50,
        state: normalized.state,
        kind: trimNonEmpty(normalized.kind),
      },
      options: { signal },
    });
  }

  listActivePlayback(signal?: AbortSignal) {
    return this.admin('listActivePlayback', { options: { signal } });
  }

  getPlaybackDiagnostics(limit = 50, signal?: AbortSignal) {
    return this.admin('getPlaybackDiagnostics', {
      query: { limit: positiveInt(limit) ?? 50 },
      options: { signal },
    });
  }

  async stopActiveStream(sessionId: number) {
    return this.admin('stopActivePlaybackSession', {
      path: { sessionId: requirePositiveId(sessionId) },
    });
  }

  searchCatalog(
    query: string,
    opts: { limit?: number; kinds?: CanonicalKind[] } = {},
    signal?: AbortSignal,
  ): Promise<ItemListResponse> {
    return this.v1('searchCatalog', {
      query: {
        q: query.trim(),
        limit: positiveInt(opts.limit),
        kinds: opts.kinds,
      },
      options: { signal },
    });
  }

  async getCatalogItem(itemId: number, signal?: AbortSignal): Promise<ItemDetail> {
    return this.v1('getItemDetail', {
      path: { itemId: requirePositiveId(itemId) },
      options: { signal },
    });
  }

  async getItemMetadata(itemId: number, signal?: AbortSignal) {
    return this.admin('getItemMetadata', {
      path: { itemId: requirePositiveId(itemId) },
      options: { signal },
    });
  }

  async updateItemMetadata(itemId: number, req: UpdateMetadataRequest) {
    return this.admin('updateItemMetadata', {
      path: { itemId: requirePositiveId(itemId) },
      body: req,
    });
  }

  async importItemMetadata(
    itemId: number,
    format: MetadataFormat,
    payload: string,
  ): Promise<MetadataDocument> {
    const spec = ADMIN_V1_OPERATION_SPECS.importItemMetadata;
    const path = buildOperationPath(spec.path, { itemId: requirePositiveId(itemId) }, { format });
    const resp = await this.http.requestRaw(spec.method, path, payload, {
      headers: {
        Accept: 'application/json',
        'Content-Type': 'application/xml; charset=utf-8',
      },
    });
    return (await resp.json()) as MetadataDocument;
  }

  listMetadataProviders(signal?: AbortSignal) {
    return this.admin('listMetadataProviders', { options: { signal } });
  }

  async searchMetadataCandidates(
    query: string,
    opts: {
      kind?: CanonicalKind;
      year?: number;
      provider?: string;
      language?: string;
    } = {},
  ) {
    const trimmed = trimNonEmpty(query);
    if (!trimmed) {
      throw new AdminApiError(400, 'invalid_request', 'Search query is required.');
    }
    return this.admin('searchMetadataCandidates', {
      query: {
        q: trimmed,
        kind: opts.kind,
        year: positiveInt(opts.year),
        provider: trimNonEmpty(opts.provider),
        language: trimNonEmpty(opts.language),
      },
    });
  }

  async scrapeItemMetadata(itemId: number, req: ScrapeMetadataRequest) {
    const provider = req.provider.trim();
    const externalId = req.external_id.trim();
    if (!provider || !externalId) {
      throw new AdminApiError(400, 'invalid_request', 'Provider and external_id are required.');
    }
    const payload: ScrapeMetadataRequest = { provider, external_id: externalId };
    if (req.unlock_all !== undefined) payload.unlock_all = req.unlock_all;
    return this.admin('scrapeItemMetadata', {
      path: { itemId: requirePositiveId(itemId) },
      body: payload,
    });
  }

  async unlockItemMetadataFields(itemId: number, req: UnlockMetadataFieldsRequest) {
    const fields = (req.fields ?? []).map((f) => f.trim()).filter((f) => f.length > 0);
    if (!req.unlock_all && fields.length === 0) {
      throw new AdminApiError(
        400,
        'invalid_request',
        'At least one field or unlock_all=true is required.',
      );
    }
    const payload: UnlockMetadataFieldsRequest = {};
    if (fields.length > 0) payload.fields = fields;
    if (req.unlock_all) payload.unlock_all = true;
    return this.admin('unlockItemMetadataFields', {
      path: { itemId: requirePositiveId(itemId) },
      body: payload,
    });
  }

  async uploadItemArtwork(
    itemId: number,
    slot: ArtworkSlot,
    file: Blob,
    contentType?: string,
  ): Promise<MetadataDocument> {
    const spec = ADMIN_V1_OPERATION_SPECS.uploadItemArtwork;
    const cleanSlot = slot.trim().toLowerCase() as ArtworkSlot;
    const path = buildOperationPath(spec.path, {
      itemId: requirePositiveId(itemId),
      slot: cleanSlot,
    });
    const resp = await this.http.requestRaw(spec.method, path, file, {
      headers: {
        Accept: 'application/json',
        'Content-Type': contentType || file.type || 'application/octet-stream',
      },
    });
    return (await resp.json()) as MetadataDocument;
  }

  async deleteItemArtwork(itemId: number, slot: ArtworkSlot) {
    const cleanSlot = slot.trim().toLowerCase() as ArtworkSlot;
    return this.admin('deleteItemArtwork', {
      path: { itemId: requirePositiveId(itemId), slot: cleanSlot },
    });
  }

  async mergeItems(req: MergeItemsRequest) {
    requirePositiveId(req.target_item_id);
    if (!Array.isArray(req.source_item_ids) || req.source_item_ids.length === 0) {
      throw new AdminApiError(
        400,
        'invalid_request',
        'At least one source item ID is required to merge.',
      );
    }
    for (const sourceId of req.source_item_ids) {
      requirePositiveId(sourceId);
    }
    return this.admin('mergeCatalogItems', {
      body: {
        target_item_id: req.target_item_id,
        source_item_ids: req.source_item_ids,
      },
    });
  }

  async updateEdition(itemId: number, change: EditionUpdate) {
    return this.admin('updateEdition', {
      path: { itemId: requirePositiveId(itemId) },
      body: change,
    });
  }

  async splitVersion(itemId: number, req: SplitVersionRequest) {
    const validItemId = requirePositiveId(itemId);
    requirePositiveId(req.version_id);
    const payload: SplitVersionRequest = { version_id: req.version_id };
    const trimmedTitle = trimNonEmpty(req.title);
    if (trimmedTitle) payload.title = trimmedTitle;
    return this.admin('splitCatalogItemVersion', {
      path: { itemId: validItemId },
      body: payload,
    });
  }

  triggerWebhookIngest(payload: WebhookIngestRequest, webhookToken?: string) {
    const trimmedToken = trimNonEmpty(webhookToken);
    return this.admin('webhookIngest', {
      body: payload,
      options: {
        anonymous: Boolean(trimmedToken),
        headers: trimmedToken ? { 'X-Webhook-Token': trimmedToken } : undefined,
      },
    });
  }

  async getMediaDiagnostics(opts: GetMediaDiagnosticsOptions = {}, signal?: AbortSignal) {
    return this.admin('getMediaDiagnostics', {
      query: {
        library_id: opts.libraryId !== undefined ? requirePositiveId(opts.libraryId) : undefined,
        category: opts.category,
        kind: trimNonEmpty(opts.kind) as CanonicalKind | undefined,
        q: trimNonEmpty(opts.q),
        limit: positiveInt(opts.limit),
        offset: nonNegativeInt(opts.offset),
      },
      options: { signal },
    });
  }

  async reprobeAsset(assetId: number) {
    return this.admin('reprobeMediaAsset', { path: { assetId: requirePositiveId(assetId) } });
  }

  async reprobeLibrary(libraryId: number, opts: ReprobeLibraryRequest = {}) {
    const payload: ReprobeLibraryRequest = {};
    if (opts.scope) payload.scope = opts.scope;
    const limit = positiveInt(opts.limit);
    if (limit !== undefined) payload.limit = limit;
    return this.admin('reprobeLibraryAssets', {
      path: { libraryId: requirePositiveId(libraryId) },
      body: payload,
    });
  }

  async rescrapeItem(itemId: number) {
    return this.admin('rescrapeCatalogItem', { path: { itemId: requirePositiveId(itemId) } });
  }

  async reimportItemSidecars(itemId: number) {
    return this.admin('reimportCatalogItemSidecars', {
      path: { itemId: requirePositiveId(itemId) },
    });
  }

  getMetrics(signal?: AbortSignal): Promise<string> {
    const spec = ADMIN_V1_OPERATION_SPECS.getAdminMetrics;
    return this.http.requestText(spec.method, spec.path, {
      signal,
      headers: { Accept: 'application/openmetrics-text; version=1.0.0, text/plain' },
    });
  }
}

function requirePositiveId(id: number): number {
  if (!Number.isSafeInteger(id) || id <= 0) {
    throw new AdminApiError(
      400,
      'invalid_request',
      `Expected a positive integer ID, got ${String(id)}`,
    );
  }
  return id;
}
