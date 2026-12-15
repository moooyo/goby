// Protocol-neutral Native API v1 and MediaPlane v1 TypeScript SDK.
// Zero Emby coupling: all timestamps/durations are in milliseconds and IDs are int64 numbers.

import {
  ApiError,
  HttpClient,
  buildOperationPath,
  positiveInt,
  trimNonEmpty,
  type FetchFn,
  type OperationCaller,
} from './httpClient.ts';
import {
  V1_OPERATION_SPECS,
  type CapabilitiesResponse,
  type Collection,
  type CollectionCreateRequest,
  type CollectionDetail,
  type CollectionListResponse,
  type CollectionShare,
  type CollectionUpdateRequest,
  type HomeResponse,
  type ItemDetail,
  type ItemDownloadResponse,
  type ItemListResponse,
  type ItemPageResponse,
  type LoginResponse,
  type MeResponse,
  type MediaMarker,
  type MediaStream,
  type PlaybackAudioTrack,
  type PlaybackClientCapability,
  type PlaybackMarker,
  type PlaybackProgressRequest,
  type PlaybackSessionRequest,
  type PlaybackSessionResponse,
  type PlaybackStopRequest,
  type PlaybackSubtitleTrack,
  type PlaystateResponse,
  type UploadExternalSubtitleRequest,
  type UpsertMarkerRequest,
  type User,
  type UserSessionsResponse,
  type V1Operations,
} from './generated/v1Types.ts';

export { ApiError, V1_OPERATION_SPECS };
export type { FetchFn };
export type * from './generated/v1Types.ts';

export type NativeUser = User;
export type UserRole = User['role'];
export type AudioTrackDTO = PlaybackAudioTrack;
export type SubtitleTrackDTO = PlaybackSubtitleTrack;
export type MarkerDTO = PlaybackMarker;
export type CollectionSummary = Collection;
export type CreateCollectionInput = CollectionCreateRequest;
export type UpdateCollectionInput = CollectionUpdateRequest;
export type BrowseLibraryOptions = V1Operations['browseLibrary']['queryParams'];
export type SearchOptions = Omit<V1Operations['searchCatalog']['queryParams'], 'q'>;
export type ListCollectionsOptions = V1Operations['listCollections']['queryParams'];

export type ClientCapability = PlaybackClientCapability & {
  containers: string[];
  video_codecs: string[];
  audio_codecs: string[];
};

export class NativeApiError extends ApiError {
  constructor(status: number, code: string, message: string) {
    super(status, code, message, 'NativeApiError');
  }
}

export class GobyNativeClient {
  protected readonly http: HttpClient;
  protected readonly callOp: OperationCaller<V1Operations>;

  constructor(baseUrl = '', onUnauthorized?: () => void, fetchImpl?: FetchFn) {
    this.http = new HttpClient({
      baseUrl,
      fetchImpl,
      onUnauthorized,
      credentials: 'omit',
      cache: 'no-store',
      createError: (status, code, message) => new NativeApiError(status, code, message),
    });
    this.callOp = this.http.op<V1Operations>(V1_OPERATION_SPECS);
  }

  setToken(token: string | null): void {
    this.http.setToken(token);
  }

  getToken(): string | null {
    return this.http.getToken();
  }

  setUnauthorizedHandler(handler: (() => void) | undefined): void {
    this.http.setUnauthorizedHandler(handler);
  }

  resolveMediaUrl(rawUrl: string): string {
    const trimmed = rawUrl.trim();
    if (!trimmed) return '';
    const baseUrl = this.http.getBaseUrl();
    if (trimmed.startsWith('/media/v1/')) {
      return `${baseUrl}${trimmed}`;
    }
    if (baseUrl) {
      const parsed = new URL(trimmed, baseUrl);
      const expected = new URL(baseUrl);
      if (parsed.origin !== expected.origin || !parsed.pathname.startsWith('/media/v1/')) {
        throw new NativeApiError(
          0,
          'untrusted_media_url',
          'Media URL must stay on /media/v1/ at the configured origin.',
        );
      }
      return parsed.href;
    }
    throw new NativeApiError(
      0,
      'untrusted_media_url',
      'Media URL must be an origin-relative /media/v1/ path.',
    );
  }

  getTrickplayBifUrl(assetId: number, ticket: string): string {
    return this.resolveMediaUrl(
      buildOperationPath(V1_OPERATION_SPECS.serveTrickplayBIF.path, { assetId }, { ticket }),
    );
  }

