// Protocol-neutral Native API v1 and MediaPlane v1 TypeScript SDK.
// Zero Emby coupling: all timestamps/durations are in milliseconds and IDs are int64 numbers.

import type {
  ChangePasswordRequest,
  Collection,
  CollectionCreateRequest,
  CollectionDetail as GeneratedCollectionDetail,
  CollectionEntry as GeneratedCollectionEntry,
  CollectionItemsRequest,
  CollectionListResponse as GeneratedCollectionListResponse,
  CollectionShare as GeneratedCollectionShare,
  CollectionShareRequest,
  CollectionUpdateRequest,
  ErrorEnvelope,
  ItemDownloadResponse,
  LoginRequest,
  LoginResponse,
  MeResponse,
  PlaybackProgressRequest,
  PlaybackSessionResponse as GeneratedPlaybackSessionResponse,
  PlaybackStopRequest,
  RealtimeEvent,
  UpdatePreferencesRequest,
  UploadExternalSubtitleRequest,
  UpsertMarkerRequest,
  User as GeneratedUser,
  UserSessionItem,
  UserSessionsResponse,
  V1OperationId,
  V1Operations,
  V1RouteKey,
  V1Routes,
  WorkerHeartbeatRequest,
  WorkerRegisterRequest,
} from './generated/v1Types.ts';

export type {
  ChangePasswordRequest,
  Collection,
  CollectionCreateRequest,
  CollectionItemsRequest,
  CollectionShareRequest,
  CollectionUpdateRequest,
  ErrorEnvelope,
  GeneratedCollectionDetail,
  GeneratedCollectionEntry,
  GeneratedCollectionListResponse,
  GeneratedCollectionShare,
  ItemDownloadResponse,
  LoginRequest,
  LoginResponse,
  MeResponse,
  PlaybackProgressRequest,
  PlaybackStopRequest,
  RealtimeEvent,
  UpdatePreferencesRequest,
  UploadExternalSubtitleRequest,
  UpsertMarkerRequest,
  UserSessionItem,
  UserSessionsResponse,
  V1OperationId,
  V1Operations,
  V1RouteKey,
  V1Routes,
  WorkerHeartbeatRequest,
  WorkerRegisterRequest,
};

export type CollectionKind = NonNullable<Collection['kind']>;
export type CollectionVisibility = NonNullable<Collection['visibility']>;

export type NativeUser = GeneratedUser;
export type UserRole = NativeUser['role'];

export type ItemKind =
  | 'movie'
  | 'series'
  | 'season'
  | 'episode'
  | 'album'
  | 'track'
  | 'other';

export type LibraryKind = 'movie' | 'tv' | 'music' | 'mixed';

export type OrderingScheme = 'aired' | 'dvd' | 'absolute' | 'custom';

export type SortField =
  | 'sort_title'
  | 'added_at'
  | 'premiere_date'
  | 'community_rating';

export interface UserItemSummary {
  watched: boolean;
  position_ms: number;
  play_count: number;
  favorite: boolean;
  last_played_unix: number;
  unplayed_count: number;
  played_percent: number;
}

export interface ItemSummary {
  id: number;
  library_id: number;
  kind: ItemKind;
  title: string;
  sort_title: string;
  original_title?: string;
  release_year?: number;
  premiere_date?: string;
  parental_rating?: number;
  community_rating?: number;
  added_at_unix?: number;
  poster_blob_key?: string;
  backdrop_blob_key?: string;
  poster_url?: string;
  backdrop_url?: string;
  duration_ms?: number;
  series_id?: number;
  parent_id?: number;
  group_num?: number;
  item_num?: number;
  tags?: string[];
  user_state: UserItemSummary;
}

export interface MediaStream {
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
  sample_rate?: number;
  language?: string;
  title?: string;
  is_default?: boolean;
  is_forced?: boolean;
  is_external?: boolean;
  blob_key?: string;
}

export interface MediaAsset {
  id: number;
  version_id: number;
  part_index: number;
  library_id: number;
  rel_path: string;
  file_size: number;
  mtime_ns: number;
  fingerprint?: string;
  container?: string;
  duration_ms: number;
  bitrate_bps: number;
  media_revision: number;
  status: string;
  probe_source: string;
  streams?: MediaStream[];
}

