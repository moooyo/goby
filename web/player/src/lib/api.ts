// Consumer Player Native API v1 client wrapper around web/shared/nativeSdk.ts.
// 100% protocol-neutral: uses ONLY /api/v1/* and /media/v1/* with millisecond timestamps.

import { GobyNativeClient, NativeApiError } from '../../../shared/nativeSdk.ts';
import type {
  AudioTrackDTO,
  BrowseLibraryOptions,
  CapabilitiesResponse,
  ChangePasswordRequest,
  ClientCapability,
  CollectionCreateRequest,
  CollectionKind,
  CollectionUpdateRequest,
  CollectionVisibility,
  DeliveryTier,
  EntityCredit,
  HomeResponse,
  ItemDetail,
  ItemDownloadResponse,
  ItemKind,
  ItemListResponse,
  ItemPageResponse,
  ItemSummary,
  LibraryKind,
  LibraryView,
  LoginResponse,
  MarkerDTO,
  MediaAsset,
  MediaMarker,
  MediaStream,
  MediaVersion,
  MeResponse,
  NativeUser,
  PlaybackProgressRequest,
  PlaybackSessionRequest,
  PlaybackSessionResponse,
  PlaybackStopRequest,
  PlaystateResponse,
  RealtimeEvent,
  RenditionInfo,
  SearchOptions,
  SortField,
  SubtitleDelivery,
  SubtitleTrackDTO,
  UpdatePreferencesRequest,
  UploadExternalSubtitleRequest,
  UpsertMarkerRequest,
  UserItemSummary,
  UserSessionItem,
  UserSessionsResponse,
} from '../../../shared/nativeSdk.ts';

export { GobyNativeClient, NativeApiError };
export type {
  AudioTrackDTO,
  BrowseLibraryOptions,
  CapabilitiesResponse,
  ChangePasswordRequest,
  ClientCapability,
  CollectionCreateRequest,
  CollectionKind,
  CollectionUpdateRequest,
  CollectionVisibility,
  DeliveryTier,
  EntityCredit,
  HomeResponse,
  ItemDetail,
  ItemDownloadResponse,
  ItemKind,
  ItemListResponse,
  ItemPageResponse,
  ItemSummary,
  LibraryKind,
  LibraryView,
  LoginResponse,
  MarkerDTO,
  MediaAsset,
  MediaMarker,
  MediaStream,
  MediaVersion,
  MeResponse,
  NativeUser,
  PlaybackProgressRequest,
  PlaybackSessionRequest,
  PlaybackSessionResponse,
  PlaybackStopRequest,
  PlaystateResponse,
  RealtimeEvent,
  RenditionInfo,
  SearchOptions,
  SortField,
  SubtitleDelivery,
  SubtitleTrackDTO,
  UpdatePreferencesRequest,
  UploadExternalSubtitleRequest,
  UpsertMarkerRequest,
  UserItemSummary,
  UserSessionItem,
  UserSessionsResponse,
};

const SESSION_STORAGE_KEY = 'goby.player.native.session.v1';
const DEVICE_STORAGE_KEY = 'goby.player.device.v1';
const CLIENT_NAME = 'goby-web-player';

export interface PlayerAuthSession {
  token: string;
  sessionId: number;
  user: NativeUser;
}

export interface CollectionSummary {
  id: number;
  kind: CollectionKind;
  owner_user_id: number;
  visibility: CollectionVisibility;
  title: string;
  sort_title: string;
  overview?: string;
  poster_blob_key?: string;
  poster_url?: string;
  item_count: number;
  can_edit: boolean;
  created_at: string;
  updated_at: string;
}

export interface CollectionEntry {
  item_id: number;
  position: number;
  added_at: string;
  item?: ItemSummary;
}

export interface CollectionShare {
  collection_id?: number;
  user_id: number;
  can_edit: boolean;
}

export interface CollectionDetail extends CollectionSummary {
  entries: CollectionEntry[];
  items: ItemSummary[];
  shares?: CollectionShare[];
}

export interface CollectionListResponse {
  collections: CollectionSummary[];
  total: number;
  offset: number;
  limit: number;
}

export interface ListCollectionsOptions {
  kind?: CollectionKind;
  offset?: number;
  limit?: number;
}

export type CreateCollectionInput = CollectionCreateRequest;
export type UpdateCollectionInput = CollectionUpdateRequest;

interface StorageLike {
  getItem(key: string): string | null;
  setItem(key: string, value: string): void;
  removeItem(key: string): void;
}

function getLocalStorage(): StorageLike | null {
  try {
    const ls = (globalThis as { localStorage?: StorageLike }).localStorage;
    if (ls && typeof ls.getItem === 'function' && typeof ls.setItem === 'function') {
      return ls;
    }
  } catch {
    return null;
  }
  return null;
}

