// Protocol-neutral Native API v1, MediaPlane v1, and Admin API v1 TypeScript SDK.
// Zero Emby coupling: all timestamps/durations are in milliseconds and IDs are int64 numbers.

export interface NativeUser {
  id: number;
  username: string;
  role: 'admin' | 'user';
  disabled: boolean;
  max_bitrate_bps: number;
  allow_transcode: boolean;
  allow_download: boolean;
  policy_version: number;
}

export interface LoginResponse {
  token: string;
  session_id: number;
  user: NativeUser;
}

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
  kind: 'movie' | 'series' | 'season' | 'episode' | 'album' | 'track' | 'other';
  title: string;
  sort_title: string;
  release_year?: number;
  premiere_date?: string;
  community_rating?: number;
  poster_blob_key?: string;
  backdrop_blob_key?: string;
  duration_ms: number;
  series_id?: number;
  parent_id?: number;
  group_num?: number;
  item_num?: number;
  user_state: UserItemSummary;
}

export interface LibraryView {
  id: number;
  name: string;
  kind: 'movie' | 'tv' | 'music' | 'mixed';
  item_count: number;
}

export interface HomeResponse {
  views: LibraryView[];
  resume: ItemSummary[];
  next_up: ItemSummary[];
  latest: ItemSummary[];
}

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
  client_vtt?: boolean;
  prefer_cmaf_hls?: boolean;
}

export interface PlaybackSessionRequest {
  item_id: number;
  version_id?: number;
  audio_stream_index?: number;
  subtitle_stream_index?: number;
  capability: ClientCapability;
}

export interface PlaybackSessionResponse {
  session_id: number;
  asset_id: number;
  tier: 'direct_play' | 'cmaf_remux' | 'demuxed_hybrid' | 'window_transcode';
  profile_hash: string;
  stream_url: string;
  resume_position_ms: number;
  duration_ms: number;
  ticket: string;
  ticket_expires_unix: number;
}

export class GobyNativeClient {
  private readonly baseUrl: string;
  private token: string | null = null;

  constructor(baseUrl = '') {
    this.baseUrl = baseUrl.replace(/\/+$/, '');
  }

  setToken(token: string | null): void {
    this.token = token;
  }

  blobUrl(blobKey: string, ticket?: string): string {
    const base = `${this.baseUrl}/media/v1/blobs/${encodeURIComponent(blobKey)}`;
    return ticket ? `${base}?ticket=${encodeURIComponent(ticket)}` : base;
  }

  async login(username: string, password: string, clientName = 'goby-web-player', deviceId = 'web'): Promise<LoginResponse> {
    const res = await this.request<LoginResponse>('POST', '/api/v1/auth/login', {
      username,
      password,
      client_name: clientName,
      device_id: deviceId,
    });
    this.token = res.token;
    return res;
  }

  async logout(): Promise<void> {
    await this.request<void>('POST', '/api/v1/auth/logout');
    this.token = null;
  }

  async getHome(limit = 16): Promise<HomeResponse> {
    return this.request<HomeResponse>('GET', `/api/v1/home?limit=${encodeURIComponent(String(limit))}`);
  }

  async browseLibrary(
    libraryId: number,
    opts: { kind?: string; sort?: string; desc?: boolean; offset?: number; limit?: number } = {},
  ): Promise<{ items: ItemSummary[]; total: number }> {
    const params = new URLSearchParams();
    if (opts.kind) params.set('kind', opts.kind);
    if (opts.sort) params.set('sort', opts.sort);
    if (opts.desc !== undefined) params.set('desc', String(opts.desc));
    if (opts.offset !== undefined) params.set('offset', String(opts.offset));
    if (opts.limit !== undefined) params.set('limit', String(opts.limit));
    const qs = params.toString();
    return this.request('GET', `/api/v1/libraries/${libraryId}/items${qs ? `?${qs}` : ''}`);
  }

  async search(query: string, limit = 24): Promise<{ items: ItemSummary[] }> {
    return this.request('GET', `/api/v1/search?q=${encodeURIComponent(query)}&limit=${limit}`);
  }

  async startPlaybackSession(req: PlaybackSessionRequest): Promise<PlaybackSessionResponse> {
    return this.request<PlaybackSessionResponse>('POST', '/api/v1/playback/sessions', req);
  }

  async reportProgress(payload: {
    session_id: number;
    item_id: number;
    asset_id: number;
    tier: string;
    position_ms: number;
    paused: boolean;
  }): Promise<void> {
    await this.request<void>('POST', '/api/v1/playback/progress', payload);
  }

  async reportStop(payload: {
    session_id: number;
    item_id: number;
    position_ms: number;
    duration_ms: number;
  }): Promise<void> {
    await this.request<void>('POST', '/api/v1/playback/stop', payload);
  }

  async setWatched(itemId: number, watched: boolean): Promise<void> {
    await this.request<void>('POST', `/api/v1/items/${itemId}/watched`, { watched });
  }

  async setFavorite(itemId: number, favorite: boolean): Promise<void> {
    await this.request<void>('POST', `/api/v1/items/${itemId}/favorite`, { favorite });
  }

  // Admin API v1 surface (requires admin role Bearer token).
  async adminTriggerScan(libraryId: number): Promise<void> {
    await this.request<void>('POST', `/admin/v1/libraries/${libraryId}/scan`);
  }

  async adminExportMetadata(itemId: number, format: 'goby' | 'emby_nfo' | 'plex' = 'goby'): Promise<string> {
    const headers: Record<string, string> = {};
    if (this.token) headers.Authorization = `Bearer ${this.token}`;
    const resp = await fetch(
      `${this.baseUrl}/admin/v1/items/${itemId}/metadata/export?format=${encodeURIComponent(format)}`,
      { headers },
    );
    if (!resp.ok) {
      throw new Error(`HTTP ${resp.status}`);
    }
    return resp.text();
  }

  private async request<T>(method: string, path: string, body?: unknown): Promise<T> {
    const headers: Record<string, string> = { Accept: 'application/json' };
    if (this.token) {
      headers.Authorization = `Bearer ${this.token}`;
    }
    if (body !== undefined) {
      headers['Content-Type'] = 'application/json';
    }
    const resp = await fetch(`${this.baseUrl}${path}`, {
      method,
      headers,
      body: body !== undefined ? JSON.stringify(body) : undefined,
    });
    if (!resp.ok) {
      throw new Error(`HTTP ${resp.status}: ${await resp.text()}`);
    }
    if (resp.status === 204) {
      return undefined as T;
    }
    return (await resp.json()) as T;
  }
}
