// Consumer Player Native API v1 client wrapper around web/shared/nativeSdk.ts.
// 100% protocol-neutral: uses ONLY /api/v1/* and /media/v1/* with millisecond timestamps.

import { GobyNativeClient, NativeApiError } from '../../../shared/nativeSdk.ts';
import type {
  AudioTrackDTO,
  BlobTicketResponse,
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
  BlobTicketResponse,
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
const BLOB_TICKET_REFRESH_MARGIN_MS = 5 * 60 * 1000;

export interface PlayerAuthSession {
  token: string;
  sessionId: number;
  user: NativeUser;
  blobTicket?: string;
  blobTicketExpiresAtMs?: number;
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
        blobTicket: typeof parsed.blobTicket === 'string' && parsed.blobTicket.length > 0 ? parsed.blobTicket : undefined,
        blobTicketExpiresAtMs:
          typeof parsed.blobTicketExpiresAtMs === 'number' && Number.isFinite(parsed.blobTicketExpiresAtMs)
            ? parsed.blobTicketExpiresAtMs
            : undefined,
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
  private blobTicketRefresh: Promise<string | null> | null = null;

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
    this.blobTicketRefresh = null;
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

  needsBlobTicketRefresh(nowMs = Date.now()): boolean {
    if (!this.session) return false;
    if (!this.session.blobTicket) return true;
    if (!this.session.blobTicketExpiresAtMs) return false;
    return this.session.blobTicketExpiresAtMs - nowMs <= BLOB_TICKET_REFRESH_MARGIN_MS;
  }

  async refreshBlobTicket(signal?: AbortSignal): Promise<string | null> {
    if (!this.session) return null;
    if (this.blobTicketRefresh) {
      return this.blobTicketRefresh;
    }
    const tokenAtStart = this.session.token;
    const req = this.sdk
      .getBlobTicket(signal)
      .then((res) => {
        if (!this.session || this.session.token !== tokenAtStart) {
          return null;
        }
        const updated: PlayerAuthSession = {
          ...this.session,
          blobTicket: res.ticket,
          blobTicketExpiresAtMs: res.expires_at_unix_ms,
        };
        this.session = updated;
        this.storage?.setItem(SESSION_STORAGE_KEY, JSON.stringify(updated));
        emitSessionChanged();
        return res.ticket;
      })
      .finally(() => {
        if (this.blobTicketRefresh === req) {
          this.blobTicketRefresh = null;
        }
      });
    this.blobTicketRefresh = req;
    return req;
  }

  blobUrl(blobKey: string | undefined, ticket?: string): string {
    if (!blobKey) return '';
    if (ticket) {
      return this.sdk.blobUrl(blobKey, ticket);
    }
    if (this.session) {
      const now = Date.now();
      const activeTicket =
        this.session.blobTicket &&
        (!this.session.blobTicketExpiresAtMs || this.session.blobTicketExpiresAtMs > now)
          ? this.session.blobTicket
          : undefined;
      if (this.needsBlobTicketRefresh(now)) {
        void this.refreshBlobTicket().catch(() => {
          // 401 is handled by the SDK unauthorized handler; transient errors retry on next render/timer.
        });
      }
      return this.sdk.blobUrl(blobKey, activeTicket);
    }
    return this.sdk.blobUrl(blobKey);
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
      blobTicket: res.blob_ticket,
      blobTicketExpiresAtMs: res.blob_ticket_expires_at_unix_ms,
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
      const nextBlobTicket = me.blob_ticket || this.session.blobTicket;
      const nextBlobExp = me.blob_ticket_expires_at_unix_ms ?? this.session.blobTicketExpiresAtMs;
      const ticketChanged = nextBlobTicket !== this.session.blobTicket;
      const updated: PlayerAuthSession = {
        ...this.session,
        sessionId: me.session_id,
        user: me.user,
        blobTicket: nextBlobTicket,
        blobTicketExpiresAtMs: nextBlobExp,
      };
      this.session = updated;
      this.storage?.setItem(SESSION_STORAGE_KEY, JSON.stringify(updated));
      if (ticketChanged) {
        emitSessionChanged();
      }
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