  protected async authenticate(
    username: string,
    password: string,
    clientName = 'goby-web-player',
    deviceId = 'web',
    signal?: AbortSignal,
  ): Promise<LoginResponse> {
    const res = await this.callOp('loginNative', {
      body: { username, password, client_name: clientName, device_id: deviceId },
      options: { signal, anonymous: true },
    });
    this.http.setToken(res.access_token);
    return res;
  }

  async logout(signal?: AbortSignal): Promise<void> {
    try {
      if (this.http.hasToken()) {
        await this.callOp('logoutNative', { options: { signal } });
      }
    } finally {
      this.http.setToken(null);
    }
  }

  getMe(signal?: AbortSignal): Promise<MeResponse> {
    return this.callOp('getCurrentUser', { options: { signal } });
  }

  getHome(limit = 20, signal?: AbortSignal): Promise<HomeResponse> {
    return this.callOp('getHome', { query: { limit }, options: { signal } });
  }

  browseLibrary(
    libraryId: number,
    opts: BrowseLibraryOptions = {},
    signal?: AbortSignal,
  ): Promise<ItemPageResponse> {
    return this.callOp('browseLibrary', {
      path: { libraryId },
      query: {
        kind: opts.kind,
        sort_by: opts.sort_by,
        desc: opts.desc,
        offset: opts.offset,
        limit: opts.limit,
        genre: Array.isArray(opts.genre) ? opts.genre : trimNonEmpty(opts.genre),
        tag: Array.isArray(opts.tag) ? opts.tag : trimNonEmpty(opts.tag),
        year: opts.year,
        year_min: opts.year_min,
        year_max: opts.year_max,
        codec: trimNonEmpty(opts.codec)?.toLowerCase(),
        min_height: opts.min_height,
        max_height: opts.max_height,
        watched: opts.watched,
        favorite: opts.favorite,
        starts_with: trimNonEmpty(opts.starts_with),
      },
      options: { signal },
    });
  }

  getSeriesSeasons(seriesId: number, signal?: AbortSignal): Promise<ItemListResponse> {
    return this.callOp('listSeriesSeasons', { path: { seriesId }, options: { signal } });
  }

  getSeriesEpisodes(
    seriesId: number,
    seasonId?: number,
    signal?: AbortSignal,
  ): Promise<ItemListResponse> {
    return this.callOp('listSeriesEpisodes', {
      path: { seriesId },
      query: { season_id: positiveInt(seasonId) },
      options: { signal },
    });
  }

  getItem(itemId: number, signal?: AbortSignal): Promise<ItemDetail> {
    return this.callOp('getItemDetail', { path: { itemId }, options: { signal } });
  }

  search(query: string, opts: SearchOptions = {}, signal?: AbortSignal): Promise<ItemListResponse> {
    return this.callOp('searchCatalog', {
      query: { q: query, limit: opts.limit, kinds: opts.kinds },
      options: { signal },
    });
  }

  getPlaybackCapabilities(signal?: AbortSignal): Promise<CapabilitiesResponse> {
    return this.callOp('getPlaybackCapabilities', { options: { signal } });
  }

  startPlaybackSession(
    req: PlaybackSessionRequest,
    signal?: AbortSignal,
  ): Promise<PlaybackSessionResponse> {
    return this.callOp('createPlaybackSession', { body: req, options: { signal } });
  }

  reportProgress(payload: PlaybackProgressRequest, signal?: AbortSignal): Promise<void> {
    return this.callOp('reportPlaybackProgress', { body: payload, options: { signal } });
  }

  reportProgressKeepalive(payload: PlaybackProgressRequest): void {
    this.http.sendJsonKeepalive(V1_OPERATION_SPECS.reportPlaybackProgress.path, payload);
  }

  reportStop(payload: PlaybackStopRequest, signal?: AbortSignal): Promise<PlaystateResponse> {
    return this.callOp('reportPlaybackStop', { body: payload, options: { signal } });
  }

  setWatched(itemId: number, watched: boolean, signal?: AbortSignal): Promise<PlaystateResponse> {
    return this.callOp('setItemWatched', {
      path: { itemId },
      body: { watched },
      options: { signal },
    });
  }

  setFavorite(itemId: number, favorite: boolean, signal?: AbortSignal): Promise<PlaystateResponse> {
    return this.callOp('setItemFavorite', {
      path: { itemId },
      body: { favorite },
      options: { signal },
    });
  }

  async changeOwnPassword(
    currentPassword: string,
    newPassword: string,
    signal?: AbortSignal,
  ): Promise<LoginResponse> {
    const res = await this.callOp('changeOwnPassword', {
      body: { current_password: currentPassword, new_password: newPassword },
      options: { signal },
    });
    this.http.setToken(res.access_token);
    return res;
  }

