// Clean-room Goby Admin API v1 client.
// Strictly targets /admin/v1/*, /api/v1/auth/*, /api/v1/search, and /healthz.
// Bearer credentials stay in volatile process/React memory only and are never
// written to browser storage.

export type UserRole = 'admin' | 'user';

export interface AdminUser {
  id: number;
  username: string;
  role: UserRole;
  disabled: boolean;
  max_parental_rating?: number | null;
  blocked_tags?: string[];
  max_bitrate_bps: number;
  max_active_sessions: number;
  allow_transcode: boolean;
  allow_download: boolean;
  ui_prefs?: Record<string, unknown>;
  policy_version: number;
  allowed_libraries?: number[];
  created_at: string;
  updated_at: string;
}

export interface LoginResponse {
  access_token: string;
  token_type: string;
  session_id: number;
  user: AdminUser;
}

export interface HealthResponse {
  status: string;
  node_id: string;
}

export interface UsersResponse {
  users: AdminUser[];
  total: number;
}

export interface CreateUserRequest {
  username: string;
  password: string;
  role?: UserRole;
  disabled?: boolean;
  max_parental_rating?: number | null;
  blocked_tags?: string[];
  max_bitrate_bps?: number;
  max_active_sessions?: number;
  allow_transcode?: boolean;
  allow_download?: boolean;
  ui_prefs?: Record<string, unknown>;
  allowed_libraries?: number[];
}

export interface UpdateUserPolicyRequest {
  role?: UserRole;
  max_parental_rating?: number | null;
  clear_max_parental?: boolean;
  blocked_tags?: string[];
  max_bitrate_bps?: number;
  max_active_sessions?: number;
  allow_transcode?: boolean;
  allow_download?: boolean;
  ui_prefs?: Record<string, unknown>;
  allowed_libraries?: number[];
}

export interface UserSession {
  id: number;
  client_name?: string;
  device_id?: string;
  protocol: string;
  expires_at: string;
  last_seen_at: string;
}

export interface UserSessionsResponse {
  sessions: UserSession[];
}

export type LibraryKind = 'movie' | 'tv' | 'music' | 'mixed';

export interface LibrarySummary {
  id: number;
  name: string;
  kind: LibraryKind;
  storage_uri: string;
  item_count: number;
  default_ordering_scheme?: OrderingScheme;
}

export interface LibrariesResponse {
  libraries: LibrarySummary[];
  total: number;
}

export interface CreateLibraryRequest {
  name: string;
  kind: LibraryKind;
  storage_uri: string;
}

export interface UpdateLibraryRequest {
  name: string;
  default_ordering_scheme?: OrderingScheme;
}

export interface SetupStatusResponse {
  initialized: boolean;
}

export interface InitializeSetupRequest {
  username: string;
  password: string;
  library_name?: string;
  library_kind?: LibraryKind;
  library_path?: string;
}

export interface InitializeSetupResponse {
  access_token: string;
  token_type: string;
  session_id: number;
  user: AdminUser;
  library?: LibrarySummary;
  scan_job_id?: number;
}

export interface ScanLibraryRequest {
  force?: boolean;
  prefix?: string;
}

export interface ScanLibraryResponse {
  job_id: number;
  kind: string;
  library_id: number;
  prefix?: string;
  enqueued: boolean;
}

export interface BackgroundJob {
  id: number;
  kind: string;
  resource_key: string;
  priority: number;
  state: string;
  attempts: number;
  max_attempts: number;
  created_at: string;
  updated_at: string;
}

export interface JobsResponse {
  jobs: BackgroundJob[];
}

export interface ActiveStream {
  session_id: number;
  user_id: number;
  item_id: number;
  asset_id: number;
  tier: string;
  position_ms: number;
  paused: boolean;
  node_id: string;
  updated_at: number;
}

export interface ActivePlaybackResponse {
  streams: ActiveStream[];
  total: number;
}

export interface PlaybackDecisionSummary {
  total_plans: number;
  by_tier: Record<string, number>;
  by_reason: Record<string, number>;
}

