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
} from '../../../shared/httpClient.ts';
import {
  ADMIN_V1_OPERATION_SPECS,
  type AdminV1Operations,
  type CanonicalMetadata,
  type CreateLibraryInput,
  type CreateUserRequest,
  type EditionState,
  type EditionUpdate,
  type HealthResponse,
  type InitializeSetupRequest,
  type InitializeSetupResponse,
  type JobSummary,
  type LibrarySummary,
  type MediaDiagnosticsReport,
  type MergeItemsRequest,
  type MergeItemsResult,
  type MetadataDocument,
  type ReprobeLibraryRequest,
  type ScanLibraryRequest,
  type ScrapeMetadataRequest,
  type SplitVersionRequest,
  type SplitVersionResult,
  type UnlockMetadataFieldsRequest,
  type UpdateLibraryInput,
  type UpdateMetadataRequest,
  type UpdatePolicyRequest,
  type User,
  type UserSessionSummary,
  type WebhookIngestRequest,
} from '../../../shared/generated/adminV1Types.ts';
import {
  V1_OPERATION_SPECS,
  type ItemDetail,
  type ItemSummary,
  type LoginResponse as V1LoginResponse,
  type MediaAsset,
  type MediaStream,
  type MediaVersion,
  type V1Operations,
} from '../../../shared/nativeSdk.ts';

export { ADMIN_V1_OPERATION_SPECS, ApiError };
export type { FetchFn };
export type * from '../../../shared/generated/adminV1Types.ts';
export type LoginResponse = Omit<V1LoginResponse, 'user'> & { user: AdminUser };

export type AdminUser = User;
export type UserRole = AdminUser['role'];
export type UserStatusFilter = NonNullable<
  AdminV1Operations['listUsers']['queryParams']['status']
>;
export type ListUsersOptions = AdminV1Operations['listUsers']['queryParams'];
export type ListJobsOptions = AdminV1Operations['listJobs']['queryParams'];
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

export type CatalogMediaStream = MediaStream;

export type CatalogMediaAsset = Omit<MediaAsset, 'mtime_ns' | 'media_revision'> & {
  mtime_ns?: number;
  media_revision?: number;
};

export interface CatalogMediaVersion extends EditionState, Omit<MediaVersion, 'assets'> {
  assets?: CatalogMediaAsset[];
}

export type CatalogSearchItem = Omit<ItemSummary, 'kind' | 'sort_title' | 'user_state'> & {
  kind: CanonicalKind;
  sort_title?: string;
  user_state?: ItemSummary['user_state'];
};

export interface CatalogSearchResponse {
  items: CatalogSearchItem[];
  total: number;
}

export type CatalogItemDetail = Omit<
  ItemDetail,
  'kind' | 'sort_title' | 'user_state' | 'versions'