  updateOwnPreferences(
    uiPrefs: Record<string, unknown>,
    signal?: AbortSignal,
  ): Promise<MeResponse> {
    return this.callOp('updateOwnPreferences', {
      body: { ui_prefs: uiPrefs },
      options: { signal },
    });
  }

  listOwnSessions(signal?: AbortSignal): Promise<UserSessionsResponse> {
    return this.callOp('listOwnSessions', { options: { signal } });
  }

  revokeOwnSession(sessionId: number, signal?: AbortSignal): Promise<void> {
    return this.callOp('revokeOwnSession', { path: { sessionId }, options: { signal } });
  }

  getItemDownloadUrl(
    itemId: number,
    opts?: { asset_id?: number; version_id?: number },
    signal?: AbortSignal,
  ): Promise<ItemDownloadResponse> {
    return this.callOp('getItemDownloadUrl', {
      path: { itemId },
      query: {
        asset_id: positiveInt(opts?.asset_id),
        version_id: positiveInt(opts?.version_id),
      },
      options: { signal },
    });
  }

  upsertManualMarker(
    itemId: number,
    payload: UpsertMarkerRequest,
    signal?: AbortSignal,
  ): Promise<MediaMarker> {
    return this.callOp('upsertManualMarker', {
      path: { itemId },
      body: payload,
      options: { signal },
    });
  }

  deleteManualMarker(
    itemId: number,
    kind: 'intro' | 'credits' | 'recap',
    assetId?: number,
    signal?: AbortSignal,
  ): Promise<void> {
    return this.callOp('deleteManualMarker', {
      path: { itemId, kind },
      query: { asset_id: positiveInt(assetId) },
      options: { signal },
    });
  }

  uploadExternalSubtitle(
    itemId: number,
    payload: UploadExternalSubtitleRequest,
    signal?: AbortSignal,
  ): Promise<MediaStream> {
    return this.callOp('uploadExternalSubtitle', {
      path: { itemId },
      body: payload,
      options: { signal },
    });
  }

  listCollections(
    opts?: ListCollectionsOptions,
    signal?: AbortSignal,
  ): Promise<CollectionListResponse> {
    return this.callOp('listCollections', {
      query: { kind: opts?.kind, offset: opts?.offset, limit: opts?.limit },
      options: { signal },
    });
  }

  createCollection(
    input: CreateCollectionInput,
    signal?: AbortSignal,
  ): Promise<CollectionDetail> {
    return this.callOp('createCollection', { body: input, options: { signal } });
  }

  getCollection(collectionId: number, signal?: AbortSignal): Promise<CollectionDetail> {
    return this.callOp('getCollection', { path: { collectionId }, options: { signal } });
  }

  updateCollection(
    collectionId: number,
    input: UpdateCollectionInput,
    signal?: AbortSignal,
  ): Promise<CollectionSummary> {
    return this.callOp('updateCollection', {
      path: { collectionId },
      body: input,
      options: { signal },
    });
  }

  deleteCollection(collectionId: number, signal?: AbortSignal): Promise<void> {
    return this.callOp('deleteCollection', { path: { collectionId }, options: { signal } });
  }

  addCollectionItems(
    collectionId: number,
    itemIds: number[],
    signal?: AbortSignal,
  ): Promise<CollectionDetail> {
    return this.callOp('addCollectionItems', {
      path: { collectionId },
      body: { item_ids: itemIds },
      options: { signal },
    });
  }

  removeCollectionItem(
    collectionId: number,
    itemId: number,
    signal?: AbortSignal,
  ): Promise<CollectionDetail> {
    return this.callOp('removeCollectionItem', {
      path: { collectionId, itemId },
      options: { signal },
    });
  }

  reorderCollectionItems(
    collectionId: number,
    itemIds: number[],
    signal?: AbortSignal,
  ): Promise<CollectionDetail> {
    return this.callOp('reorderCollectionItems', {
      path: { collectionId },
      body: { item_ids: itemIds },
      options: { signal },
    });
  }

  setCollectionShare(
    collectionId: number,
    userId: number,
    canEdit: boolean,
    signal?: AbortSignal,
  ): Promise<CollectionShare> {
    return this.callOp('setCollectionShare', {
      path: { collectionId, userId },
      body: { can_edit: canEdit },
      options: { signal },
    });
  }

  removeCollectionShare(
    collectionId: number,
    userId: number,
    signal?: AbortSignal,
  ): Promise<void> {
    return this.callOp('removeCollectionShare', {
      path: { collectionId, userId },
      options: { signal },
    });
  }

  getEventsUrl(locationOrigin?: string): string | null {
    return this.http.buildEventsUrl(locationOrigin);
  }
}