export interface MediaVersion {
  id: number;
  item_id: number;
  label: string;
  is_default: boolean;
  assets?: MediaAsset[];
}

export interface EntityCredit {
  entity_id: number;
  kind: string;
  name: string;
  role?: string;
  character_name?: string;
  sort_order: number;
  image_blob_key?: string;
  image_url?: string;
}

export interface MediaMarker {
  asset_id: number;
  kind: string;
  start_ms: number;
  end_ms: number;
  title?: string;
  source?: string;
}

export interface ItemDetail extends ItemSummary {
  overview?: string;
  tagline?: string;
  genres?: string[];
  studios?: string[];
  external_ids?: Record<string, string>;
  ratings?: Record<string, number>;
  artwork_urls?: Record<string, string>;
  versions?: MediaVersion[];
  entities?: EntityCredit[];
  markers?: MediaMarker[];
}

export interface LibraryView {
  id: number;
  name: string;
  kind: LibraryKind;
  item_count: number;
  default_ordering?: OrderingScheme;
}

export interface HomeResponse {
  views: LibraryView[];
  resume: ItemSummary[];
  next_up: ItemSummary[];
  latest: ItemSummary[];
}

export interface ItemPageResponse {
  items: ItemSummary[];
  total: number;
  offset: number;
  limit: number;
}

export interface ItemListResponse {
  items: ItemSummary[];
  total: number;
}

export type DeliveryTier = NonNullable<GeneratedPlaybackSessionResponse['tier']>;

export type SubtitleDelivery = 'none' | 'external' | 'burn_in';

export interface ClientCapability {
  containers: string[];
  video_codecs: string[];
  audio_codecs: string[];
  max_width?: number;
  max_height?: number;
  max_bitrate_bps?: number;
  max_audio_channels?: number;
  supports_hdr?: boolean;
  supports_dv?: boolean;
  supports_10bit?: boolean;
  client_ass?: boolean;
  client_pgs?: boolean;
  client_vobsub?: boolean;
  client_vtt?: boolean;
  client_wasm_audio_codecs?: string[];
  prefer_cmaf_hls?: boolean;
  prefer_parallel_buffering?: boolean;
  supports_direct_ranges?: boolean;
  require_audio_selection?: boolean;
}

export interface RenditionInfo {
  name: string;
  width: number;
  height: number;
  bitrate_bps: number;
}

export interface CapabilityFeatures {
  cmaf_remux: boolean;
  demuxed_hybrid: boolean;
  window_transcode: boolean;
  signed_tickets: boolean;
  external_subtitles: boolean;
  single_rtt_bootstrap: boolean;
}

export interface CapabilitiesResponse {
  parallel_limit?: number;
  api_version: string;
  media_base_path: string;
  ticket_query_param: string;
  ticket_max_ttl_ms: number;
  grid_duration_ms: number;
  supported_tiers: DeliveryTier[];
  rendition_ladder: RenditionInfo[];
  features: CapabilityFeatures;
}

export interface AudioTrackDTO {
  index: number;
  codec: string;
  channels?: number;
  channel_layout?: string;
  sample_rate?: number;
  language?: string;
  title?: string;
  is_default: boolean;
}

export interface SubtitleTrackDTO {
  index: number;
  codec: string;
  language?: string;
  title?: string;
  is_default: boolean;
  is_forced: boolean;
  is_external: boolean;
  blob_key?: string;
  url?: string;
  manifest_url?: string;
  font_urls?: string[];
}

export interface MarkerDTO {
  kind: string;
  start_ms: number;
  end_ms: number;
  title?: string;
  source?: string;
}

export interface PlaybackSessionRequest {
  track_source_asset_id?: number;
  selection?: 'auto' | 'version' | 'asset';
  playback_id?: string;
  create_op_id?: string;
  intent_revision?: number;
  item_id: number;
  version_id?: number;
  asset_id?: number;
  preferred_audio_idx?: number;
  preferred_sub_idx?: number;
  require_subtitle?: boolean;
  start_position_ms?: number;
  force_transcode?: boolean;
  client: ClientCapability;
}

