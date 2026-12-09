// Consumer Player Native API v1 client wrapper around web/shared/nativeSdk.ts.
// 100% protocol-neutral: uses ONLY /api/v1/* and /media/v1/* with millisecond timestamps.

import { GobyNativeClient, NativeApiError } from '../../../shared/nativeSdk.ts';
import type {
  AudioTrackDTO,
  BrowseLibraryOptions,
  CapabilitiesResponse,
  ClientCapability,
  DeliveryTier,
  EntityCredit,
  HomeResponse,
  ItemDetail,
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
  RenditionInfo,
  SearchOptions,
  SortField,
  SubtitleDelivery,
  SubtitleTrackDTO,
  UserItemSummary,
} from '../../../shared/nativeSdk.ts';

export { GobyNativeClient, NativeApiError };
export type {
  AudioTrackDTO,
  BrowseLibraryOptions,
  CapabilitiesResponse,
  ClientCapability,
  DeliveryTier,
  EntityCredit,
  HomeResponse,
  ItemDetail,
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
  RenditionInfo,
  SearchOptions,
  SortField,
  SubtitleDelivery,
  SubtitleTrackDTO,
  UserItemSummary,
};

const SESSION_STORAGE_KEY = 'goby.player.native.session.v1';
const DEVICE_STORAGE_KEY = 'goby.player.device.v1';
const CLIENT_NAME = 'goby-web-player';

export interface PlayerAuthSession {
  token: string;
  sessionId: number;
  user: NativeUser;
}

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
  private readonly sdk: GobyNativeClient;
  private readonly storage: StorageLike | null;
  private session: PlayerAuthSession | null;

  constructor(baseUrl = '', storage: StorageLike | null = getLocalStorage()) {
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

  blobUrl(blobKey: string | undefined, ticket?: string): string {
    if (!blobKey) return '';
    return this.sdk.blobUrl(blobKey, ticket);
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

  reportStop(payload: PlaybackStopRequest, signal?: AbortSignal): Promise<PlaystateResponse> {
    return this.sdk.reportStop(payload, signal);
  }

  setWatched(itemId: number, watched: boolean, signal?: AbortSignal): Promise<PlaystateResponse> {
    return this.sdk.setWatched(itemId, watched, signal);
  }

  setFavorite(itemId: number, favorite: boolean, signal?: AbortSignal): Promise<PlaystateResponse> {
    return this.sdk.setFavorite(itemId, favorite, signal);
  }
}

export const api = new PlayerApiClient();
