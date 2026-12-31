// Protocol-neutral Native API v1 and MediaPlane v1 TypeScript SDK.
// Zero Emby coupling: all timestamps/durations are in milliseconds and IDs are int64 numbers.

import {
  ApiError,
  HttpClient,
  buildOperationPath,
  createOperationBinders,
  positiveInt,
  trimNonEmpty,
  type FetchFn,
  type OpById,
  type OpByIdBody,
  type OpNoArgs,
  type OpWithBody,
  type OperationCaller,
} from './httpClient.ts';
import {
  V1_OPERATION_SPECS,
  type LoginResponse,
  type PlaybackClientCapability,
  type PlaybackProgressRequest,
  type User,
  type V1Operations,
} from './generated/v1Types.ts';

export { ApiError, V1_OPERATION_SPECS };
export type { FetchFn, OperationCaller };
export type * from './generated/v1Types.ts';

export type UserRole = User['role'];
export type BrowseCatalogOptions = V1Operations['browseCatalog']['queryParams'];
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
  protected pendingLogout: Promise<void> | null = null;

  // Bound 1-to-1 /api/v1 operations
  readonly getSeriesSeasons: OpById<V1Operations, 'listSeriesSeasons'>;
  readonly getItem: OpById<V1Operations, 'getItemDetail'>;
  readonly getPlaybackCapabilities: OpNoArgs<V1Operations, 'getPlaybackCapabilities'>;
  readonly startPlaybackSession: OpWithBody<V1Operations, 'createPlaybackSession'>;
  readonly reportProgress: OpWithBody<V1Operations, 'reportPlaybackProgress'>;
  readonly reportStop: OpWithBody<V1Operations, 'reportPlaybackStop'>;
  readonly deleteOwnPasskey: OpById<V1Operations, 'deleteOwnPasskey'>;
  readonly upsertManualMarker: OpByIdBody<V1Operations, 'upsertManualMarker'>;
  readonly uploadExternalSubtitle: OpByIdBody<V1Operations, 'uploadExternalSubtitle'>;
  readonly createCollection: OpWithBody<V1Operations, 'createCollection'>;
  readonly getCollection: OpById<V1Operations, 'getCollection'>;
  readonly updateCollection: OpByIdBody<V1Operations, 'updateCollection'>;
  readonly deleteCollection: OpById<V1Operations, 'deleteCollection'>;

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
    const b = createOperationBinders(this.v1);

    this.getSeriesSeasons = b.byId('listSeriesSeasons', 'seriesId');
    this.getItem = b.byId('getItemDetail', 'itemId');
    this.getPlaybackCapabilities = b.noArgs('getPlaybackCapabilities');
    this.startPlaybackSession = b.withBody('createPlaybackSession');
    this.reportProgress = b.withBody('reportPlaybackProgress');
    this.reportStop = b.withBody('reportPlaybackStop');
    this.deleteOwnPasskey = b.byId('deleteOwnPasskey', 'passkeyId');
    this.upsertManualMarker = b.byIdBody('upsertManualMarker', 'itemId');
    this.uploadExternalSubtitle = b.byIdBody('uploadExternalSubtitle', 'itemId');
    this.createCollection = b.withBody('createCollection');
    this.getCollection = b.byId('getCollection', 'collectionId');
    this.updateCollection = b.byIdBody('updateCollection', 'collectionId');
    this.deleteCollection = b.byId('deleteCollection', 'collectionId');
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

  getEventsUrl(locationOrigin?: string): string | null {
    return this.http.buildEventsUrl(locationOrigin);
  }

  reportProgressKeepalive(payload: PlaybackProgressRequest): void {
    this.http.sendJsonKeepalive(V1_OPERATION_SPECS.reportPlaybackProgress.path, payload);
  }

  protected trackLogoutPromise(req: Promise<unknown>): void {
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

  protected async waitForPendingLogout(signal?: AbortSignal): Promise<void> {
    while (this.pendingLogout) {
      if (signal?.aborted) {
        const err = new Error('The operation was aborted.');
        err.name = 'AbortError';
        throw err;
      }
      await this.pendingLogout;
    }
  }

  protected async authenticate(
    username: string,
    password: string,
    clientName = 'goby-web-player',
    deviceId = 'web',
    signal?: AbortSignal,
  ): Promise<LoginResponse> {
    const startEpoch = this.http.getAuthEpoch();
    await this.waitForPendingLogout(signal);
    if (signal?.aborted || this.http.getAuthEpoch() !== startEpoch) {
      const err = new Error('The operation was aborted.');
      err.name = 'AbortError';
      throw err;
    }
    const res = await this.v1('loginNative', {
      body: { username, password, client_name: clientName, device_id: deviceId },
      options: { signal, anonymous: true },
    });
    if (signal?.aborted || this.http.getAuthEpoch() !== startEpoch) {
      await this.revokeTransientSession(res.access_token);
      const err = new Error('The operation was aborted.');
      err.name = 'AbortError';
      throw err;
    }
    this.http.setToken(res.access_token);
    return res;
  }

  beginPasskeyLogin(signal?: AbortSignal) {
    return this.v1('beginPasskeyLogin', {
      body: {},
      options: { signal, anonymous: true },
    });
  }

  protected async revokeTransientSession(accessToken: string): Promise<void> {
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

  protected async finishPasskeyAuthenticate(
    challengeId: string,
    credential: Record<string, unknown>,
    clientName = 'goby-web-player',
    deviceId = 'web',
    signal?: AbortSignal,
    expectedAuthEpoch?: number,
  ): Promise<LoginResponse> {
    const startEpoch = expectedAuthEpoch ?? this.http.getAuthEpoch();
    if (signal?.aborted || this.http.getAuthEpoch() !== startEpoch) {
      const err = new Error('The operation was aborted.');
      err.name = 'AbortError';
      throw err;
    }
    await this.waitForPendingLogout(signal);
    if (signal?.aborted || this.http.getAuthEpoch() !== startEpoch) {
      const err = new Error('The operation was aborted.');
      err.name = 'AbortError';
      throw err;
    }
    const res = await this.v1('finishPasskeyLogin', {
      body: {
        challenge_id: challengeId,
        credential,
        client_name: clientName,
        device_id: deviceId,
      },
      options: { signal, anonymous: true },
    });
    if (signal?.aborted || this.http.getAuthEpoch() !== startEpoch) {
      await this.revokeTransientSession(res.access_token);
      const err = new Error('The operation was aborted.');
      err.name = 'AbortError';
      throw err;
    }
    this.http.setToken(res.access_token);
    return res;
  }

  beginPasskeyRegistration(signal?: AbortSignal) {
    return this.v1('beginPasskeyRegistration', {
      body: {},
      options: { signal },
    });
  }

  finishPasskeyRegistration(
    challengeId: string,
    name: string,
    credential: Record<string, unknown>,
    signal?: AbortSignal,
  ) {
    return this.v1('finishPasskeyRegistration', {
      body: {
        challenge_id: challengeId,
        name: trimNonEmpty(name),
        credential,
      },
      options: { signal },
    });
  }

  protected dispatchTrackedLogout(token: string | null, signal?: AbortSignal): Promise<void> {
    const req = this.v1('logoutNative', {
      options: {
        signal,
        anonymous: true,
        suppressUnauthorized: true,
        keepalive: true,
        ...(token ? { headers: { Authorization: `Bearer ${token}` } } : {}),
      },
    });
    this.trackLogoutPromise(req);
    return req.then(() => undefined);
  }

  async logout(signal?: AbortSignal): Promise<void> {
    const hadAuth = this.http.hasAuth();
    const token = this.http.getToken();
    // Clear local credentials before awaiting network so a slow logout never
    // wipes out a newer session established while the request is in flight.
    this.http.setToken(null);
    this.http.setCookieAuth(false);
    if (!hadAuth) {
      return;
    }
    await this.dispatchTrackedLogout(token, signal);
  }

  async changeOwnPassword(
    currentPassword: string,
    newPassword: string,
    signal?: AbortSignal,
  ): Promise<LoginResponse> {
    const startEpoch = this.http.getAuthEpoch();
    const res = await this.v1('changeOwnPassword', {
      body: { current_password: currentPassword, new_password: newPassword },
      options: { signal },
    });
    if (signal?.aborted || this.http.getAuthEpoch() !== startEpoch) {
      await this.revokeTransientSession(res.access_token);
      const err = new Error('The operation was aborted.');
      err.name = 'AbortError';
      throw err;
    }
    this.http.setToken(res.access_token);
    return res;
  }

  getMe(signal?: AbortSignal, opts?: { suppressUnauthorized?: boolean }) {
    return this.v1('getCurrentUser', {
      options: {
        signal,
        ...(opts?.suppressUnauthorized ? { suppressUnauthorized: true } : {}),
      },
    });
  }

  getHome(limit = 20, signal?: AbortSignal) {
    return this.v1('getHome', { query: { limit }, options: { signal } });
  }

  browseCatalog(opts: BrowseCatalogOptions = {}, signal?: AbortSignal) {
    return this.v1('browseCatalog', {
      query: {
        ...opts,
        genre: trimNonEmpty(opts.genre),
        starts_with: trimNonEmpty(opts.starts_with),
      },
      options: { signal },
    });
  }

  browseLibrary(libraryId: number, opts: BrowseLibraryOptions = {}, signal?: AbortSignal) {
    return this.v1('browseLibrary', {
      path: { libraryId },
      query: {
        ...opts,
        genre: Array.isArray(opts.genre) ? opts.genre : trimNonEmpty(opts.genre),
        tag: Array.isArray(opts.tag) ? opts.tag : trimNonEmpty(opts.tag),
        codec: trimNonEmpty(opts.codec)?.toLowerCase(),
        starts_with: trimNonEmpty(opts.starts_with),
      },
      options: { signal },
    });
  }

  getSeriesEpisodes(seriesId: number, seasonId?: number, signal?: AbortSignal) {
    return this.v1('listSeriesEpisodes', {
      path: { seriesId },
      query: { season_id: positiveInt(seasonId) },
      options: { signal },
    });
  }

  search(query: string, opts: SearchOptions = {}, signal?: AbortSignal) {
    return this.v1('searchCatalog', {
      query: { q: query, limit: opts.limit, kinds: opts.kinds },
      options: { signal },
    });
  }

  setWatched(itemId: number, watched: boolean, signal?: AbortSignal) {
    return this.v1('setItemWatched', { path: { itemId }, body: { watched }, options: { signal } });
  }

  setFavorite(itemId: number, favorite: boolean, signal?: AbortSignal) {
    return this.v1('setItemFavorite', { path: { itemId }, body: { favorite }, options: { signal } });
  }

  listOwnSessions(signal?: AbortSignal) {
    return this.v1('listOwnSessions', { options: { signal } });
  }

  revokeOwnSession(sessionId: number, signal?: AbortSignal) {
    return this.v1('revokeOwnSession', { path: { sessionId }, options: { signal } });
  }

  listOwnPasskeys(signal?: AbortSignal) {
    return this.v1('listOwnPasskeys', { options: { signal } });
  }

  updateOwnPreferences(uiPrefs: Record<string, unknown>, signal?: AbortSignal) {
    return this.v1('updateOwnPreferences', {
      body: { ui_prefs: uiPrefs },
      options: { signal },
    });
  }

  getItemDownloadUrl(
    itemId: number,
    opts?: { asset_id?: number; version_id?: number },
    signal?: AbortSignal,
  ) {
    return this.v1('getItemDownloadUrl', {
      path: { itemId },
      query: { asset_id: positiveInt(opts?.asset_id), version_id: positiveInt(opts?.version_id) },
      options: { signal },
    });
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

  listCollections(opts?: ListCollectionsOptions, signal?: AbortSignal) {
    return this.v1('listCollections', { query: opts, options: { signal } });
  }

  addCollectionItems(collectionId: number, itemIds: number[], signal?: AbortSignal) {
    return this.v1('addCollectionItems', {
      path: { collectionId },
      body: { item_ids: itemIds },
      options: { signal },
    });
  }

  removeCollectionItem(collectionId: number, itemId: number, signal?: AbortSignal) {
    return this.v1('removeCollectionItem', { path: { collectionId, itemId }, options: { signal } });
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
    return this.v1('removeCollectionShare', { path: { collectionId, userId }, options: { signal } });
  }
}

/**
 * Resolves a media URL via `client.resolveMediaUrl`, returning `null` for empty,
 * malformed, or untrusted URLs instead of throwing during React render.
 */
export function safeResolveMediaUrl(
  client: Pick<GobyNativeClient, 'resolveMediaUrl'>,
  rawUrl: string | null | undefined,
): string | null {
  if (!rawUrl) return null;
  try {
    const resolved = client.resolveMediaUrl(rawUrl);
    return resolved || null;
  } catch {
    return null;
  }
}