export interface NativeStreamTrackDTO {
  codec: string;
  init_url: string;
  segment_url_template: string;
  seek_url_template?: string;
  timestamp_offset_ms?: number;
  wasm_raw?: boolean;
  channels?: number;
}

export interface NativeStreamVideoVariantDTO {
  id: string;
  label: string;
  width: number;
  height: number;
  bitrate_bps: number;
  codec: string;
  init_url: string;
  segment_url_template: string;
  seek_url_template?: string;
  timestamp_offset_ms?: number;
}

export interface NativeStreamAudioTrackDTO {
  index: number;
  codec: string;
  channels?: number;
  language?: string;
  title?: string;
  is_default: boolean;
  init_url: string;
  segment_url_template: string;
  seek_url_template?: string;
  timestamp_offset_ms?: number;
  wasm_raw?: boolean;
}

export interface NativeStreamManifestDTO {
  preroll_ms?: number;
  duration_ms: number;
  grid_duration_ms: number;
  video?: NativeStreamTrackDTO;
  audio?: NativeStreamTrackDTO;
  video_variants?: NativeStreamVideoVariantDTO[];
  audio_tracks?: NativeStreamAudioTrackDTO[];
}

export interface PlaybackSessionResponse {
  parallel_limit?: number;
  playback_id: string;
  intent_revision: number;
  plan_revision: number;
  part_version_id?: number;
  part_offset_ms?: number;
  part_duration_ms?: number;
  source_start_ms?: number;
  session_id: number;
  item_id: number;
  asset_id: number;
  media_revision: number;
  tier: DeliveryTier;
  profile_hash: string;
  stream_url: string;
  native_stream?: NativeStreamManifestDTO;
  ticket: string;
  expires_at_unix_ms: number;
  duration_ms: number;
  position_ms: number;
  grid_duration_ms: number;
  selected_audio_idx: number;
  selected_sub_idx: number;
  subtitle_delivery: SubtitleDelivery;
  transcode_reason?: string;
  audio_tracks: AudioTrackDTO[];
  subtitle_tracks: SubtitleTrackDTO[];
  font_urls?: string[];
  markers: MarkerDTO[];
}

export interface PlaystateResponse {
  item_id: number;
  watched: boolean;
  position_ms: number;
  play_count: number;
  favorite: boolean;
  last_played_unix: number;
}

export interface BrowseLibraryOptions {
  kind?: ItemKind;
  sort_by?: SortField;
  desc?: boolean;
  offset?: number;
  limit?: number;
  genre?: string | string[];
  tag?: string | string[];
  year?: number | number[];
  year_min?: number;
  year_max?: number;
  codec?: string;
  min_height?: number;
  max_height?: number;
  watched?: boolean;
  favorite?: boolean;
  starts_with?: string;
}

export interface SearchOptions {
  kinds?: ItemKind[];
  limit?: number;
}

export class NativeApiError extends Error {
  readonly status: number;
  readonly code: string;

  constructor(status: number, code: string, message: string) {
    super(message);
    this.name = 'NativeApiError';
    this.status = status;
    this.code = code;
  }
}

interface RequestOptions {
  signal?: AbortSignal;
  anonymous?: boolean;
}

export class GobyNativeClient {
  protected readonly baseUrl: string;
  protected token: string | null = null;
  private onUnauthorized?: () => void;

  constructor(baseUrl = '', onUnauthorized?: () => void) {
    this.baseUrl = baseUrl.replace(/\/+$/, '');
    this.onUnauthorized = onUnauthorized;
  }

  setToken(token: string | null): void {
    this.token = token;
  }

  getToken(): string | null {
    return this.token;
  }

  setUnauthorizedHandler(handler: (() => void) | undefined): void {
    this.onUnauthorized = handler;
  }

