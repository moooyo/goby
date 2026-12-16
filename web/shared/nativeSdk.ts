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
  type CollectionCreateRequest,
  type CollectionUpdateRequest,
  type LoginResponse,
  type PlaybackClientCapability,
  type PlaybackProgressRequest,
  type PlaybackSessionRequest,
  type PlaybackStopRequest,
  type UploadExternalSubtitleRequest,
  type UpsertMarkerRequest,
  type User,
  type V1Operations,
} from './generated/v1Types.ts';

export { ApiError, V1_OPERATION_SPECS };
export type { FetchFn, OperationCaller };
export type * from './generated/v1Types.ts';

export type UserRole = User['role'];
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
  readonly v1: OperationCaller<V1Operations>;

  constructor(baseUrl = '', onUnauthorized?: () => void, fetchImpl?: FetchFn) {
    this.http = new HttpClient({
      baseUrl,
      fetchImpl,
      onUnauthorized,
      credentials: 'omit',
      cache: 'no-store',
      createError: (status, code, message) => new NativeApiError(status, code, message),
    });
    this.v1 = this.http.op<V1Operations>(V1_OPERATION_SPECS);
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
    const res = await this.v1('loginNative', {
      body: { username, password, client_name: clientName, device_id: deviceId },
      options: { signal, anonymous: true },
    });
    this.http.setToken(res.access_token);
    return res;
  }

  async logout(signal?: AbortSignal): Promise<void> {
    try {
      if (this.http.hasToken()) {
        await this.v1('logoutNative', { options: { signal } });
      }
    } finally {
      this.http.setToken(null);
    }
  }

  getMe(signal?: AbortSignal) {
    return this.v1('getCurrentUser', { options: { signal } });
  }

  getHome(limit = 20, signal?: AbortSignal) {
    return this.v1('getHome', { query: { limit }, options: { signal } });
  }

  browseLibrary(libraryId: number, opts: BrowseLibraryOptions = {}, signal?: AbortSignal) {
    return this.v1('browseLibrary', {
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

  getSeriesSeasons(seriesId: number, signal?: AbortSignal) {
    return this.v1('listSeriesSeasons', { path: { seriesId }, options: { signal } });
  }

  getSeriesEpisodes(seriesId: number, seasonId?: number, signal?: AbortSignal) {
    return this.v1('listSeriesEpisodes', {
      path: { seriesId },
      query: { season_id: positiveInt(seasonId) },
      options: { signal },
    });
  }

  getItem(itemId: number, signal?: AbortSignal) {
    return this.v1('getItemDetail', { path: { itemId }, options: { signal } });
  }

  search(query: string, opts: SearchOptions = {}, signal?: AbortSignal) {
    return this.v1('searchCatalog', {
      query: { q: query, limit: opts.limit, kinds: opts.kinds },
      options: { signal },
    });
  }

  getPlaybackCapabilities(signal?: AbortSignal) {
    return this.v1('getPlaybackCapabilities', { options: { signal } });
  }

  startPlaybackSession(req: PlaybackSessionRequest, signal?: AbortSignal) {
    return this.v1('createPlaybackSession', { body: req, options: { signal } });
  }

  reportProgress(payload: PlaybackProgressRequest, signal?: AbortSignal) {
    return this.v1('reportPlaybackProgress', { body: payload, options: { signal } });
  }

  reportProgressKeepalive(payload: PlaybackProgressRequest): void {
    this.http.sendJsonKeepalive(V1_OPERATION_SPECS.reportPlaybackProgress.path, payload);
  }

  reportStop(payload: PlaybackStopRequest, signal?: AbortSignal) {
    return this.v1('reportPlaybackStop', { body: payload, options: { signal } });
  }

  setWatched(itemId: number, watched: boolean, signal?: AbortSignal) {
    return this.v1('setItemWatched', { path: { itemId }, body: { watched }, options: { signal } });
  }

  setFavorite(itemId: number, favorite: boolean, signal?: AbortSignal) {
    return this.v1('setItemFavorite', { path: { itemId }, body: { favorite }, options: { signal } });
  }

  async changeOwnPassword(
    currentPassword: string,
    newPassword: string,
    signal?: AbortSignal,
  ): Promise<LoginResponse> {
    const res = await this.v1('changeOwnPassword', {
      body: { current_password: currentPassword, new_password: newPassword },
      options: { signal },
    });
    this.http.setToken(res.access_token);
    return res;
  }

  updateOwnPreferences(uiPrefs: Record<string, unknown>, signal?: AbortSignal) {
    return this.v1('updateOwnPreferences', { body: { ui_prefs: uiPrefs }, options: { signal } });
  }

  listOwnSessions(signal?: AbortSignal) {
    return this.v1('listOwnSessions', { options: { signal } });
  }

  revokeOwnSession(sessionId: number, signal?: AbortSignal) {
    return this.v1('revokeOwnSession', { path: { sessionId }, options: { signal } });
  }

  getItemDownloadUrl(
    itemId: number,
    opts?: { asset_id?: number; version_id?: number },
    signal?: AbortSignal,
  ) {
    return this.v1('getItemDownloadUrl', {
      path: { itemId },
      query: {
        asset_id: positiveInt(opts?.asset_id),
        version_id: positiveInt(opts?.version_id),
      },
      options: { signal },
    });
  }

  upsertManualMarker(itemId: number, payload: UpsertMarkerRequest, signal?: AbortSignal) {
    return this.v1('upsertManualMarker', { path: { itemId }, body: payload, options: { signal } });
  }

  deleteManualMarker(
    itemId: number,
    kind: 'intro' | 'credits' | 'recap',
    assetId?: number,
    signal?: AbortSignal,
  ) {
    return this.v1('deleteManualMarker', {
      path: { itemId, kind },
      query: { asset_id: positiveInt(assetId) },
      options: { signal },
    });
  }

  uploadExternalSubtitle(
    itemId: number,
    payload: UploadExternalSubtitleRequest,
    signal?: AbortSignal,
  ) {
    return this.v1('uploadExternalSubtitle', {
      path: { itemId },
      body: payload,
      options: { signal },
    });
  }

  listCollections(opts?: ListCollectionsOptions, signal?: AbortSignal) {
    return this.v1('listCollections', {
      query: { kind: opts?.kind, offset: opts?.offset, limit: opts?.limit },
      options: { signal },
    });
  }

  createCollection(input: CollectionCreateRequest, signal?: AbortSignal) {
    return this.v1('createCollection', { body: input, options: { signal } });
  }

  getCollection(collectionId: number, signal?: AbortSignal) {
    return this.v1('getCollection', { path: { collectionId }, options: { signal } });
  }

  updateCollection(collectionId: number, input: CollectionUpdateRequest, signal?: AbortSignal) {
    return this.v1('updateCollection', {
      path: { collectionId },
      body: input,
      options: { signal },
    });
  }

  deleteCollection(collectionId: number, signal?: AbortSignal) {
    return this.v1('deleteCollection', { path: { collectionId }, options: { signal } });
  }

  addCollectionItems(collectionId: number, itemIds: number[], signal?: AbortSignal) {
    return this.v1('addCollectionItems', {
      path: { collectionId },
      body: { item_ids: itemIds },
      options: { signal },
    });
  }

  removeCollectionItem(collectionId: number, itemId: number, signal?: AbortSignal) {
    return this.v1('removeCollectionItem', {
      path: { collectionId, itemId },
      options: { signal },
    });
  }

  reorderCollectionItems(collectionId: number, itemIds: number[], signal?: AbortSignal) {
    return this.v1('reorderCollectionItems', {
      path: { collectionId },
      body: { item_ids: itemIds },
      options: { signal },
    });
  }

  setCollectionShare(collectionId: number, userId: number, canEdit: boolean, signal?: AbortSignal) {
    return this.v1('setCollectionShare', {
      path: { collectionId, userId },
      body: { can_edit: canEdit },
      options: { signal },
    });
  }

  removeCollectionShare(collectionId: number, userId: number, signal?: AbortSignal) {
    return this.v1('removeCollectionShare', {
      path: { collectionId, userId },
      options: { signal },
    });
  }

  getEventsUrl(locationOrigin?: string): string | null {
    return this.http.buildEventsUrl(locationOrigin);
  }
}