> & {
  kind: CanonicalKind;
  sort_title?: string;
  user_state?: ItemDetail['user_state'];
  versions?: CatalogMediaVersion[];
};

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
  private readonly adminOp: OperationCaller<AdminV1Operations>;
  private readonly v1Op: OperationCaller<V1Operations>;

  constructor(baseUrl = '', fetchImpl?: FetchFn) {
    this.http = new HttpClient({
      baseUrl,
      fetchImpl,
      createError: (status, code, message) => new AdminApiError(status, code, message),
    });
    this.adminOp = this.http.op<AdminV1Operations>(ADMIN_V1_OPERATION_SPECS);
    this.v1Op = this.http.op<V1Operations>(V1_OPERATION_SPECS);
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
    const res = (await this.v1Op('loginNative', {
      body: {
        username: username.trim(),
        password,
        client_name: opts.clientName ?? 'goby-admin-web',
        device_id: opts.deviceId ?? 'admin-browser',
      },
      options: { anonymous: true },
    })) as LoginResponse;
    this.http.setToken(res.access_token);
    return res;
  }

  async logout(): Promise<void> {
    try {
      if (this.http.hasToken()) {
        await this.v1Op('logoutNative');
      }
    } finally {
      this.http.setToken(null);
    }
  }

  getSetupStatus() {
    return this.adminOp('getSetupStatus', { options: { anonymous: true } });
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
    const res = await this.adminOp('initializeSetup', {
      body: payload,
      options: { anonymous: true },
    });
    this.http.setToken(res.access_token);
    return res;
  }

  getHealth() {
    return this.adminOp('getHealthz', { options: { anonymous: true } });
  }

  listUsers(options?: ListUsersOptions) {
    return this.adminOp('listUsers', {
      query: {
        q: trimNonEmpty(options?.q),
        role: options?.role,
        status: options?.status,
        limit: positiveInt(options?.limit),
        cursor: trimNonEmpty(options?.cursor),
      },
    });
  }

  createUser(req: CreateUserRequest) {
    return this.adminOp('createUser', { body: req });
  }

  async updateUserPolicy(userId: number, req: UpdateUserPolicyRequest) {
    return this.adminOp('updateUserPolicy', { path: { userId: requirePositiveId(userId) }, body: req });
  }

  async disableUser(userId: number) {
    return this.adminOp('disableUser', { path: { userId: requirePositiveId(userId) } });
  }

  async enableUser(userId: number) {
    return this.adminOp('enableUser', { path: { userId: requirePositiveId(userId) } });
  }

  async resetUserPassword(userId: number, password: string) {
    return this.adminOp('resetUserPassword', {
      path: { userId: requirePositiveId(userId) },
      body: { password },
    });
  }

  async listUserSessions(userId: number) {
    return this.adminOp('listUserSessions', { path: { userId: requirePositiveId(userId) } });
  }

  async revokeSession(sessionId: number) {
    return this.adminOp('revokeSession', { path: { sessionId: requirePositiveId(sessionId) } });
  }

  listLibraries() {
    return this.adminOp('listLibraries');
  }

  createLibrary(req: CreateLibraryRequest) {
    return this.adminOp('createLibrary', {
      body: {
        name: req.name.trim(),
        kind: req.kind,
        storage_uri: req.storage_uri.trim(),
      },
    });
  }

  async updateLibrary(libraryId: number, req: UpdateLibraryRequest) {
    const payload: UpdateLibraryRequest = {};
    if (req.name !== undefined) {
      payload.name = req.name.trim();
    }
    if (req.default_ordering_scheme) {
      payload.default_ordering_scheme = req.default_ordering_scheme;
    }
    return this.adminOp('updateLibrary', {
      path: { libraryId: requirePositiveId(libraryId) },
      body: payload,
    });
  }

  async deleteLibrary(libraryId: number) {
    return this.adminOp('deleteLibrary', { path: { libraryId: requirePositiveId(libraryId) } });
  }

  async enqueueLibraryScan(libraryId: number, req: ScanLibraryRequest = {}) {
    const payload: ScanLibraryRequest = {};
    if (req.force !== undefined) {
      payload.force = req.force;
    }
    const trimmedPrefix = trimNonEmpty(req.prefix);
    if (trimmedPrefix) {
      payload.prefix = trimmedPrefix;
    }
    return this.adminOp('enqueueLibraryScan', {
      path: { libraryId: requirePositiveId(libraryId) },
      body: payload,
    });
  }

  triggerLibraryScan(libraryId: number, req: ScanLibraryRequest = {}) {
    return this.enqueueLibraryScan(libraryId, req);
  }

  listJobs(opts: number | ListJobsOptions = 50) {
    const normalized: ListJobsOptions = typeof opts === 'number' ? { limit: opts } : opts;
    return this.adminOp('listJobs', {
      query: {
        limit: positiveInt(normalized.limit) ?? 50,
        state: normalized.state,
        kind: trimNonEmpty(normalized.kind),
      },
    });
  }

  listActivePlayback() {
    return this.adminOp('listActivePlayback');
  }

  getPlaybackDiagnostics(limit = 50) {
    return this.adminOp('getPlaybackDiagnostics', {
      query: { limit: positiveInt(limit) ?? 50 },
    });
  }

  async stopActiveStream(sessionId: number) {
    return this.adminOp('stopActivePlaybackSession', {
      path: { sessionId: requirePositiveId(sessionId) },
    });
  }

  searchCatalog(
    query: string,
    opts: { limit?: number; kinds?: CanonicalKind[] } = {},
  ): Promise<CatalogSearchResponse> {
    return this.v1Op('searchCatalog', {
      query: {
        q: query.trim(),
        limit: positiveInt(opts.limit),
        kinds: opts.kinds,
      },
    });
  }

  async getCatalogItem(itemId: number): Promise<CatalogItemDetail> {
    return (await this.v1Op('getItemDetail', {
      path: { itemId: requirePositiveId(itemId) },
    })) as CatalogItemDetail;
  }

  async getItemMetadata(itemId: number) {
    return this.adminOp('getItemMetadata', { path: { itemId: requirePositiveId(itemId) } });
  }

  async updateItemMetadata(itemId: number, req: UpdateMetadataRequest) {
    return this.adminOp('updateItemMetadata', {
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

  listMetadataProviders() {
    return this.adminOp('listMetadataProviders');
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
    return this.adminOp('searchMetadataCandidates', {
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
    if (req.unlock_all !== undefined) {
      payload.unlock_all = req.unlock_all;
    }
    return this.adminOp('scrapeItemMetadata', {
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
    if (fields.length > 0) {
      payload.fields = fields;
    }
    if (req.unlock_all) {
      payload.unlock_all = true;
    }
    return this.adminOp('unlockItemMetadataFields', {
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
    return this.adminOp('deleteItemArtwork', {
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
    return this.adminOp('mergeCatalogItems', {
      body: {
        target_item_id: req.target_item_id,
        source_item_ids: req.source_item_ids,
      },
    });
  }

  async updateEdition(itemId: number, change: EditionUpdate) {
    return this.adminOp('updateEdition', {
      path: { itemId: requirePositiveId(itemId) },
      body: change,
    });
  }

  async splitVersion(itemId: number, req: SplitVersionRequest) {
    const validItemId = requirePositiveId(itemId);
    requirePositiveId(req.version_id);
    const payload: SplitVersionRequest = { version_id: req.version_id };
    const trimmedTitle = trimNonEmpty(req.title);
    if (trimmedTitle) {
      payload.title = trimmedTitle;
    }
    return this.adminOp('splitCatalogItemVersion', {
      path: { itemId: validItemId },
      body: payload,
    });
  }

  triggerWebhookIngest(payload: WebhookIngestRequest, webhookToken?: string) {
    const trimmedToken = trimNonEmpty(webhookToken);
    return this.adminOp('webhookIngest', {
      body: payload,
      options: {
        anonymous: Boolean(trimmedToken),
        headers: trimmedToken ? { 'X-Webhook-Token': trimmedToken } : undefined,
      },
    });
  }

  async getMediaDiagnostics(opts: GetMediaDiagnosticsOptions = {}) {
    return this.adminOp('getMediaDiagnostics', {
      query: {
        library_id: opts.libraryId !== undefined ? requirePositiveId(opts.libraryId) : undefined,
        category: opts.category,
        kind: trimNonEmpty(opts.kind) as CanonicalKind | undefined,
        q: trimNonEmpty(opts.q),
        limit: positiveInt(opts.limit),
        offset: nonNegativeInt(opts.offset),
      },
    });
  }

  async reprobeAsset(assetId: number) {
    return this.adminOp('reprobeMediaAsset', {
      path: { assetId: requirePositiveId(assetId) },
    });
  }

  async reprobeLibrary(libraryId: number, opts: ReprobeLibraryRequest = {}) {
    const payload: ReprobeLibraryRequest = {};
    if (opts.scope) {
      payload.scope = opts.scope;
    }
    const limit = positiveInt(opts.limit);
    if (limit !== undefined) {
      payload.limit = limit;
    }
    return this.adminOp('reprobeLibraryAssets', {
      path: { libraryId: requirePositiveId(libraryId) },
      body: payload,
    });
  }

  async rescrapeItem(itemId: number) {
    return this.adminOp('rescrapeCatalogItem', {
      path: { itemId: requirePositiveId(itemId) },
    });
  }

  async reimportItemSidecars(itemId: number) {
    return this.adminOp('reimportCatalogItemSidecars', {
      path: { itemId: requirePositiveId(itemId) },
    });
  }

  getMetrics(): Promise<string> {
    const spec = ADMIN_V1_OPERATION_SPECS.getAdminMetrics;
    return this.http.requestText(spec.method, spec.path, {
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