  resolveMediaUrl(rawUrl: string): string {
    const trimmed = rawUrl.trim();
    if (!trimmed) return '';
    if (trimmed.startsWith('/media/v1/')) {
      return `${this.baseUrl}${trimmed}`;
    }
    if (this.baseUrl) {
      const parsed = new URL(trimmed, this.baseUrl);
      const expected = new URL(this.baseUrl);
      if (parsed.origin !== expected.origin || !parsed.pathname.startsWith('/media/v1/')) {
        throw new NativeApiError(0, 'untrusted_media_url', 'Media URL must stay on /media/v1/ at the configured origin.');
      }
      return parsed.href;
    }
    throw new NativeApiError(0, 'untrusted_media_url', 'Media URL must be an origin-relative /media/v1/ path.');
  }

  getTrickplayBifUrl(assetId: number, ticket: string): string {
    const safeAssetId = encodeURIComponent(String(assetId));
    const safeTicket = encodeURIComponent(ticket);
    return this.resolveMediaUrl(`/media/v1/assets/${safeAssetId}/trickplay.bif?ticket=${safeTicket}`);
  }

  async login(
    username: string,
    password: string,
    clientName = 'goby-web-player',
    deviceId = 'web',
    signal?: AbortSignal,
  ): Promise<LoginResponse> {
    const res = await this.request<LoginResponse>(
      'POST',
      '/api/v1/auth/login',
      {
        username,
        password,
        client_name: clientName,
        device_id: deviceId,
      },
      { signal, anonymous: true },
    );
    this.token = res.access_token;
    return res;
  }

  async logout(signal?: AbortSignal): Promise<void> {
    try {
      if (this.token) {
        await this.request<void>('POST', '/api/v1/auth/logout', undefined, { signal });
      }
    } finally {
      this.token = null;
    }
  }

  async getMe(signal?: AbortSignal): Promise<MeResponse> {
    return this.request<MeResponse>('GET', '/api/v1/auth/me', undefined, { signal });
  }

  async getHome(limit = 20, signal?: AbortSignal): Promise<HomeResponse> {
    const params = new URLSearchParams({ limit: String(limit) });
    return this.request<HomeResponse>('GET', `/api/v1/home?${params.toString()}`, undefined, { signal });
  }

  async browseLibrary(
    libraryId: number,
    opts: BrowseLibraryOptions = {},
    signal?: AbortSignal,
  ): Promise<ItemPageResponse> {
    const params = new URLSearchParams();
    if (opts.kind) params.set('kind', opts.kind);
    if (opts.sort_by) params.set('sort_by', opts.sort_by);
    if (opts.desc !== undefined) params.set('desc', String(opts.desc));
    if (opts.offset !== undefined) params.set('offset', String(opts.offset));
    if (opts.limit !== undefined) params.set('limit', String(opts.limit));
    if (Array.isArray(opts.genre)) {
      const genres = opts.genre.map((g) => g.trim()).filter(Boolean);
      if (genres.length > 0) params.set('genre', genres.join(','));
    } else if (typeof opts.genre === 'string' && opts.genre.trim()) {
      params.set('genre', opts.genre.trim());
    }
    if (Array.isArray(opts.tag)) {
      const tags = opts.tag.map((t) => t.trim()).filter(Boolean);
      if (tags.length > 0) params.set('tag', tags.join(','));
    } else if (typeof opts.tag === 'string' && opts.tag.trim()) {
      params.set('tag', opts.tag.trim());
    }
    if (Array.isArray(opts.year)) {
      const years = opts.year.filter((y) => Number.isFinite(y));
      if (years.length > 0) params.set('year', years.map(String).join(','));
    } else if (typeof opts.year === 'number' && Number.isFinite(opts.year)) {
      params.set('year', String(opts.year));
    }
    if (opts.year_min !== undefined) params.set('year_min', String(opts.year_min));
    if (opts.year_max !== undefined) params.set('year_max', String(opts.year_max));
    if (opts.codec && opts.codec.trim()) params.set('codec', opts.codec.trim().toLowerCase());
    if (opts.min_height !== undefined) params.set('min_height', String(opts.min_height));
    if (opts.max_height !== undefined) params.set('max_height', String(opts.max_height));
    if (opts.watched !== undefined) params.set('watched', String(opts.watched));
    if (opts.favorite !== undefined) params.set('favorite', String(opts.favorite));
    if (opts.starts_with && opts.starts_with.trim()) params.set('starts_with', opts.starts_with.trim());
    const qs = params.toString();
    return this.request<ItemPageResponse>(
      'GET',
      `/api/v1/libraries/${encodeURIComponent(String(libraryId))}/items${qs ? `?${qs}` : ''}`,
      undefined,
      { signal },
    );
  }