export interface PlaybackDecisionTrace {
  timestamp: string;
  protocol: string;
  user_id: number;
  session_id: number;
  item_id: number;
  asset_id: number;
  tier: string;
  profile_hash: string;
  transcode_reason?: string;
  subtitle_delivery: string;
  source_video_codec?: string;
  source_width?: number;
  source_height?: number;
  source_hdr?: boolean;
  target_video_codec?: string;
  target_width?: number;
  target_height?: number;
  target_bitrate_bps?: number;
  target_audio_codec?: string;
  target_bit_depth?: number;
  tone_map_sdr?: boolean;
  plan_duration_us: number;
}

export interface PlaybackDiagnosticsResponse {
  summary: PlaybackDecisionSummary;
  recent: PlaybackDecisionTrace[];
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

export interface CodecCap {
  codec: string;
  profiles?: string[];
  max_bit_depth: number;
  chroma?: string[];
}

export interface FilterCap {
  scale_vaapi: boolean;
  deinterlace_vaapi: boolean;
  vulkan_libplacebo: boolean;
  vulkan_yadif: boolean;
}

export interface HardwareMatrix {
  backend: string;
  device_path?: string;
  vendor?: string;
  decode?: CodecCap[];
  encode?: CodecCap[];
  filters: FilterCap;
}

export interface WorkerRecord {
  worker_id: string;
  advertise_url: string;
  capabilities: HardwareMatrix;
  encode_slots: number;
  free_slots: number;
  ewma_load: number;
  draining: boolean;
  last_heartbeat_at: string;
}

export interface WorkersResponse {
  workers: WorkerRecord[];
  total: number;
}

export type CanonicalKind =
  | 'movie'
  | 'series'
  | 'season'
  | 'episode'
  | 'album'
  | 'track'
  | 'other';

export type OrderingScheme = 'aired' | 'dvd' | 'absolute' | 'custom';

export interface MetadataOrdering {
  scheme: OrderingScheme;
  group_num?: number;
  item_num?: number;
}

export interface MetadataEntityRef {
  kind: 'person' | 'genre' | 'studio' | 'network' | 'tag';
  name: string;
  role?: string;
  character?: string;
  sort_order?: number;
}

export interface CanonicalMetadata {
  format: string;
  version: number;
  kind: CanonicalKind | '';
  canonical_key?: string;
  title?: string;
  sort_title?: string;
  original_title?: string;
  overview?: string;
  tagline?: string;
  release_year?: number;
  premiere_date?: string;
  parental_rating?: string;
  community_rating?: number;
  orderings?: MetadataOrdering[];
  genres?: string[];
  tags?: string[];
  studios?: string[];
  external_ids?: Record<string, string>;
  ratings?: Record<string, number>;
  entities?: MetadataEntityRef[];
  artwork?: Record<string, string>;
  extra?: Record<string, unknown>;
}

export interface MetadataDocument {
  item_id: number;
  metadata: CanonicalMetadata;
  locked_fields: string[];
}

export interface UpdateMetadataRequest {
  metadata: CanonicalMetadata;
  lock_fields?: string[];
}

export type MetadataFormat = 'goby' | 'emby_nfo' | 'plex';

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

interface ErrorEnvelope {
  error?: {
    code?: string;
    message?: string;
  };
}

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

  async listUsers(): Promise<UsersResponse> {
    return this.requestJson<UsersResponse>('GET', '/admin/v1/users');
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

  async enableUser(userId: number): Promise<AdminUser> {
    return this.requestJson<AdminUser>('POST', `/admin/v1/users/${encodeId(userId)}/enable`);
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
    const payload: UpdateLibraryRequest = {
      name: req.name.trim(),
    };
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

  async listJobs(limit = 50): Promise<JobsResponse> {
    const safeLimit = Number.isFinite(limit) && limit > 0 ? Math.floor(limit) : 50;
    return this.requestJson<JobsResponse>('GET', `/admin/v1/jobs?limit=${safeLimit}`);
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
    body: string | undefined,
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
      const parsed = JSON.parse(raw) as ErrorEnvelope;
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
