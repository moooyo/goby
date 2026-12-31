// Clean-room Goby Admin API v1 client.
// Strictly targets /admin/v1/*, /api/v1/auth/*, /api/v1/search, /api/v1/items/*, and /healthz.
// Bearer credentials stay in volatile process/React memory only and are never
// written to browser storage.

import {
  ApiError,
  HttpClient,
  buildOperationPath,
  createOperationBinders,
  nonNegativeInt,
  positiveInt,
  trimNonEmpty,
  type FetchFn,
  type OpById,
  type OpByIdBody,
  type OpNoArgs,
  type OpWithBody,
  type OperationCaller,
} from '@goby/shared/httpClient';
import { assertPasskeySupported, getPasskeyCredential } from '@goby/shared/passkey';
import {
  ADMIN_V1_OPERATION_SPECS,
  type AdminV1Operations,
  type CanonicalMetadata,
  type CreateLibraryInput,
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
  type User,
  type WebhookIngestRequest,
} from '@goby/shared/generated/adminV1Types';
import {
  V1_OPERATION_SPECS,
  type ItemDetail,
  type ItemListResponse,
  type ItemSummary,
  type LoginResponse,
  type MeResponse,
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
  MeResponse,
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
  private pendingLogout: Promise<void> | null = null;

  // Concise bound 1-to-1 operations (with positive-ID validation where required)
  readonly getSetupStatus: OpNoArgs<AdminV1Operations, 'getSetupStatus'>;
  readonly getHealth: OpNoArgs<AdminV1Operations, 'getHealthz'>;
  readonly createUser: OpWithBody<AdminV1Operations, 'createUser'>;
  readonly updateUserPolicy: OpByIdBody<AdminV1Operations, 'updateUserPolicy'>;
  readonly disableUser: OpById<AdminV1Operations, 'disableUser'>;
  readonly enableUser: OpById<AdminV1Operations, 'enableUser'>;
  readonly listUserSessions: OpById<AdminV1Operations, 'listUserSessions'>;
  readonly revokeSession: OpById<AdminV1Operations, 'revokeSession'>;
  readonly listUserPasskeys: OpById<AdminV1Operations, 'listUserPasskeys'>;
  readonly clearUserPasskeys: OpById<AdminV1Operations, 'clearUserPasskeys'>;
  readonly listLibraries: OpNoArgs<AdminV1Operations, 'listLibraries'>;
  readonly deleteLibrary: OpById<AdminV1Operations, 'deleteLibrary'>;
  readonly listActivePlayback: OpNoArgs<AdminV1Operations, 'listActivePlayback'>;
  readonly stopActiveStream: OpById<AdminV1Operations, 'stopActivePlaybackSession'>;
  readonly getCatalogItem: OpById<V1Operations, 'getItemDetail'>;
  readonly getItemMetadata: OpById<AdminV1Operations, 'getItemMetadata'>;
  readonly updateItemMetadata: OpByIdBody<AdminV1Operations, 'updateItemMetadata'>;
  readonly listMetadataProviders: OpNoArgs<AdminV1Operations, 'listMetadataProviders'>;
  readonly updateEdition: OpByIdBody<AdminV1Operations, 'updateEdition'>;
  readonly reprobeAsset: OpById<AdminV1Operations, 'reprobeMediaAsset'>;
  readonly analyzeAsset: OpById<AdminV1Operations, 'analyzeMediaAsset'>;
  readonly rescrapeItem: OpById<AdminV1Operations, 'rescrapeCatalogItem'>;
  readonly reimportItemSidecars: OpById<AdminV1Operations, 'reimportCatalogItemSidecars'>;

  constructor(baseUrl = '', fetchImpl?: FetchFn, onUnauthorized?: () => void) {
    this.http = new HttpClient({
      baseUrl,
      fetchImpl,
      onUnauthorized,
      createError: (status, code, message) => new AdminApiError(status, code, message),
    });
    this.admin = this.http.op<AdminV1Operations>(ADMIN_V1_OPERATION_SPECS);
    this.v1 = this.http.op<V1Operations>(V1_OPERATION_SPECS);

    const a = createOperationBinders(this.admin);
    const v = createOperationBinders(this.v1);
    this.getSetupStatus = a.noArgs('getSetupStatus', { anonymous: true });
    this.getHealth = a.noArgs('getHealthz', { anonymous: true });
    this.createUser = a.withBody('createUser');
    this.updateUserPolicy = a.byIdBody('updateUserPolicy', 'userId', requirePositiveId);
    this.disableUser = a.byId('disableUser', 'userId', requirePositiveId);
    this.enableUser = a.byId('enableUser', 'userId', requirePositiveId);
    this.listUserSessions = a.byId('listUserSessions', 'userId', requirePositiveId);
    this.revokeSession = a.byId('revokeSession', 'sessionId', requirePositiveId);
    this.listUserPasskeys = a.byId('listUserPasskeys', 'userId', requirePositiveId);
    this.clearUserPasskeys = a.byId('clearUserPasskeys', 'userId', requirePositiveId);
    this.listLibraries = a.noArgs('listLibraries');
    this.deleteLibrary = a.byId('deleteLibrary', 'libraryId', requirePositiveId);
    this.listActivePlayback = a.noArgs('listActivePlayback');
    this.stopActiveStream = a.byId('stopActivePlaybackSession', 'sessionId', requirePositiveId);
    this.getCatalogItem = v.byId('getItemDetail', 'itemId', requirePositiveId);
    this.getItemMetadata = a.byId('getItemMetadata', 'itemId', requirePositiveId);
    this.updateItemMetadata = a.byIdBody('updateItemMetadata', 'itemId', requirePositiveId);
    this.listMetadataProviders = a.noArgs('listMetadataProviders');
    this.updateEdition = a.byIdBody('updateEdition', 'itemId', requirePositiveId);
    this.reprobeAsset = a.byId('reprobeMediaAsset', 'assetId', requirePositiveId);
    this.analyzeAsset = a.byId('analyzeMediaAsset', 'assetId', requirePositiveId);
    this.rescrapeItem = a.byId('rescrapeCatalogItem', 'itemId', requirePositiveId);
    this.reimportItemSidecars = a.byId('reimportCatalogItemSidecars', 'itemId', requirePositiveId);
  }

  hasSession(): boolean {
    return this.http.hasAuth();
  }

  setSession(credential: string | null): void {
    this.http.setToken(credential);
    if (!credential) {
      this.http.setCookieAuth(false);
    }
  }

  clearSession(): void {
    this.http.setToken(null);
    this.http.setCookieAuth(false);
  }

  setUnauthorizedHandler(handler: (() => void) | undefined): void {
    this.http.setUnauthorizedHandler(handler);
  }

  getEventsUrl(locationOrigin?: string): string | null {
    return this.http.buildEventsUrl(locationOrigin);
  }

  getMe(signal?: AbortSignal, opts?: { suppressUnauthorized?: boolean }): Promise<MeResponse> {
    return this.v1('getCurrentUser', {
      options: {
        signal,
        ...(opts?.suppressUnauthorized ? { suppressUnauthorized: true } : {}),
      },
    });
  }

  getAuthEpoch(): number {
    return this.http.getAuthEpoch();
  }

  /**
   * Probes GET /api/v1/auth/me via the same-origin HttpOnly goby_session cookie
   * so admins stay logged in across reloads and share the Player (/) session
   * without persisting any secret in browser storage.
   */
  async restoreSession(signal?: AbortSignal): Promise<User | null> {
    const startEpoch = this.http.getAuthEpoch();
    try {
      const me = await this.v1('getCurrentUser', {
        options: { signal, suppressUnauthorized: true },
      });
      if (signal?.aborted || this.http.getAuthEpoch() !== startEpoch) {
        return null;
      }
      if (me.user.role !== 'admin') {
        this.http.setCookieAuth(false);
        return null;
      }
      this.http.setCookieAuth(true);
      return me.user;
    } catch {
      return null;
    }
  }

  private trackLogoutPromise(req: Promise<unknown>): void {
    const settled = req.then(
      () => undefined,
      () => undefined,
    );
    const prev = this.pendingLogout;
    const combined = (
      prev ? Promise.all([prev, settled]).then(() => undefined) : settled
    ).finally(() => {
      if (this.pendingLogout === combined) {
        this.pendingLogout = null;
      }
    });
    this.pendingLogout = combined;
  }

  private async revokeTransientSession(accessToken: string): Promise<void> {
    if (!accessToken) {
      return;
    }
    const req = this.v1('logoutNative', {
      options: {
        anonymous: true,
        suppressUnauthorized: true,
        keepalive: true,
        headers: { Authorization: `Bearer ${accessToken}` },
      },
    });
    this.trackLogoutPromise(req);
    await req.catch(() => {});
  }

  private async waitForPendingLogout(signal?: AbortSignal): Promise<void> {
    while (this.pendingLogout) {
      if (signal?.aborted) {
        const err = new Error('The operation was aborted.');
        err.name = 'AbortError';
        throw err;
      }
      await this.pendingLogout;
    }
  }

  async login(
    username: string,
    password: string,
    opts: { clientName?: string; deviceId?: string; signal?: AbortSignal } = {},
  ): Promise<LoginResponse> {
    const startEpoch = this.http.getAuthEpoch();
    await this.waitForPendingLogout(opts.signal);
    if (opts.signal?.aborted || this.http.getAuthEpoch() !== startEpoch) {
      const err = new Error('The operation was aborted.');
      err.name = 'AbortError';
      throw err;
    }
    const res = await this.v1('loginNative', {
      body: {
        username: username.trim(),
        password,
        client_name: opts.clientName ?? 'goby-admin-web',
        device_id: opts.deviceId ?? 'admin-browser',
        require_admin: true,
      },
      options: { signal: opts.signal, anonymous: true },
    });
    if (opts.signal?.aborted || this.http.getAuthEpoch() !== startEpoch) {
      await this.revokeTransientSession(res.access_token);
      const err = new Error('The operation was aborted.');
      err.name = 'AbortError';
      throw err;
    }
    this.http.setToken(res.access_token);
    this.http.setCookieAuth(true);
    return res;
  }

  async loginWithPasskey(
    opts: { clientName?: string; deviceId?: string; signal?: AbortSignal } = {},
  ): Promise<LoginResponse> {
    assertPasskeySupported();
    const startEpoch = this.http.getAuthEpoch();
    const challenge = await this.v1('beginPasskeyLogin', {
      body: {},
      options: { signal: opts.signal, anonymous: true },
    });
    if (opts.signal?.aborted || this.http.getAuthEpoch() !== startEpoch) {
      const err = new Error('The operation was aborted.');
      err.name = 'AbortError';
      throw err;
    }
    const credential = await getPasskeyCredential(challenge.options, opts.signal);
    if (opts.signal?.aborted || this.http.getAuthEpoch() !== startEpoch) {
      const err = new Error('The operation was aborted.');
      err.name = 'AbortError';
      throw err;
    }
    await this.waitForPendingLogout(opts.signal);
    if (opts.signal?.aborted || this.http.getAuthEpoch() !== startEpoch) {
      const err = new Error('The operation was aborted.');
      err.name = 'AbortError';
      throw err;
    }
    const res = await this.v1('finishPasskeyLogin', {
      body: {
        challenge_id: challenge.challenge_id,
        credential,
        client_name: opts.clientName ?? 'goby-admin-web',
        device_id: opts.deviceId ?? 'admin-browser',
        require_admin: true,
      },
      options: { signal: opts.signal, anonymous: true },
    });
    if (opts.signal?.aborted || this.http.getAuthEpoch() !== startEpoch) {
      await this.revokeTransientSession(res.access_token);
      const err = new Error('The operation was aborted.');
      err.name = 'AbortError';
      throw err;
    }
    this.http.setToken(res.access_token);
    this.http.setCookieAuth(true);
    return res;
  }

  async logout(): Promise<void> {
    const hadAuth = this.http.hasAuth();
    const token = this.http.getToken();
    // Clear local credentials before awaiting network so a slow logout never
    // wipes out a newer admin session established while logoutNative is in flight.
    this.clearSession();
    if (!hadAuth) {
      return;
    }
    const req = this.v1('logoutNative', {
      options: {
        anonymous: true,
        suppressUnauthorized: true,
        keepalive: true,
        ...(token ? { headers: { Authorization: `Bearer ${token}` } } : {}),
      },
    });
    this.trackLogoutPromise(req);
    await req;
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
    this.http.setCookieAuth(true);
    return res;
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

  async resetUserPassword(userId: number, password: string, signal?: AbortSignal) {
    return this.admin('resetUserPassword', {
      path: { userId: requirePositiveId(userId) },
      body: { password },
      options: { signal },
    });
  }

  createLibrary(req: CreateLibraryInput) {
    return this.admin('createLibrary', {
      body: {
        name: req.name.trim(),
        kind: req.kind,
        storage_uri: req.storage_uri.trim(),
        ...(req.auto_poster_enabled !== undefined ? { auto_poster_enabled: req.auto_poster_enabled } : {}),
        ...(req.auto_preview_enabled !== undefined ? { auto_preview_enabled: req.auto_preview_enabled } : {}),
      },
    });
  }

  async updateLibrary(libraryId: number, req: UpdateLibraryInput) {
    const payload: UpdateLibraryInput = {};
    if (req.name !== undefined) payload.name = req.name.trim();
    if (req.default_ordering_scheme) payload.default_ordering_scheme = req.default_ordering_scheme;
    if (req.auto_poster_enabled !== undefined) payload.auto_poster_enabled = req.auto_poster_enabled;
    if (req.auto_preview_enabled !== undefined) payload.auto_preview_enabled = req.auto_preview_enabled;
    return this.admin('updateLibrary', {
      path: { libraryId: requirePositiveId(libraryId) },
      body: payload,
    });
  }

  async backfillLibraryMedia(
    libraryId: number,
    req: { posters?: boolean; previews?: boolean; force?: boolean },
  ) {
    return this.admin('backfillLibraryMedia', {
      path: { libraryId: requirePositiveId(libraryId) },
      body: req,
    });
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

  getPlaybackDiagnostics(limit = 50, signal?: AbortSignal) {
    return this.admin('getPlaybackDiagnostics', {
      query: { limit: positiveInt(limit) ?? 50 },
      options: { signal },
    });
  }

  searchCatalog(
    query: string,
    opts: { limit?: number; kinds?: CanonicalKind[] } = {},
    signal?: AbortSignal,
  ): Promise<ItemListResponse> {
    return this.v1('searchCatalog', {
      query: { q: query.trim(), limit: positiveInt(opts.limit), kinds: opts.kinds },
      options: { signal },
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

  async searchMetadataCandidates(
    query: string,
    opts: { kind?: CanonicalKind; year?: number; provider?: string; language?: string } = {},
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
      body: { target_item_id: req.target_item_id, source_item_ids: req.source_item_ids },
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