  async getSeriesSeasons(seriesId: number, signal?: AbortSignal): Promise<ItemListResponse> {
    return this.request<ItemListResponse>(
      'GET',
      `/api/v1/series/${encodeURIComponent(String(seriesId))}/seasons`,
      undefined,
      { signal },
    );
  }

  async getSeriesEpisodes(
    seriesId: number,
    seasonId?: number,
    signal?: AbortSignal,
  ): Promise<ItemListResponse> {
    const qs = seasonId && seasonId > 0 ? `?season_id=${encodeURIComponent(String(seasonId))}` : '';
    return this.request<ItemListResponse>(
      'GET',
      `/api/v1/series/${encodeURIComponent(String(seriesId))}/episodes${qs}`,
      undefined,
      { signal },
    );
  }

  async getItem(itemId: number, signal?: AbortSignal): Promise<ItemDetail> {
    return this.request<ItemDetail>(
      'GET',
      `/api/v1/items/${encodeURIComponent(String(itemId))}`,
      undefined,
      { signal },
    );
  }

  async search(query: string, opts: SearchOptions = {}, signal?: AbortSignal): Promise<ItemListResponse> {
    const params = new URLSearchParams({ q: query });
    if (opts.limit !== undefined) {
      params.set('limit', String(opts.limit));
    }
    if (opts.kinds && opts.kinds.length > 0) {
      params.set('kinds', opts.kinds.join(','));
    }
    return this.request<ItemListResponse>('GET', `/api/v1/search?${params.toString()}`, undefined, { signal });
  }

  async getPlaybackCapabilities(signal?: AbortSignal): Promise<CapabilitiesResponse> {
    return this.request<CapabilitiesResponse>('GET', '/api/v1/playback/capabilities', undefined, { signal });
  }

  async startPlaybackSession(
    req: PlaybackSessionRequest,
    signal?: AbortSignal,
  ): Promise<PlaybackSessionResponse> {
    return this.request<PlaybackSessionResponse>('POST', '/api/v1/playback/sessions', req, { signal });
  }

  async reportProgress(payload: PlaybackProgressRequest, signal?: AbortSignal): Promise<void> {
    await this.request<void>('POST', '/api/v1/playback/progress', payload, { signal });
  }

  async reportStop(payload: PlaybackStopRequest, signal?: AbortSignal): Promise<PlaystateResponse> {
    return this.request<PlaystateResponse>('POST', '/api/v1/playback/stop', payload, { signal });
  }

  async setWatched(itemId: number, watched: boolean, signal?: AbortSignal): Promise<PlaystateResponse> {
    return this.request<PlaystateResponse>(
      'POST',
      `/api/v1/items/${encodeURIComponent(String(itemId))}/watched`,
      { watched },
      { signal },
    );
  }

  async setFavorite(itemId: number, favorite: boolean, signal?: AbortSignal): Promise<PlaystateResponse> {
    return this.request<PlaystateResponse>(
      'POST',
      `/api/v1/items/${encodeURIComponent(String(itemId))}/favorite`,
      { favorite },
      { signal },
    );
  }

  async changeOwnPassword(
    currentPassword: string,
    newPassword: string,
    signal?: AbortSignal,
  ): Promise<LoginResponse> {
    const res = await this.request<LoginResponse>(
      'POST',
      '/api/v1/auth/me/password',
      { current_password: currentPassword, new_password: newPassword },
      { signal },
    );
    this.token = res.access_token;
    return res;
  }

  async updateOwnPreferences(
    uiPrefs: Record<string, unknown>,
    signal?: AbortSignal,
  ): Promise<MeResponse> {
    return this.request<MeResponse>(
      'PATCH',
      '/api/v1/auth/me/preferences',
      { ui_prefs: uiPrefs },
      { signal },
    );
  }