function emitSessionChanged(): void {
  const win = (globalThis as { window?: { dispatchEvent?: (ev: Event) => boolean } }).window;
  if (win && typeof win.dispatchEvent === 'function' && typeof Event === 'function') {
    win.dispatchEvent(new Event('goby:session'));
  }
}

function getOrCreateDeviceId(storage: StorageLike | null): string {
  const existing = storage?.getItem(DEVICE_STORAGE_KEY);
  if (existing && existing.trim().length > 0) {
    return existing;
  }
  const randomPart =
    typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function'
      ? crypto.randomUUID()
      : `web-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 10)}`;
  storage?.setItem(DEVICE_STORAGE_KEY, randomPart);
  return randomPart;
}

function loadStoredSession(storage: StorageLike | null): PlayerAuthSession | null {
  const raw = storage?.getItem(SESSION_STORAGE_KEY);
  if (!raw) return null;
  try {
    const parsed = JSON.parse(raw) as Partial<PlayerAuthSession>;
    if (
      typeof parsed.token === 'string' &&
      parsed.token.length > 0 &&
      typeof parsed.sessionId === 'number' &&
      parsed.user &&
      typeof parsed.user.id === 'number' &&
      typeof parsed.user.username === 'string'
    ) {
      return {
        token: parsed.token,
        sessionId: parsed.sessionId,
        user: parsed.user,
      };
    }
  } catch {
    // Discard malformed local session data.
  }
  storage?.removeItem(SESSION_STORAGE_KEY);
  return null;
}

export class PlayerApiClient {
  private readonly baseUrl: string;
  private readonly sdk: GobyNativeClient;
  private readonly storage: StorageLike | null;
  private session: PlayerAuthSession | null;

  constructor(baseUrl = '', storage: StorageLike | null = getLocalStorage()) {
    this.baseUrl = baseUrl.replace(/\/+$/, '');
    this.storage = storage;
    this.sdk = new GobyNativeClient(baseUrl, () => {
      this.clearSession();
    });
    this.session = loadStoredSession(storage);
    if (this.session) {
      this.sdk.setToken(this.session.token);
    }
  }

  getSession(): PlayerAuthSession | null {
    return this.session;
  }

  setSession(next: PlayerAuthSession | null): void {
    this.session = next;
    this.sdk.setToken(next?.token ?? null);
    if (next) {
      this.storage?.setItem(SESSION_STORAGE_KEY, JSON.stringify(next));
    } else {
      this.storage?.removeItem(SESSION_STORAGE_KEY);
    }
    emitSessionChanged();
  }

  clearSession(): void {
    if (this.session === null && this.sdk.getToken() === null) {
      return;
    }
    this.setSession(null);
  }

  resolveMediaUrl(rawUrl: string): string {
    return this.sdk.resolveMediaUrl(rawUrl);
  }

  async login(username: string, password: string, signal?: AbortSignal): Promise<PlayerAuthSession> {
    const deviceId = getOrCreateDeviceId(this.storage);
    const res = await this.sdk.login(username.trim(), password, CLIENT_NAME, deviceId, signal);
    const next: PlayerAuthSession = {
      token: res.access_token,
      sessionId: res.session_id,
      user: res.user,
    };
    this.setSession(next);
    return next;
  }

  async logout(signal?: AbortSignal): Promise<void> {
    try {
      await this.sdk.logout(signal);
    } finally {
      this.setSession(null);
    }
  }

  async getMe(signal?: AbortSignal): Promise<MeResponse> {
    const me = await this.sdk.getMe(signal);
    if (this.session) {
      const updated: PlayerAuthSession = {
        ...this.session,
        sessionId: me.session_id,
        user: me.user,
      };
      this.session = updated;
      this.storage?.setItem(SESSION_STORAGE_KEY, JSON.stringify(updated));
    }
    return me;
  }

  getHome(limit = 20, signal?: AbortSignal): Promise<HomeResponse> {
    return this.sdk.getHome(limit, signal);
  }

  browseLibrary(
    libraryId: number,
    opts?: BrowseLibraryOptions,
    signal?: AbortSignal,
  ): Promise<ItemPageResponse> {
    return this.sdk.browseLibrary(libraryId, opts, signal);
  }

  getSeriesSeasons(seriesId: number, signal?: AbortSignal): Promise<ItemListResponse> {
    return this.sdk.getSeriesSeasons(seriesId, signal);
  }

  getSeriesEpisodes(
    seriesId: number,
    seasonId?: number,
    signal?: AbortSignal,
  ): Promise<ItemListResponse> {
    return this.sdk.getSeriesEpisodes(seriesId, seasonId, signal);
  }

  getItem(itemId: number, signal?: AbortSignal): Promise<ItemDetail> {
    return this.sdk.getItem(itemId, signal);
  }

  search(query: string, opts?: SearchOptions, signal?: AbortSignal): Promise<ItemListResponse> {
    return this.sdk.search(query, opts, signal);
  }

  getPlaybackCapabilities(signal?: AbortSignal): Promise<CapabilitiesResponse> {
    return this.sdk.getPlaybackCapabilities(signal);
  }

  startPlaybackSession(
    req: PlaybackSessionRequest,
    signal?: AbortSignal,
  ): Promise<PlaybackSessionResponse> {
    return this.sdk.startPlaybackSession(req, signal);
  }

  reportProgress(payload: PlaybackProgressRequest, signal?: AbortSignal): Promise<void> {
    return this.sdk.reportProgress(payload, signal);
  }

  reportProgressKeepalive(payload: PlaybackProgressRequest): void {
    const token = this.session?.token;
    if (!token) return;
    try {
      void fetch(`${this.baseUrl}/api/v1/playback/progress`, {
        method: 'POST',
        headers: {
          Accept: 'application/json',
          'Content-Type': 'application/json',
          Authorization: `Bearer ${token}`,
        },
        body: JSON.stringify(payload),
        keepalive: true,
      }).catch(() => undefined);
    } catch {
      // Ignore best-effort unload errors.
    }
  }

  reportStop(payload: PlaybackStopRequest, signal?: AbortSignal): Promise<PlaystateResponse> {
    return this.sdk.reportStop(payload, signal);
  }

  setWatched(itemId: number, watched: boolean, signal?: AbortSignal): Promise<PlaystateResponse> {
    return this.sdk.setWatched(itemId, watched, signal);
  }

  setFavorite(itemId: number, favorite: boolean, signal?: AbortSignal): Promise<PlaystateResponse> {
    return this.sdk.setFavorite(itemId, favorite, signal);
  }

  getTrickplayBifUrl(assetId: number, ticket: string): string {
    return this.sdk.getTrickplayBifUrl(assetId, ticket);
  }

  getEventsWebSocketUrl(locationOrigin?: string): string | null {
    return this.sdk.getEventsWebSocketUrl(locationOrigin);
  }

  async changePassword(
    currentPassword: string,
    newPassword: string,
    signal?: AbortSignal,
  ): Promise<PlayerAuthSession> {
    const res = await this.sdk.changeOwnPassword(currentPassword, newPassword, signal);
    const next: PlayerAuthSession = {
      token: res.access_token,
      sessionId: res.session_id,
      user: res.user,
    };
    this.setSession(next);
    return next;
  }

  async updatePreferences(
    uiPrefs: Record<string, unknown>,
    signal?: AbortSignal,
  ): Promise<MeResponse> {
    const res = await this.sdk.updateOwnPreferences(uiPrefs, signal);
    if (this.session) {
      const updated: PlayerAuthSession = {
        ...this.session,
        sessionId: res.session_id,
        user: res.user,
      };
      this.setSession(updated);
    }
    return res;
  }

  listOwnSessions(signal?: AbortSignal): Promise<UserSessionsResponse> {
    return this.sdk.listOwnSessions(signal);
  }

  revokeOwnSession(sessionId: number, signal?: AbortSignal): Promise<void> {
    return this.sdk.revokeOwnSession(sessionId, signal);
  }

  getItemDownloadUrl(
    itemId: number,
    opts?: { asset_id?: number; version_id?: number },
    signal?: AbortSignal,
  ): Promise<ItemDownloadResponse> {
    return this.sdk.getItemDownloadUrl(itemId, opts, signal);
  }

  upsertManualMarker(
    itemId: number,
    payload: UpsertMarkerRequest,
    signal?: AbortSignal,
  ): Promise<MediaMarker> {
    return this.sdk.upsertManualMarker(itemId, payload, signal);
  }

  deleteManualMarker(
    itemId: number,
    kind: 'intro' | 'credits' | 'recap',
    assetId?: number,
    signal?: AbortSignal,
  ): Promise<void> {
    return this.sdk.deleteManualMarker(itemId, kind, assetId, signal);
  }

  uploadExternalSubtitle(
    itemId: number,
    payload: UploadExternalSubtitleRequest,
    signal?: AbortSignal,
  ): Promise<MediaStream> {
    return this.sdk.uploadExternalSubtitle(itemId, payload, signal);
  }