  async listOwnSessions(signal?: AbortSignal): Promise<UserSessionsResponse> {
    return this.request<UserSessionsResponse>('GET', '/api/v1/auth/me/sessions', undefined, {
      signal,
    });
  }

  async revokeOwnSession(sessionId: number, signal?: AbortSignal): Promise<void> {
    await this.request<void>(
      'DELETE',
      `/api/v1/auth/me/sessions/${encodeURIComponent(String(sessionId))}`,
      undefined,
      { signal },
    );
  }

  async getItemDownloadUrl(
    itemId: number,
    opts?: { asset_id?: number; version_id?: number },
    signal?: AbortSignal,
  ): Promise<ItemDownloadResponse> {
    const params = new URLSearchParams();
    if (typeof opts?.asset_id === 'number' && opts.asset_id > 0) {
      params.set('asset_id', String(opts.asset_id));
    }
    if (typeof opts?.version_id === 'number' && opts.version_id > 0) {
      params.set('version_id', String(opts.version_id));
    }
    const qs = params.toString();
    const path = qs
      ? `/api/v1/items/${encodeURIComponent(String(itemId))}/download?${qs}`
      : `/api/v1/items/${encodeURIComponent(String(itemId))}/download`;
    return this.request<ItemDownloadResponse>('GET', path, undefined, { signal });
  }

  async upsertManualMarker(
    itemId: number,
    payload: UpsertMarkerRequest,
    signal?: AbortSignal,
  ): Promise<MediaMarker> {
    return this.request<MediaMarker>(
      'PUT',
      `/api/v1/items/${encodeURIComponent(String(itemId))}/markers`,
      payload,
      { signal },
    );
  }

  async deleteManualMarker(
    itemId: number,
    kind: 'intro' | 'credits' | 'recap',
    assetId?: number,
    signal?: AbortSignal,
  ): Promise<void> {
    const qs =
      typeof assetId === 'number' && assetId > 0 ? `?asset_id=${encodeURIComponent(String(assetId))}` : '';
    await this.request<void>(
      'DELETE',
      `/api/v1/items/${encodeURIComponent(String(itemId))}/markers/${encodeURIComponent(kind)}${qs}`,
      undefined,
      { signal },
    );
  }

  async uploadExternalSubtitle(
    itemId: number,
    payload: UploadExternalSubtitleRequest,
    signal?: AbortSignal,
  ): Promise<MediaStream> {
    return this.request<MediaStream>(
      'POST',
      `/api/v1/items/${encodeURIComponent(String(itemId))}/subtitles`,
      payload,
      { signal },
    );
  }

  getEventsWebSocketUrl(locationOrigin?: string): string | null {
    if (!this.token) {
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
    return `${wsOrigin}/api/v1/events?access_token=${encodeURIComponent(this.token)}`;
  }

  protected async request<T>(
    method: string,
    path: string,
    body?: unknown,
    options: RequestOptions = {},
  ): Promise<T> {
    const headers: Record<string, string> = { Accept: 'application/json' };
    if (!options.anonymous && this.token) {
      headers.Authorization = `Bearer ${this.token}`;
    }
    if (body !== undefined) {
      headers['Content-Type'] = 'application/json';
    }
    const resp = await fetch(`${this.baseUrl}${path}`, {
      method,
      headers,
      body: body !== undefined ? JSON.stringify(body) : undefined,
      signal: options.signal,
      credentials: 'omit',
      cache: 'no-store',
    });
    if (!resp.ok) {
      let code = 'http_error';
      let message = `HTTP ${resp.status}`;
      try {
        const text = await resp.text();
        if (text) {
          const parsed = JSON.parse(text) as { error?: { code?: string; message?: string } };
          if (parsed?.error?.code) code = parsed.error.code;
          if (parsed?.error?.message) message = parsed.error.message;
          else message = text;
        }
      } catch {
        // Keep HTTP status fallback when error payload is non-JSON.
      }
      if (resp.status === 401 && !options.anonymous) {
        this.onUnauthorized?.();
      }
      throw new NativeApiError(resp.status, code, message);
    }
    if (resp.status === 204) {
      return undefined as T;
    }
    return (await resp.json()) as T;
  }
}