  private async requestNativeJson<T>(
    method: string,
    path: string,
    body?: unknown,
    signal?: AbortSignal,
  ): Promise<T> {
    const headers: Record<string, string> = {
      Accept: 'application/json',
    };
    if (this.session?.token) {
      headers.Authorization = `Bearer ${this.session.token}`;
    }
    if (body !== undefined) {
      headers['Content-Type'] = 'application/json';
    }
    const resp = await fetch(`${this.baseUrl}${path}`, {
      method,
      headers,
      body: body !== undefined ? JSON.stringify(body) : undefined,
      signal,
    });
    if (resp.status === 204) {
      return undefined as T;
    }
    const raw = await resp.text();
    let parsed: unknown = null;
    if (raw) {
      try {
        parsed = JSON.parse(raw);
      } catch {
        parsed = null;
      }
    }
    if (!resp.ok) {
      const errObj =
        parsed && typeof parsed === 'object' && 'error' in parsed
          ? (parsed as { error?: { code?: string; message?: string } }).error
          : undefined;
      const code = errObj?.code ?? `http_${resp.status}`;
      const message = errObj?.message ?? (raw || resp.statusText || 'Request failed');
      if (resp.status === 401) {
        this.clearSession();
      }
      throw new NativeApiError(resp.status, code, message);
    }
    return parsed as T;
  }

  listCollections(
    opts?: ListCollectionsOptions,
    signal?: AbortSignal,
  ): Promise<CollectionListResponse> {
    const params = new URLSearchParams();
    if (opts?.kind) params.set('kind', opts.kind);
    if (typeof opts?.offset === 'number') params.set('offset', String(opts.offset));
    if (typeof opts?.limit === 'number') params.set('limit', String(opts.limit));
    const qs = params.toString();
    return this.requestNativeJson<CollectionListResponse>(
      'GET',
      qs ? `/api/v1/collections?${qs}` : '/api/v1/collections',
      undefined,
      signal,
    );
  }

  createCollection(
    input: CreateCollectionInput,
    signal?: AbortSignal,
  ): Promise<CollectionDetail> {
    return this.requestNativeJson<CollectionDetail>('POST', '/api/v1/collections', input, signal);
  }

  getCollection(collectionId: number, signal?: AbortSignal): Promise<CollectionDetail> {
    return this.requestNativeJson<CollectionDetail>(
      'GET',
      `/api/v1/collections/${collectionId}`,
      undefined,
      signal,
    );
  }

  updateCollection(
    collectionId: number,
    input: UpdateCollectionInput,
    signal?: AbortSignal,
  ): Promise<CollectionSummary> {
    return this.requestNativeJson<CollectionSummary>(
      'PATCH',
      `/api/v1/collections/${collectionId}`,
      input,
      signal,
    );
  }

  deleteCollection(collectionId: number, signal?: AbortSignal): Promise<void> {
    return this.requestNativeJson<void>(
      'DELETE',
      `/api/v1/collections/${collectionId}`,
      undefined,
      signal,
    );
  }

  addCollectionItems(
    collectionId: number,
    itemIds: number[],
    signal?: AbortSignal,
  ): Promise<CollectionDetail> {
    return this.requestNativeJson<CollectionDetail>(
      'POST',
      `/api/v1/collections/${collectionId}/items`,
      { item_ids: itemIds },
      signal,
    );
  }

  removeCollectionItem(
    collectionId: number,
    itemId: number,
    signal?: AbortSignal,
  ): Promise<CollectionDetail> {
    return this.requestNativeJson<CollectionDetail>(
      'DELETE',
      `/api/v1/collections/${collectionId}/items/${itemId}`,
      undefined,
      signal,
    );
  }

  reorderCollectionItems(
    collectionId: number,
    itemIds: number[],
    signal?: AbortSignal,
  ): Promise<CollectionDetail> {
    return this.requestNativeJson<CollectionDetail>(
      'PUT',
      `/api/v1/collections/${collectionId}/items/order`,
      { item_ids: itemIds },
      signal,
    );
  }

  setCollectionShare(
    collectionId: number,
    userId: number,
    canEdit: boolean,
    signal?: AbortSignal,
  ): Promise<CollectionShare> {
    return this.requestNativeJson<CollectionShare>(
      'PUT',
      `/api/v1/collections/${collectionId}/shares/${userId}`,
      { can_edit: canEdit },
      signal,
    );
  }

  removeCollectionShare(
    collectionId: number,
    userId: number,
    signal?: AbortSignal,
  ): Promise<void> {
    return this.requestNativeJson<void>(
      'DELETE',
      `/api/v1/collections/${collectionId}/shares/${userId}`,
      undefined,
      signal,
    );
  }
}

export const api = new PlayerApiClient();
