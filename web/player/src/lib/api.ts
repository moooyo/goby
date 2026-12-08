import type {
  AuthSession,
  BackgroundPreviewResponse,
  DisplayPreferences,
  ItemQuery,
  ItemsResponse,
  MediaItem,
  MediaStream,
  NativeCatalogItem,
  NativeCatalogSearchOptions,
  NativeCatalogSearchResponse,
  NativeHomeLibraryCount,
  NativeHomeOptions,
  NativeHomeResponse,
  NativePlaybackAudioTrack,
  NativePlaybackCapabilities,
  NativePlaybackMarker,
  NativePlaybackMode,
  NativePlaybackSessionRequest,
  NativePlaybackSessionResponse,
  NativePlaybackSessionTicket,
  NativePlaybackSubtitleTrack,
  NativeSubtitleDeliveryMethod,
  PlaybackEvent,
  PlaybackInfo,
  PlaybackOptions,
  PlaybackSession,
  SearchHintsResponse,
  SignedMediaTicket,
  SystemInfo,
  ThemeMediaResponse,
  User,
  UserConfiguration,
  UserData,
} from '../types.ts';
import { NATIVE_HLS_STARTUP_RETRY_MS } from './nativeHLSStartup.ts';
import {
  buildNativePlaybackSessionRequest,
  buildNativePlaybackStartupState,
} from './playback/nativeSession.ts';
import { applyUserConfiguration, configurePreferencePersistence, resolveItemPreferences, setPreferenceScope } from './preferences.ts';
import { remoteCommands } from './remoteControl.ts';
import { loadSubtitleText } from './subtitlePlayback.ts';
import { isBundledAssRendererAvailable } from './subtitles/ass/AssRendererAdapter.ts';
import { collectFontAttachments } from './subtitles/ass/fontLoader.ts';
import { detectSubtitleCapabilities, type SubtitleCapabilities } from './subtitles/subtitleCapabilities.ts';

export type {
  NativeCatalogItem,
  NativeCatalogSearchOptions,
  NativeCatalogSearchResponse,
  NativeHomeLibraryCount,
  NativeHomeOptions,
  NativeHomeResponse,
  NativePlaybackAudioTrack,
  NativePlaybackCapabilities,
  NativePlaybackMarker,
  NativePlaybackMode,
  NativePlaybackSessionRequest,
  NativePlaybackSessionResponse,
  NativePlaybackSessionTicket,
  NativePlaybackSubtitleTrack,
  NativeSubtitleDeliveryMethod,
  SignedMediaTicket,
} from '../types.ts';

const SESSION_KEY = 'goby.player.session.v1';
const DEVICE_KEY = 'goby.player.device.v1';
const FIELDS = 'Overview,OriginalTitle,ProductionYear,CommunityRating,OfficialRating,Genres,People,MediaSources,MediaStreams,Chapters,PrimaryImageAspectRatio,ChildCount,DateCreated';
const CLIENT = 'Goby Player';
const NATIVE_HLS_EXTERNAL_TEXT_FEATURE = 'GobyNativeHLSExternalTextV1';
const MSE_HLS_EXTERNAL_TEXT_FEATURE = 'GobyMSEHLSExternalTextV1';
const NATIVE_HLS_STARTUP_RECOVERY_FEATURE = 'GobyNativeHLSStartupRecoveryV1';
const CLIENT_ASS_FEATURE = 'GobyClientASSV1';
const CLIENT_PGS_FEATURE = 'GobyClientPGSV1';
const MEDIA_TICKET_TTL_SECONDS = 900;
export const MEDIA_TICKET_QUERY_PARAM = 'goby_ticket';
export type HLSExternalTextTransport = 'native' | 'mse';
type HLSFeatures = { externalText?: HLSExternalTextTransport; startupRecovery?: boolean; mse?: boolean; fmp4?: boolean };
type Query = Record<string, string | number | boolean | undefined>;

const NATIVE_PLAYBACK_MODES = new Set<string>([
  'direct_play',
  'native_fmp4_hls',
  'transcode_hls',
]);

const NATIVE_SUBTITLE_DELIVERY_METHODS = new Set<string>([
  'External',
  'Embed',
  'Encode',
  'Hls',
]);

function isNativePlaybackMode(value: unknown): value is NativePlaybackMode {
  return typeof value === 'string' && NATIVE_PLAYBACK_MODES.has(value);
}

function isNativeSubtitleDeliveryMethod(value: unknown): value is NativeSubtitleDeliveryMethod {
  return typeof value === 'string' && NATIVE_SUBTITLE_DELIVERY_METHODS.has(value);
}

export function parseNativePlaybackCapabilities(value: unknown): NativePlaybackCapabilities {
  if (!value || typeof value !== 'object' || Array.isArray(value)) return {};
  const raw = value as Record<string, unknown>;
  const parsed: NativePlaybackCapabilities = {};
  if (typeof raw.NativePlaybackV1 === 'boolean') parsed.NativePlaybackV1 = raw.NativePlaybackV1;
  if (typeof raw.DemuxedMultiAudioHLS === 'boolean') parsed.DemuxedMultiAudioHLS = raw.DemuxedMultiAudioHLS;
  if (typeof raw.NativeFMP4Remux === 'boolean') parsed.NativeFMP4Remux = raw.NativeFMP4Remux;
  if (typeof raw.SignedMediaTickets === 'boolean') parsed.SignedMediaTickets = raw.SignedMediaTickets;
  if (typeof raw.ClientPGSExternal === 'boolean') parsed.ClientPGSExternal = raw.ClientPGSExternal;
  if (typeof raw.ClientASSExternal === 'boolean') parsed.ClientASSExternal = raw.ClientASSExternal;
  if (typeof raw.SingleRTTPlaybackSession === 'boolean') parsed.SingleRTTPlaybackSession = raw.SingleRTTPlaybackSession;
  if (typeof raw.NativeHomeV1 === 'boolean') parsed.NativeHomeV1 = raw.NativeHomeV1;
  if (typeof raw.NativeCatalogSearchV1 === 'boolean') parsed.NativeCatalogSearchV1 = raw.NativeCatalogSearchV1;
  return parsed;
}

export function parseSignedMediaTicket(value: unknown): SignedMediaTicket {
  if (!value || typeof value !== 'object' || Array.isArray(value)) {
    throw new ApiError(200, 'invalid_response', 'The server returned an invalid signed media ticket.');
  }
  const raw = value as Record<string, unknown>;
  if (
    typeof raw.Ticket !== 'string' || !raw.Ticket.trim() ||
    typeof raw.ItemId !== 'string' || !raw.ItemId.trim() ||
    typeof raw.PathPrefix !== 'string' || !raw.PathPrefix.startsWith('/') ||
    typeof raw.ExpiresUnix !== 'number' || !Number.isFinite(raw.ExpiresUnix) || raw.ExpiresUnix <= 0 ||
    typeof raw.TtlSeconds !== 'number' || !Number.isFinite(raw.TtlSeconds) || raw.TtlSeconds <= 0
  ) {
    throw new ApiError(200, 'invalid_response', 'The server returned an invalid signed media ticket.');
  }
  return {
    Ticket: raw.Ticket,
    ItemId: raw.ItemId,
    PathPrefix: raw.PathPrefix,
    ExpiresUnix: raw.ExpiresUnix,
    TtlSeconds: raw.TtlSeconds,
  };
}

function isPlainObject(value: unknown): value is Record<string, unknown> {
  return Boolean(value && typeof value === 'object' && !Array.isArray(value));
}

function resolveDefaultOrigin(): string | undefined {
  if (typeof window !== 'undefined' && typeof window.location?.origin === 'string' && window.location.origin !== 'null') {
    return window.location.origin;
  }
  return undefined;
}

function validateNativeMediaUrl(rawUrl: unknown, baseOrigin?: string): string {
  if (typeof rawUrl !== 'string' || !rawUrl.trim()) {
    throw new ApiError(200, 'invalid_response', 'The server returned an empty native media URL.');
  }
  const trimmed = rawUrl.trim();
  const origin = baseOrigin ?? resolveDefaultOrigin();
  const isRelative = trimmed.startsWith('/') && !trimmed.startsWith('//');
  const normalized = isRelative ? trimmed.replace(/^\/(Videos|Audio|Items|Users)\//i, '/emby/$1/') : trimmed;

  let parsed: URL;
  let preserveRelative = false;
  try {
    if (origin) {
      parsed = new URL(normalized, origin);
      if (
        (parsed.protocol !== 'http:' && parsed.protocol !== 'https:') ||
        parsed.origin !== origin ||
        parsed.username ||
        parsed.password
      ) {
        throw new ApiError(0, 'untrusted_media_url', 'The server returned media on an unexpected origin.');
      }
    } else if (isRelative) {
      parsed = new URL(normalized, 'https://goby-native.invalid');
      preserveRelative = true;
    } else {
      throw new ApiError(0, 'untrusted_media_url', 'The server returned media on an unexpected origin.');
    }
  } catch (error) {
    if (error instanceof ApiError) throw error;
    throw new ApiError(0, 'untrusted_media_url', 'The server returned an invalid media URL.');
  }

  parsed.pathname = parsed.pathname.replace(/^\/(Videos|Audio|Items|Users)\//i, '/emby/$1/');
  for (const key of parsed.searchParams.keys()) {
    const lower = key.toLowerCase();
    if (lower === 'api_key' || lower === 'x-emby-token') {
      throw new ApiError(0, 'untrusted_media_url', 'Native playback URLs must not expose legacy api_key credentials.');
    }
  }
  return preserveRelative ? `${parsed.pathname}${parsed.search}${parsed.hash}` : parsed.href;
}

function parseNativePlaybackSessionTicket(value: unknown): NativePlaybackSessionTicket {
  if (!isPlainObject(value)) {
    throw new ApiError(200, 'invalid_response', 'The server returned an invalid playback session ticket.');
  }
  const ticket = value.Ticket;
  const pathPrefix = value.PathPrefix;
  const expiresUnix = value.ExpiresUnix;
  const ttlSeconds = value.TtlSeconds;
  if (
    typeof ticket !== 'string' || !ticket.trim() ||
    typeof pathPrefix !== 'string' || !pathPrefix.startsWith('/') || pathPrefix.startsWith('//') ||
    typeof expiresUnix !== 'number' || !Number.isFinite(expiresUnix) || expiresUnix <= 0 ||
    typeof ttlSeconds !== 'number' || !Number.isFinite(ttlSeconds) || ttlSeconds <= 0
  ) {
    throw new ApiError(200, 'invalid_response', 'The server returned an invalid playback session ticket.');
  }
  return {
    Ticket: ticket,
    PathPrefix: pathPrefix,
    ExpiresUnix: expiresUnix,
    TtlSeconds: ttlSeconds,
  };
}

function parseNativePlaybackAudioTrack(value: unknown): NativePlaybackAudioTrack {
  if (!isPlainObject(value)) {
    throw new ApiError(200, 'invalid_response', 'The server returned an invalid native audio track.');
  }
  const index = value.Index;
  const displayTitle = value.DisplayTitle;
  const isDefault = value.IsDefault;
  const isSelected = value.IsSelected;
  const language = value.Language;
  const codec = value.Codec;
  const channels = value.Channels;
  if (
    typeof index !== 'number' || !Number.isInteger(index) ||
    typeof displayTitle !== 'string' ||
    typeof isDefault !== 'boolean' ||
    typeof isSelected !== 'boolean'
  ) {
    throw new ApiError(200, 'invalid_response', 'The server returned an invalid native audio track.');
  }
  if (language !== undefined && typeof language !== 'string') {
    throw new ApiError(200, 'invalid_response', 'The server returned an invalid native audio track.');
  }
  if (codec !== undefined && typeof codec !== 'string') {
    throw new ApiError(200, 'invalid_response', 'The server returned an invalid native audio track.');
  }
  if (channels !== undefined && (typeof channels !== 'number' || !Number.isFinite(channels) || channels < 0)) {
    throw new ApiError(200, 'invalid_response', 'The server returned an invalid native audio track.');
  }
  return {
    Index: index,
    ...(language !== undefined ? { Language: language } : {}),
    DisplayTitle: displayTitle,
    ...(codec !== undefined ? { Codec: codec } : {}),
    ...(channels !== undefined ? { Channels: channels } : {}),
    IsDefault: isDefault,
    IsSelected: isSelected,
  };
}

function parseNativePlaybackSubtitleTrack(value: unknown, baseOrigin?: string): NativePlaybackSubtitleTrack {
  if (!isPlainObject(value)) {
    throw new ApiError(200, 'invalid_response', 'The server returned an invalid native subtitle track.');
  }
  const index = value.Index;
  const displayTitle = value.DisplayTitle;
  const isDefault = value.IsDefault;
  const isForced = value.IsForced;
  const isExternal = value.IsExternal;
  const deliveryMethod = value.DeliveryMethod;
  const language = value.Language;
  const codec = value.Codec;
  const rawExternalUrl = value.ExternalUrl;
  if (
    typeof index !== 'number' || !Number.isInteger(index) ||
    typeof displayTitle !== 'string' ||
    typeof isDefault !== 'boolean' ||
    typeof isForced !== 'boolean' ||
    typeof isExternal !== 'boolean' ||
    !isNativeSubtitleDeliveryMethod(deliveryMethod)
  ) {
    throw new ApiError(200, 'invalid_response', 'The server returned an invalid native subtitle track.');
  }
  if (language !== undefined && typeof language !== 'string') {
    throw new ApiError(200, 'invalid_response', 'The server returned an invalid native subtitle track.');
  }
  if (codec !== undefined && typeof codec !== 'string') {
    throw new ApiError(200, 'invalid_response', 'The server returned an invalid native subtitle track.');
  }
  if (rawExternalUrl !== undefined && typeof rawExternalUrl !== 'string') {
    throw new ApiError(200, 'invalid_response', 'The server returned an invalid native subtitle track.');
  }
  const externalUrl =
    rawExternalUrl !== undefined && rawExternalUrl.trim() !== ''
      ? validateNativeMediaUrl(rawExternalUrl, baseOrigin)
      : undefined;
  return {
    Index: index,
    ...(language !== undefined ? { Language: language } : {}),
    DisplayTitle: displayTitle,
    ...(codec !== undefined ? { Codec: codec } : {}),
    IsDefault: isDefault,
    IsForced: isForced,
    IsExternal: isExternal,
    DeliveryMethod: deliveryMethod,
    ...(externalUrl !== undefined ? { ExternalUrl: externalUrl } : {}),
  };
}

function parseNativePlaybackMarker(value: unknown): NativePlaybackMarker {
  if (!isPlainObject(value)) {
    throw new ApiError(200, 'invalid_response', 'The server returned an invalid native playback marker.');
  }
  const type = value.Type;
  const startTicks = value.StartTicks;
  const endTicks = value.EndTicks;
  if (
    (type !== 'intro' && type !== 'credits') ||
    typeof startTicks !== 'number' || !Number.isFinite(startTicks) || startTicks < 0 ||
    typeof endTicks !== 'number' || !Number.isFinite(endTicks) || endTicks <= startTicks
  ) {
    throw new ApiError(200, 'invalid_response', 'The server returned an invalid native playback marker.');
  }
  return {
    Type: type,
    StartTicks: startTicks,
    EndTicks: endTicks,
  };
}

export function parseNativePlaybackSessionResponse(
  value: unknown,
  baseOrigin?: string,
): NativePlaybackSessionResponse {
  if (!isPlainObject(value)) {
    throw new ApiError(200, 'invalid_response', 'The server returned an invalid native playback session.');
  }
  const playSessionId = value.PlaySessionId;
  const itemId = value.ItemId;
  const mediaSourceId = value.MediaSourceId;
  const container = value.Container;
  const runTimeTicks = value.RunTimeTicks;
  const resumePositionTicks = value.ResumePositionTicks;
  const playbackMode = value.PlaybackMode;
  const rawAudioTracks = value.AudioTracks;
  const rawSubtitleTracks = value.SubtitleTracks;
  if (
    typeof playSessionId !== 'string' || !playSessionId.trim() ||
    typeof itemId !== 'string' || !itemId.trim() ||
    typeof mediaSourceId !== 'string' || !mediaSourceId.trim() ||
    typeof container !== 'string' ||
    typeof runTimeTicks !== 'number' || !Number.isFinite(runTimeTicks) || runTimeTicks < 0 ||
    typeof resumePositionTicks !== 'number' || !Number.isFinite(resumePositionTicks) || resumePositionTicks < 0 ||
    !isNativePlaybackMode(playbackMode) ||
    !Array.isArray(rawAudioTracks) ||
    !Array.isArray(rawSubtitleTracks)
  ) {
    throw new ApiError(200, 'invalid_response', 'The server returned an invalid native playback session.');
  }

  const streamUrl = validateNativeMediaUrl(value.StreamUrl, baseOrigin);
  const ticket = parseNativePlaybackSessionTicket(value.Ticket);
  const audioTracks = rawAudioTracks.map(parseNativePlaybackAudioTrack);
  const subtitleTracks = rawSubtitleTracks.map((entry: unknown) => parseNativePlaybackSubtitleTrack(entry, baseOrigin));

  let markers: NativePlaybackMarker[] | undefined;
  const rawMarkers = value.Markers;
  if (rawMarkers !== undefined && rawMarkers !== null) {
    if (!Array.isArray(rawMarkers)) {
      throw new ApiError(200, 'invalid_response', 'The server returned invalid playback markers.');
    }
    markers = rawMarkers.map(parseNativePlaybackMarker);
  }

  return {
    PlaySessionId: playSessionId,
    ItemId: itemId,
    MediaSourceId: mediaSourceId,
    Container: container,
    RunTimeTicks: runTimeTicks,
    ResumePositionTicks: resumePositionTicks,
    PlaybackMode: playbackMode,
    StreamUrl: streamUrl,
    Ticket: ticket,
    AudioTracks: audioTracks,
    SubtitleTracks: subtitleTracks,
    ...(markers && markers.length > 0 ? { Markers: markers } : {}),
  };
}

export function parseNativeCatalogItem(value: unknown): NativeCatalogItem {
  if (!isPlainObject(value)) {
    throw new ApiError(200, 'invalid_response', 'The server returned an invalid catalog item.');
  }
  const id = value.Id;
  const name = value.Name;
  const type = value.Type;
  if (
    typeof id !== 'string' || !id.trim() ||
    typeof name !== 'string' ||
    typeof type !== 'string' || !type.trim()
  ) {
    throw new ApiError(200, 'invalid_response', 'The server returned an invalid catalog item.');
  }

  const item: NativeCatalogItem = {
    Id: id,
    Name: name,
    Type: type,
  };

  const stringFields = [
    'SortName', 'OriginalTitle', 'Overview', 'PremiereDate', 'OfficialRating',
    'DateCreated', 'ParentId', 'SeriesId', 'SeriesName', 'SeasonId', 'SeasonName',
    'PrimaryImageTag', 'BackdropImageTag', 'ThumbImageTag', 'LastPlayedDate', 'Container',
  ] as const;
  for (const field of stringFields) {
    const rawField = value[field];
    if (rawField !== undefined && rawField !== null) {
      if (typeof rawField !== 'string') {
        throw new ApiError(200, 'invalid_response', `The server returned an invalid catalog item ${field}.`);
      }
      item[field] = rawField;
    }
  }

  const numberFields = [
    'ProductionYear', 'CommunityRating', 'RunTimeTicks', 'IndexNumber',
    'ParentIndexNumber', 'ChildCount', 'PrimaryImageAspectRatio',
    'PlaybackPositionTicks', 'PlayedPercentage', 'UnplayedItemCount',
  ] as const;
  for (const field of numberFields) {
    const rawField = value[field];
    if (rawField !== undefined && rawField !== null) {
      if (typeof rawField !== 'number' || !Number.isFinite(rawField)) {
        throw new ApiError(200, 'invalid_response', `The server returned an invalid catalog item ${field}.`);
      }
      item[field] = rawField;
    }
  }

  const boolFields = ['Played', 'IsFavorite'] as const;
  for (const field of boolFields) {
    const rawField = value[field];
    if (rawField !== undefined && rawField !== null) {
      if (typeof rawField !== 'boolean') {
        throw new ApiError(200, 'invalid_response', `The server returned an invalid catalog item ${field}.`);
      }
      item[field] = rawField;
    }
  }

  const rawGenres = value.Genres;
  if (rawGenres !== undefined && rawGenres !== null) {
    if (!Array.isArray(rawGenres) || rawGenres.some((entry: unknown) => typeof entry !== 'string')) {
      throw new ApiError(200, 'invalid_response', 'The server returned invalid catalog item Genres.');
    }
    item.Genres = rawGenres.slice() as string[];
  }

  return item;
}

function parseNativeCatalogItemList(value: unknown, fieldName: string): NativeCatalogItem[] {
  if (value === undefined || value === null) return [];
  if (!Array.isArray(value)) {
    throw new ApiError(200, 'invalid_response', `The server returned an invalid ${fieldName} list.`);
  }
  return value.map(parseNativeCatalogItem);
}

function parseNativeHomeLibraryCount(value: unknown): NativeHomeLibraryCount {
  if (!isPlainObject(value)) {
    throw new ApiError(200, 'invalid_response', 'The server returned invalid home library counts.');
  }
  const movieCount = value.MovieCount;
  const seriesCount = value.SeriesCount;
  const episodeCount = value.EpisodeCount;
  const audioCount = value.AudioCount;
  const libraryId = value.LibraryId;
  const name = value.Name;
  if (
    typeof movieCount !== 'number' || !Number.isFinite(movieCount) || movieCount < 0 ||
    typeof seriesCount !== 'number' || !Number.isFinite(seriesCount) || seriesCount < 0 ||
    typeof episodeCount !== 'number' || !Number.isFinite(episodeCount) || episodeCount < 0
  ) {
    throw new ApiError(200, 'invalid_response', 'The server returned invalid home library counts.');
  }
  if (audioCount !== undefined && (typeof audioCount !== 'number' || !Number.isFinite(audioCount) || audioCount < 0)) {
    throw new ApiError(200, 'invalid_response', 'The server returned invalid home library counts.');
  }
  if (libraryId !== undefined && typeof libraryId !== 'string') {
    throw new ApiError(200, 'invalid_response', 'The server returned invalid home library counts.');
  }
  if (name !== undefined && typeof name !== 'string') {
    throw new ApiError(200, 'invalid_response', 'The server returned invalid home library counts.');
  }
  return {
    ...(libraryId !== undefined ? { LibraryId: libraryId } : {}),
    ...(name !== undefined ? { Name: name } : {}),
    MovieCount: movieCount,
    SeriesCount: seriesCount,
    EpisodeCount: episodeCount,
    ...(audioCount !== undefined ? { AudioCount: audioCount } : {}),
  };
}

export function parseNativeHomeResponse(value: unknown): NativeHomeResponse {
  if (!isPlainObject(value)) {
    throw new ApiError(200, 'invalid_response', 'The server returned an invalid native home response.');
  }
  if (!('Resume' in value) && !('NextUp' in value) && !('Latest' in value)) {
    throw new ApiError(200, 'invalid_response', 'The server returned an incomplete native home response.');
  }
  const revision = value.Revision;
  if (revision !== undefined && typeof revision !== 'string') {
    throw new ApiError(200, 'invalid_response', 'The server returned an invalid native home revision.');
  }
  return {
    Resume: parseNativeCatalogItemList(value.Resume, 'Resume'),
    NextUp: parseNativeCatalogItemList(value.NextUp, 'NextUp'),
    Latest: parseNativeCatalogItemList(value.Latest, 'Latest'),
    ...(value.Counts !== undefined && value.Counts !== null ? { Counts: parseNativeHomeLibraryCount(value.Counts) } : {}),
    ...(revision !== undefined ? { Revision: revision } : {}),
  };
}

export function parseNativeCatalogSearchResponse(
  value: unknown,
  fallbackQuery = '',
): NativeCatalogSearchResponse {
  if (!isPlainObject(value)) {
    throw new ApiError(200, 'invalid_response', 'The server returned an invalid native catalog search response.');
  }
  const totalCount = value.TotalCount;
  const query = value.Query;
  const limit = value.Limit;
  const offset = value.Offset;
  if (
    !('Items' in value) ||
    typeof totalCount !== 'number' || !Number.isFinite(totalCount) || totalCount < 0
  ) {
    throw new ApiError(200, 'invalid_response', 'The server returned an invalid native catalog search response.');
  }
  if (query !== undefined && typeof query !== 'string') {
    throw new ApiError(200, 'invalid_response', 'The server returned an invalid native catalog search response.');
  }
  if (limit !== undefined && (typeof limit !== 'number' || !Number.isFinite(limit) || limit < 0)) {
    throw new ApiError(200, 'invalid_response', 'The server returned an invalid native catalog search response.');
  }
  if (offset !== undefined && (typeof offset !== 'number' || !Number.isFinite(offset) || offset < 0)) {
    throw new ApiError(200, 'invalid_response', 'The server returned an invalid native catalog search response.');
  }
  return {
    Query: query !== undefined ? query : fallbackQuery,
    Items: parseNativeCatalogItemList(value.Items, 'Items'),
    TotalCount: totalCount,
    ...(limit !== undefined ? { Limit: limit } : {}),
    ...(offset !== undefined ? { Offset: offset } : {}),
  };
}

export class ApiError extends Error {
  readonly status: number;
  readonly code: string;
  constructor(status: number, code: string, message: string) {
    super(message); this.name = 'ApiError'; this.status = status; this.code = code;
  }
}

function savedSession(): AuthSession | null {
  try {
    const value: unknown = JSON.parse(localStorage.getItem(SESSION_KEY) || 'null');
    if (value && typeof value === 'object') {
      const session = value as AuthSession;
      if (typeof session.AccessToken === 'string' && session.serverUrl === window.location.origin && session.User?.Id && session.User?.Name) return session;
    }
  } catch { /* An inaccessible or expired browser store requires a fresh login. */ }
  return null;
}

function newDeviceId(): string {
  const id = globalThis.crypto?.randomUUID?.() ?? `web-${Date.now()}-${Math.random().toString(36).slice(2)}`;
  try { const stored = localStorage.getItem(DEVICE_KEY); if (stored) return stored; localStorage.setItem(DEVICE_KEY, id); } catch { /* Keep an in-memory device ID. */ }
  return id;
}

export function browserDeviceProfile(
  options: PlaybackOptions = {},
  hls: HLSFeatures = {},
  subtitles: Partial<SubtitleCapabilities> = detectSubtitleCapabilities(),
): object {
  const preset = ({ '1080p': [1920, 1080, 20_000_000], '720p': [1280, 720, 8_000_000], '480p': [854, 480, 3_000_000] } as const)[options.quality as '1080p' | '720p' | '480p'];
  const video = typeof document !== 'undefined' ? document.createElement('video') : undefined;
  const direct = [{ Type: 'Video', Container: 'mp4,m4v,mov', VideoCodec: 'h264', AudioCodec: 'aac,mp3' }];
  if (video?.canPlayType('video/webm; codecs="vp9, opus"')) direct.push({ Type: 'Video', Container: 'webm', VideoCodec: 'vp8,vp9', AudioCodec: 'opus,vorbis' });
  const features = [];
  if (hls.externalText === 'native') {
    features.push(NATIVE_HLS_EXTERNAL_TEXT_FEATURE);
    if (hls.startupRecovery) features.push(NATIVE_HLS_STARTUP_RECOVERY_FEATURE);
  } else if (hls.externalText === 'mse') {
    features.push(MSE_HLS_EXTERNAL_TEXT_FEATURE);
  }
  const clientAss = Boolean(subtitles.ass) && isBundledAssRendererAvailable();
  if (clientAss) {
    features.push(CLIENT_ASS_FEATURE);
  }
  const clientPgs = Boolean(subtitles.pgs);
  if (clientPgs) {
    features.push(CLIENT_PGS_FEATURE);
  }
  const subtitleProfiles = [
    { Format: 'vtt', Method: 'Hls', Container: 'ts', Protocol: 'hls' },
    { Format: 'vtt', Method: 'External' },
    ...(clientAss ? [{ Format: 'ass,ssa', Method: 'External' }] : []),
    ...(clientPgs ? [{ Format: 'hdmv_pgs_subtitle', Method: 'External' }] : []),
    { Format: 'hdmv_pgs_subtitle,dvd_subtitle,ass,ssa', Method: 'Encode', Container: 'ts', Protocol: 'hls' },
  ];
  const fmp4AudioCodecs = typeof MediaSource !== 'undefined' && typeof MediaSource.isTypeSupported === 'function'
    && MediaSource.isTypeSupported('audio/mp4; codecs="opus"')
    ? 'aac,opus'
    : 'aac';
  const tsProfile = {
    Type: 'Video', Container: 'ts', Protocol: 'hls', VideoCodec: 'h264', AudioCodec: 'aac', Context: 'Streaming',
    MaxAudioChannels: '2', MinSegments: 1, SegmentLength: 6, BreakOnNonKeyFrames: false, MaxWidth: preset?.[0], MaxHeight: preset?.[1], ManifestSubtitles: 'vtt',
  };
  const fmp4Profile = {
    Type: 'Video', Container: 'fmp4', Protocol: 'hls', VideoCodec: 'h264', AudioCodec: fmp4AudioCodecs, Context: 'Streaming',
    MaxAudioChannels: '2', MinSegments: 1, SegmentLength: 6, BreakOnNonKeyFrames: false, MaxWidth: preset?.[0], MaxHeight: preset?.[1],
  };
  const supportsMse = hls.externalText === 'mse' || hls.mse === true;
  const transcodingProfiles = hls.fmp4
    ? [fmp4Profile, tsProfile]
    : supportsMse
      ? [tsProfile, fmp4Profile]
      : [tsProfile];
  return {
    Name: CLIENT, SupportedMediaTypes: 'Video', MaxStreamingBitrate: preset?.[2] ?? 120_000_000,
    ...(features.length > 0 && { DeclaredFeatures: features }),
    DirectPlayProfiles: direct,
    TranscodingProfiles: transcodingProfiles,
    CodecProfiles: [{ Type: 'Video', Codec: 'h264', Conditions: [
      { Condition: 'LessThanEqual', Property: 'VideoBitDepth', Value: '8', IsRequired: false },
      { Condition: 'Equals', Property: 'VideoRangeType', Value: 'SDR', IsRequired: false },
    ] }],
    SubtitleProfiles: subtitleProfiles,
  };
}

export class GobyApi {
  private session = savedSession();
  readonly deviceId = newDeviceId();
  private preferenceWrites: Promise<void> = Promise.resolve();
  private retiringPlayback = new Map<string, { owner: AuthSession; done: Promise<void> }>();
  private cachedCapabilities: Promise<NativePlaybackCapabilities> | null = null;

  constructor() {
    this.updateScope();
    configurePreferencePersistence({
      read: async scope => (await this.displayPreferences(scope)).CustomPrefs,
      write: (scope, values) => this.saveDisplayPreferences(scope, values),
      readConfiguration: () => this.getPreferences(),
      writeConfiguration: patch => this.savePreferences(patch),
    });
  }

  getSession(): AuthSession | null { return this.session; }
  setSession(session: AuthSession | null): void {
    const prev = this.session;
    const changed =
      !session ||
      prev?.AccessToken !== session.AccessToken ||
      prev?.User?.Id !== session.User?.Id ||
      prev?.serverUrl !== session.serverUrl;
    this.session = session;
    if (changed) {
      this.cachedCapabilities = null;
    }
    this.persistSession();
  }
  matchesSession(owner: AuthSession): boolean {
    return this.session?.AccessToken === owner.AccessToken && this.session?.User.Id === owner.User.Id
      && this.session?.serverUrl === owner.serverUrl && this.session?.SessionInfo?.Id === owner.SessionInfo?.Id;
  }
  registerRemoteCapabilities(signal?: AbortSignal): Promise<void> {
    return this.request('/emby/Sessions/Capabilities/Full', { method: 'POST', signal, body: {
      PlayableMediaTypes: ['Video'], SupportedCommands: remoteCommands,
      SupportsMediaControl: true, SupportsSync: false,
    } });
  }
  remoteSocketUrl(owner: AuthSession): string {
    if (!this.matchesSession(owner)) throw new ApiError(401, 'session_changed', 'The active account changed before remote control connected.');
    const url = this.url('/embywebsocket');
    url.protocol = url.protocol === 'https:' ? 'wss:' : 'ws:';
    url.searchParams.set('api_key', owner.AccessToken);
    url.searchParams.set('deviceId', this.deviceId);
    return url.href;
  }
  private updateScope(): void { setPreferenceScope(this.session ? `${this.session.ServerId || this.session.serverUrl}.${this.session.User.Id}` : 'anonymous'); }
  private persistSession(): void {
    try { if (this.session) localStorage.setItem(SESSION_KEY, JSON.stringify(this.session)); else localStorage.removeItem(SESSION_KEY); } catch { /* Authentication remains usable in memory. */ }
    this.updateScope();
    if (typeof window !== 'undefined') window.dispatchEvent(new Event('goby:session'));
  }
  private userId(): string { if (!this.session) throw new ApiError(401, 'unauthorized', 'Sign in to continue.'); return this.session.User.Id; }
  private authorization(token = this.session?.AccessToken): string {
    const fields = { Client: CLIENT, Device: 'Web Browser', DeviceId: this.deviceId, Version: '1.0.0', ...(token ? { Token: token } : {}) };
    return `Emby ${Object.entries(fields).map(([key, value]) => `${key}="${value.replace(/["\\\r\n]/g, '')}"`).join(', ')}`;
  }
  private url(path: string, query: Query = {}): URL {
    const url = new URL(path, window.location.origin);
    for (const [key, value] of Object.entries(query)) if (value !== undefined && value !== '') url.searchParams.set(key, String(value));
    return url;
  }
  private async request<T>(path: string, options: { method?: string; body?: unknown; query?: Query; anonymous?: boolean; keepalive?: boolean; signal?: AbortSignal; redirect?: RequestRedirect; expectedStatus?: number } = {}): Promise<T> {
    const requestToken = this.session?.AccessToken;
    let response: Response;
    try {
      response = await fetch(this.url(path, options.query), {
        method: options.method || 'GET', credentials: 'omit', cache: 'no-store', keepalive: options.keepalive, signal: options.signal, redirect: options.redirect,
        headers: { 'X-Emby-Authorization': this.authorization(options.anonymous ? '' : undefined), Accept: 'application/json', ...(options.body === undefined ? {} : { 'Content-Type': 'application/json' }) },
        body: options.body === undefined ? undefined : JSON.stringify(options.body),
      });
    } catch (error) {
      if (error instanceof Error && error.name === 'AbortError') throw error;
      throw new ApiError(0, 'network_error', 'The server could not be reached. Check its address and network connection.');
    }
    const text = await response.text();
    options.signal?.throwIfAborted();
    if (!options.anonymous && requestToken !== this.session?.AccessToken) throw new ApiError(401, 'session_changed', 'The active account changed before this request completed.');
    let value: unknown;
    try { value = text ? JSON.parse(text) : undefined; } catch { value = undefined; }
    if (!response.ok) {
      const failure = value as { ResponseStatus?: { ErrorCode?: string; Message?: string }; Error?: { Code?: string; Message?: string } } | undefined;
      const code = failure?.ResponseStatus?.ErrorCode || failure?.Error?.Code || `http_${response.status}`;
      const message = failure?.ResponseStatus?.Message || failure?.Error?.Message || (text && !text.includes('<') ? text.slice(0, 500) : response.statusText) || 'The server rejected the request.';
      if (response.status === 401 && !options.anonymous && this.session?.AccessToken === requestToken) { this.setSession(null); }
      throw new ApiError(response.status, code, message);
    }
    if (options.expectedStatus !== undefined && response.status !== options.expectedStatus || text && value === undefined) {
      throw new ApiError(response.status, 'invalid_response', 'The server returned an unexpected response.');
    }
    return value as T;
  }

  async authenticate(username: string, password: string): Promise<AuthSession> {
    const result = await this.request<Omit<AuthSession, 'serverUrl'>>('/emby/Users/AuthenticateByName', { method: 'POST', anonymous: true, body: { Username: username, Pw: password } });
    if (!result?.AccessToken || !result.User?.Id) throw new ApiError(200, 'invalid_response', 'The server returned an incomplete authentication response.');
    const nextSession: AuthSession = { ...result, serverUrl: window.location.origin };
    this.setSession(nextSession);
    if (result.User.Configuration) applyUserConfiguration(result.User.Configuration);
    return nextSession;
  }
  async logout(): Promise<void> {
    try { if (this.session) await this.request('/emby/Sessions/Logout', { method: 'POST' }); }
    finally { this.setSession(null); }
  }
  systemInfo(): Promise<SystemInfo> { return this.request('/emby/System/Info/Public', { anonymous: true }); }
  endpoint(): Promise<{ IsLocal?: boolean; IsInNetwork?: boolean }> { return this.request('/emby/System/Endpoint'); }
  async currentUser(): Promise<User> {
    const owner = this.session?.AccessToken;
    const user = await this.request<User>(`/emby/Users/${encodeURIComponent(this.userId())}`);
    if (!owner || !this.session || this.session.AccessToken !== owner) throw new ApiError(401, 'session_changed', 'The active account changed before its profile was loaded.');
    this.setSession({ ...this.session, User: user });
    return user;
  }
  publicUsers(): Promise<User[]> { return this.request('/emby/Users/Public', { anonymous: true }); }
  views(signal?: AbortSignal): Promise<ItemsResponse> { return this.request(`/emby/Users/${encodeURIComponent(this.userId())}/Views`, { signal }); }
  items(query: ItemQuery = {}, signal?: AbortSignal): Promise<ItemsResponse> { return this.request(`/emby/Users/${encodeURIComponent(this.userId())}/Items`, { query: { Recursive: true, IncludeItemTypes: 'Movie,Series', Fields: FIELDS, ...query }, signal }); }
  latest(query: ItemQuery = {}): Promise<MediaItem[]> {
    const types = query.IncludeItemTypes?.split(',');
    const groupsSeries = types?.some(type => type.trim().toLowerCase() === 'series');
    const adjusted = groupsSeries ? { ...query, IncludeItemTypes: [...new Set(types!.map(type => type.trim().toLowerCase() === 'series' ? 'Episode' : type.trim()))].join(','), GroupItems: true } : query;
    return this.request(`/emby/Users/${encodeURIComponent(this.userId())}/Items/Latest`, { query: { Fields: FIELDS, Limit: 18, ...adjusted } });
  }
  resume(limit = 24): Promise<ItemsResponse> { return this.request(`/emby/Users/${encodeURIComponent(this.userId())}/Items/Resume`, { query: { Fields: FIELDS, IncludeItemTypes: 'Movie,Episode', Limit: limit } }); }
  favorites(query: ItemQuery = {}, signal?: AbortSignal): Promise<ItemsResponse> { return this.items({ ...query, IsFavorite: true }, signal); }
  search(term: string, query: ItemQuery = {}): Promise<ItemsResponse> { return this.items({ ...query, SearchTerm: term }); }
  searchHints(term: string, startIndex = 0, limit = 48, signal?: AbortSignal): Promise<SearchHintsResponse> {
    return this.request('/emby/Search/Hints', { signal, query: { UserId: this.userId(), SearchTerm: term, StartIndex: startIndex, Limit: limit, IncludeItemTypes: 'Movie,Series,Person,Genre', IncludeMedia: true, IncludePeople: true, IncludeGenres: true, IncludeStudios: false, IncludeArtists: false } });
  }
  themeMedia(id: string, signal?: AbortSignal): Promise<ThemeMediaResponse> {
    return this.request(`/emby/Items/${encodeURIComponent(id)}/ThemeMedia`, { signal, query: { UserId: this.userId(), InheritFromParent: true, EnableThemeSongs: false, EnableThemeVideos: true, Fields: 'MediaSources,MediaStreams' } });
  }
  backgroundPreview(id: string, signal?: AbortSignal): Promise<BackgroundPreviewResponse> {
    return this.request(`/emby/Items/${encodeURIComponent(id)}/BackgroundPreview`, { query: { UserId: this.userId() }, signal });
  }
  localTrailers(id: string, signal?: AbortSignal): Promise<MediaItem[]> {
    return this.request(`/emby/Users/${encodeURIComponent(this.userId())}/Items/${encodeURIComponent(id)}/LocalTrailers`, { signal, query: { Fields: 'MediaSources,MediaStreams' } });
  }
  item(id: string, signal?: AbortSignal): Promise<MediaItem> { return this.request(`/emby/Users/${encodeURIComponent(this.userId())}/Items/${encodeURIComponent(id)}`, { signal, query: { Fields: FIELDS } }); }
  seasons(seriesId: string, signal?: AbortSignal): Promise<ItemsResponse> { return this.request(`/emby/Shows/${encodeURIComponent(seriesId)}/Seasons`, { signal, query: { UserId: this.userId(), Fields: FIELDS, Limit: 1000 } }); }
  episodes(seriesId: string, seasonId?: string, signal?: AbortSignal): Promise<ItemsResponse> { return this.request(`/emby/Shows/${encodeURIComponent(seriesId)}/Episodes`, { signal, query: { UserId: this.userId(), SeasonId: seasonId, Fields: FIELDS, Limit: 1000, SortBy: 'ParentIndexNumber,IndexNumber' } }); }
  nextUp(seriesId?: string, signal?: AbortSignal): Promise<ItemsResponse> { return this.request('/emby/Shows/NextUp', { signal, query: { UserId: this.userId(), SeriesId: seriesId, Fields: FIELDS, Limit: 24 } }); }
  similar(id: string, limit = 12, signal?: AbortSignal): Promise<ItemsResponse> { return this.request(`/emby/Items/${encodeURIComponent(id)}/Similar`, { signal, query: { UserId: this.userId(), Fields: FIELDS, Limit: limit } }); }
  genres(parentId?: string, includeItemTypes = 'Movie,Series', signal?: AbortSignal): Promise<ItemsResponse> { return this.request('/emby/Genres', { signal, query: { UserId: this.userId(), ParentId: parentId, IncludeItemTypes: includeItemTypes, Limit: 1000 } }); }
  people(query: ItemQuery = {}): Promise<ItemsResponse> { return this.request('/emby/Persons', { query: { UserId: this.userId(), ...query } }); }
  counts(): Promise<{ MovieCount: number; EpisodeCount: number; SeriesCount: number }> { return this.request('/emby/Items/Counts', { query: { UserId: this.userId() } }); }
  setFavorite(id: string, value: boolean): Promise<UserData> { return this.request(`/emby/Users/${encodeURIComponent(this.userId())}/FavoriteItems/${encodeURIComponent(id)}`, { method: value ? 'POST' : 'DELETE' }); }
  setPlayed(id: string, value: boolean): Promise<UserData> { return this.request(`/emby/Users/${encodeURIComponent(this.userId())}/PlayedItems/${encodeURIComponent(id)}`, { method: value ? 'POST' : 'DELETE' }); }
  getPreferences(): Promise<UserConfiguration> { return this.request(`/emby/Users/${encodeURIComponent(this.userId())}/Configuration`); }
  async savePreferences(patch: Partial<UserConfiguration>): Promise<void> {
    await this.request(`/emby/Users/${encodeURIComponent(this.userId())}/Configuration/Partial`, { method: 'POST', body: patch });
  }
  displayPreferences(id = 'goby-player'): Promise<DisplayPreferences> { return this.request(`/emby/DisplayPreferences/${encodeURIComponent(id)}`, { query: { UserId: this.userId(), Client: CLIENT } }); }
  saveDisplayPreferences(id: string, values: Record<string, string>): Promise<void> {
    const owner = this.session?.AccessToken;
    const task = this.preferenceWrites.catch(() => undefined).then(async () => {
      if (!owner || this.session?.AccessToken !== owner) throw new ApiError(401, 'session_changed', 'The active account changed before its preferences could be saved.');
      const current = await this.displayPreferences(id);
      if (this.session?.AccessToken !== owner) throw new ApiError(401, 'session_changed', 'The active account changed before its preferences could be saved.');
      await this.request(`/emby/DisplayPreferences/${encodeURIComponent(id)}`, { method: 'POST', query: { UserId: this.userId(), Client: CLIENT }, body: { CustomPrefs: { ...current.CustomPrefs, ...values }, ...(current.Revision === undefined ? {} : { Revision: String(current.Revision) }) } });
    });
    this.preferenceWrites = task; return task;
  }

  mediaUrl(path: string): string {
    if (!path) return '';
    path = path.replace(/^\/(Videos|Audio|Items|Users)\//i, '/emby/$1/');
    const absolute = this.url(path);
    if (absolute.origin !== window.location.origin) throw new ApiError(0, 'untrusted_media_url', 'The server returned media on an unexpected origin.');
    absolute.pathname = absolute.pathname.replace(/^\/(Videos|Audio|Items|Users)\//i, '/emby/$1/');
    if (this.session && !absolute.searchParams.has('api_key')) absolute.searchParams.set('api_key', this.session.AccessToken);
    return absolute.href;
  }
  getNativeCapabilities(signal?: AbortSignal): Promise<NativePlaybackCapabilities> {
    if (signal?.aborted) {
      return Promise.reject(
        signal.reason instanceof Error
          ? signal.reason
          : new DOMException('The operation was aborted.', 'AbortError'),
      );
    }
    if (!this.cachedCapabilities) {
      const ownerToken = this.session?.AccessToken;
      let pending: Promise<NativePlaybackCapabilities> | null = null;
      pending = (async (): Promise<NativePlaybackCapabilities> => {
        try {
          const value = await this.request<unknown>('/api/v1/playback/capabilities');
          return parseNativePlaybackCapabilities(value);
        } catch (error) {
          if (this.cachedCapabilities === pending) {
            this.cachedCapabilities = null;
          }
          if (
            error instanceof ApiError &&
            (error.status === 404 || error.status === 405 || error.status === 501 || error.code === 'invalid_response')
          ) {
            const empty: NativePlaybackCapabilities = {};
            if (this.session?.AccessToken === ownerToken) {
              this.cachedCapabilities = Promise.resolve(empty);
            }
            return empty;
          }
          throw error;
        }
      })();
      pending.catch(() => undefined);
      this.cachedCapabilities = pending;
    }
    const cached = this.cachedCapabilities;
    if (!signal) return cached;
    return new Promise<NativePlaybackCapabilities>((resolve, reject) => {
      const onAbort = () => reject(
        signal.reason instanceof Error
          ? signal.reason
          : new DOMException('The operation was aborted.', 'AbortError'),
      );
      signal.addEventListener('abort', onAbort, { once: true });
      cached.then(
        value => {
          signal.removeEventListener('abort', onAbort);
          resolve(value);
        },
        error => {
          signal.removeEventListener('abort', onAbort);
          reject(error);
        },
      );
    });
  }
  async issueMediaTicket(itemId: string, pathPrefix: string, ttlSeconds?: number, signal?: AbortSignal): Promise<SignedMediaTicket> {
    const body: { ItemId: string; PathPrefix: string; TtlSeconds?: number } = {
      ItemId: itemId,
      PathPrefix: pathPrefix,
      ...(ttlSeconds === undefined ? {} : { TtlSeconds: ttlSeconds }),
    };
    const value = await this.request<unknown>('/api/v1/playback/tickets', { method: 'POST', body, signal });
    return parseSignedMediaTicket(value);
  }
  async createNativePlaybackSession(
    req: NativePlaybackSessionRequest,
    signal?: AbortSignal,
  ): Promise<NativePlaybackSessionResponse> {
    if (!req?.ItemId || !req.ItemId.trim()) {
      throw new ApiError(400, 'invalid_item_id', 'ItemId is required to create a native playback session.');
    }
    const value = await this.request<unknown>('/api/v1/playback/session', {
      method: 'POST',
      body: req,
      signal,
    });
    return parseNativePlaybackSessionResponse(value, window.location.origin);
  }
  async tryCreateNativePlaybackSession(
    req: NativePlaybackSessionRequest,
    signal?: AbortSignal,
  ): Promise<NativePlaybackSessionResponse | null> {
    signal?.throwIfAborted();
    let caps: NativePlaybackCapabilities;
    try {
      caps = await this.getNativeCapabilities(signal);
    } catch (error) {
      if (signal?.aborted || (error instanceof Error && error.name === 'AbortError')) throw error;
      if (error instanceof ApiError && error.status === 401) throw error;
      return null;
    }
    signal?.throwIfAborted();
    if (!caps.SingleRTTPlaybackSession) {
      return null;
    }
    try {
      return await this.createNativePlaybackSession(req, signal);
    } catch (error) {
      if (signal?.aborted || (error instanceof Error && error.name === 'AbortError')) throw error;
      if (error instanceof ApiError && (error.status === 404 || error.status === 405 || error.status === 501)) {
        return null;
      }
      throw error;
    }
  }
  async getNativeHome(opts: NativeHomeOptions = {}, signal?: AbortSignal): Promise<NativeHomeResponse> {
    const query: Query = {};
    if (opts.resumeLimit !== undefined) query.resumeLimit = opts.resumeLimit;
    if (opts.nextUpLimit !== undefined) query.nextUpLimit = opts.nextUpLimit;
    if (opts.latestLimit !== undefined) query.latestLimit = opts.latestLimit;
    if (opts.parentId !== undefined && opts.parentId !== '') query.parentId = opts.parentId;
    const value = await this.request<unknown>('/api/v1/home', { query, signal });
    return parseNativeHomeResponse(value);
  }
  async searchNativeCatalog(
    query: string,
    opts: NativeCatalogSearchOptions = {},
    signal?: AbortSignal,
  ): Promise<NativeCatalogSearchResponse> {
    const normalizedTypes = opts.types?.map((type) => type.trim()).filter(Boolean);
    const params: Query = {
      q: query,
      ...(normalizedTypes && normalizedTypes.length > 0 ? { types: normalizedTypes.join(',') } : {}),
      ...(opts.parentId ? { parentId: opts.parentId } : {}),
      ...(opts.limit !== undefined ? { limit: opts.limit } : {}),
      ...(opts.offset !== undefined ? { offset: opts.offset } : {}),
    };
    const value = await this.request<unknown>('/api/v1/catalog/search', { query: params, signal });
    return parseNativeCatalogSearchResponse(value, query);
  }
  appendMediaTicket(url: string, ticket: string | SignedMediaTicket): string {
    if (!url) return '';
    const token = typeof ticket === 'string' ? ticket.trim() : ticket?.Ticket?.trim() ?? '';
    if (!token) throw new ApiError(0, 'invalid_media_ticket', 'A signed media ticket is required.');
    const normalized = url.replace(/^\/(Videos|Audio|Items|Users)\//i, '/emby/$1/');
    const absolute = this.url(normalized);
    if (absolute.origin !== window.location.origin || absolute.username || absolute.password) {
      throw new ApiError(0, 'untrusted_media_url', 'The server returned media on an unexpected origin.');
    }
    absolute.pathname = absolute.pathname.replace(/^\/(Videos|Audio|Items|Users)\//i, '/emby/$1/');
    for (const key of [...absolute.searchParams.keys()]) {
      const lower = key.toLowerCase();
      if (lower === 'api_key' || lower === 'x-emby-token' || lower === MEDIA_TICKET_QUERY_PARAM) {
        absolute.searchParams.delete(key);
      }
    }
    absolute.searchParams.set(MEDIA_TICKET_QUERY_PARAM, token);
    return absolute.href;
  }
  streamUrl(id: string, mediaSourceId?: string): string { return this.mediaUrl(`/emby/Videos/${encodeURIComponent(id)}/stream?${new URLSearchParams({ Static: 'true', DeviceId: this.deviceId, ...(mediaSourceId ? { MediaSourceId: mediaSourceId } : {}) })}`); }
  imageUrl(item: MediaItem, type: 'Primary' | 'Backdrop' | 'Thumb' = 'Primary', width = 800): string {
    let id = item.Id;
    let tag = type === 'Backdrop' ? item.BackdropImageTags?.[0] : item.ImageTags?.[type];
    let kind = type;
    if (!tag && type === 'Backdrop' && item.ParentBackdropItemId && item.ParentBackdropImageTags?.length) { id = item.ParentBackdropItemId; tag = item.ParentBackdropImageTags[0]; }
    if (!tag && type === 'Primary' && item.SeriesId && item.SeriesPrimaryImageTag) { id = item.SeriesId; tag = item.SeriesPrimaryImageTag; }
    if (!tag && type === 'Backdrop' && item.ImageTags?.Thumb) { kind = 'Thumb'; tag = item.ImageTags.Thumb; }
    if (!tag && item.ImageTags?.Primary) { kind = 'Primary'; tag = item.ImageTags.Primary; }
    if (!tag) return '';
    const query = new URLSearchParams({ tag, MaxWidth: String(Math.max(64, Math.min(3840, width))), quality: '90' });
    return this.mediaUrl(`/emby/Items/${encodeURIComponent(id)}/Images/${kind}${kind === 'Backdrop' ? '/0' : ''}?${query}`);
  }
  userImageUrl(user: User, width = 96): string { return user.PrimaryImageTag ? this.mediaUrl(`/emby/Users/${encodeURIComponent(user.Id)}/Images/Primary?tag=${encodeURIComponent(user.PrimaryImageTag)}&MaxWidth=${width}`) : ''; }
  thumbnailSet(id: string, mediaSourceId?: string, width: 240 | 320 | 400 = 400, signal?: AbortSignal): Promise<{ AspectRatio: number; Thumbnails: { ImageTag: string; PositionTicks: number }[] }> {
    return this.request(`/emby/Items/${encodeURIComponent(id)}/ThumbnailSet`, { query: { Width: width, MediaSourceId: mediaSourceId }, signal });
  }
  itemThumbnailUrl(id: string, thumbnail: { ImageTag: string; PositionTicks: number }, width = 400): string {
    return this.mediaUrl(`/emby/Items/${encodeURIComponent(id)}/Images/Thumbnail?${new URLSearchParams({ PositionTicks: String(thumbnail.PositionTicks), tag: thumbnail.ImageTag, MaxWidth: String(width), quality: '90' })}`);
  }
  async subtitleText(stream: MediaStream, signal: AbortSignal): Promise<string> {
    if (!stream.DeliveryUrl || !stream.IsTextSubtitleStream && !['srt', 'subrip', 'ass', 'ssa', 'webvtt', 'vtt', 'mov_text', 'ttml'].includes(stream.Codec?.toLowerCase() || '')) throw new ApiError(422, 'text_subtitle_unavailable', 'This track does not expose text subtitles.');
    const url = new URL(this.mediaUrl(stream.DeliveryUrl));
    url.pathname = url.pathname.replace(/\/Stream\.[^/]+$/i, '/Stream.vtt');
    const text = await loadSubtitleText(url.href, signal, !stream.IsExternal);
    signal.throwIfAborted();
    if (text === undefined) throw new ApiError(0, 'subtitle_unavailable', 'The subtitle track could not be loaded.');
    return text;
  }
  subtitleTimelinesUrl(id: string): string {
    return this.mediaUrl(`/emby/Items/${encodeURIComponent(id)}/SubtitleTimelines?${new URLSearchParams({ UserId: this.userId() })}`);
  }
  subtitleTimelineUrl(id: string, streamIndex: number, path: string): string {
    const url = new URL(this.mediaUrl(path));
    const expected = new URL(this.subtitleTimelinesUrl(id));
    if (url.pathname !== `${expected.pathname}/${streamIndex}` || url.hash || !url.searchParams.get('tag')) throw new ApiError(200, 'invalid_subtitle_timeline_url', 'The server returned an invalid subtitle timeline URL.');
    return url.href;
  }

  playbackInfo(id: string, options: PlaybackOptions = {}, hls?: HLSFeatures, signal?: AbortSignal): Promise<PlaybackInfo> {
    const bitrate = ({ '1080p': 20_000_000, '720p': 8_000_000, '480p': 3_000_000 } as const)[options.quality as '1080p' | '720p' | '480p'];
    return this.request(`/emby/Items/${encodeURIComponent(id)}/PlaybackInfo`, { method: 'POST', signal, body: {
      UserId: this.userId(), IsPlayback: true, StartTimeTicks: options.startTimeTicks ?? 0, MediaSourceId: options.mediaSourceId,
      AudioStreamIndex: options.audioStreamIndex, SubtitleStreamIndex: options.subtitleStreamIndex,
      CurrentPlaySessionId: options.currentPlaySessionId, MaxStreamingBitrate: options.external ? undefined : bitrate ?? 120_000_000,
      EnableDirectPlay: options.external || !bitrate, EnableDirectStream: options.external || !bitrate, EnableTranscoding: !options.external,
      AllowVideoStreamCopy: !bitrate, DeviceProfile: options.external ? undefined : browserDeviceProfile(options, hls),
    } });
  }
  async negotiatePlayback(id: string, options: PlaybackOptions = {}, hls?: HLSFeatures, signal?: AbortSignal): Promise<PlaybackSession> {
    signal?.throwIfAborted();
    const retiring = this.retiringPlayback.get(id);
    if (retiring && this.matchesSession(retiring.owner)) {
      await retiring.done;
      signal?.throwIfAborted();
    }
    let nativeCaps: NativePlaybackCapabilities = {};
    let effectiveHls = hls;
    if (!options.external) {
      nativeCaps = await this.getNativeCapabilities(signal).catch((): NativePlaybackCapabilities => ({}));
      signal?.throwIfAborted();
      if (nativeCaps.NativeFMP4Remux && (hls?.externalText === 'mse' || hls?.mse)) {
        effectiveHls = { ...hls, fmp4: true };
      }
      if (nativeCaps.SingleRTTPlaybackSession && !options.currentPlaySessionId && !hls?.startupRecovery) {
        const supportsNativeFMP4 =
          effectiveHls === undefined
            ? nativeCaps.NativeFMP4Remux !== false
            : Boolean(effectiveHls.fmp4 || effectiveHls.externalText === 'mse' || effectiveHls.mse);
        const nativeReq = buildNativePlaybackSessionRequest(id, {
          options,
          supportsNativeFMP4,
          ticketTtlSeconds: MEDIA_TICKET_TTL_SECONDS,
        });
        const nativeResp = await this.tryCreateNativePlaybackSession(nativeReq, signal);
        signal?.throwIfAborted();
        if (nativeResp) {
          return buildNativePlaybackStartupState(nativeResp, {
            requestedStartTimeTicks: options.startTimeTicks,
            requestedSubtitleStreamIndex: options.subtitleStreamIndex,
          }).session;
        }
      }
    }
    if (!options.external && (options.audioStreamIndex === undefined || options.subtitleStreamIndex === undefined)) {
      const item = await this.item(id, signal);
      const defaults = resolveItemPreferences(item);
      options = { ...defaults, ...Object.fromEntries(Object.entries(options).filter(([, value]) => value !== undefined)) };
    }
    signal?.throwIfAborted();
    const info = await this.playbackInfo(id, options, effectiveHls, signal);
    const source = options.mediaSourceId === undefined ? info.MediaSources?.[0] : info.MediaSources?.find(candidate => candidate.Id === options.mediaSourceId);
    if (info.ErrorCode || !source) throw new ApiError(422, info.ErrorCode || 'NoCompatibleStream', 'No compatible playback stream is available for this browser and account.');
    let url: string;
    let method: PlaybackSession['method'];
    if (source.SupportsDirectPlay) { method = 'DirectPlay'; url = source.DirectStreamUrl ? this.mediaUrl(source.DirectStreamUrl) : this.streamUrl(id, source.Id); }
    else if (source.SupportsDirectStream && source.DirectStreamUrl) { method = 'DirectStream'; url = this.mediaUrl(source.DirectStreamUrl); }
    else if (source.SupportsTranscoding && source.TranscodingUrl) { method = 'Transcode'; url = this.mediaUrl(source.TranscodingUrl); }
    else throw new ApiError(422, 'NoCompatibleStream', 'The server cannot provide a playable stream for this browser.');
    const ownedUrl = new URL(url);
    for (const [key, value] of [['PlaySessionId', info.PlaySessionId], ['DeviceId', this.deviceId]]) {
      const bindings = ownedUrl.searchParams.getAll(key);
      if (bindings.length !== 1 || bindings[0] !== value) ownedUrl.searchParams.set(key, value);
    }
    const audioTrackCount = source.MediaStreams?.filter(stream => stream.Type === 'Audio').length ?? 0;
    if (!options.external && nativeCaps.DemuxedMultiAudioHLS && method !== 'DirectPlay' && /\.m3u8(\?|$)/i.test(ownedUrl.pathname) && audioTrackCount >= 2) {
      ownedUrl.searchParams.set('GobyMultiAudio', 'true');
    }
    let mediaTicket: SignedMediaTicket | undefined;
    let mediaTicketPathPrefix: string | undefined;
    if (!options.external && nativeCaps.SignedMediaTickets) {
      const pathPrefix = `/emby/Videos/${encodeURIComponent(id)}/`;
      try {
        mediaTicket = await this.issueMediaTicket(id, pathPrefix, MEDIA_TICKET_TTL_SECONDS, signal);
        mediaTicketPathPrefix = pathPrefix;
      } catch (error) {
        if (signal?.aborted || (error instanceof Error && error.name === 'AbortError')) throw error;
        // Fall back to standard api_key URLs so playback never breaks if ticket issuance fails.
      }
      signal?.throwIfAborted();
    }
    const applyTicketIfScoped = (rawUrl: string): string => {
      if (!mediaTicket || !mediaTicketPathPrefix || !rawUrl) return rawUrl;
      try {
        const parsed = new URL(rawUrl, window.location.origin);
        if (parsed.origin === window.location.origin && parsed.pathname.startsWith(mediaTicketPathPrefix)) {
          return this.appendMediaTicket(rawUrl, mediaTicket);
        }
      } catch { /* Keep the original URL if it cannot be parsed. */ }
      return rawUrl;
    };
    const selectedSubtitle = options.subtitleStreamIndex ?? source.DefaultSubtitleStreamIndex;
    if (source.DefaultSubtitleStreamIndex === undefined && selectedSubtitle !== undefined) source.DefaultSubtitleStreamIndex = selectedSubtitle;
    const externalAssSubtitles: Record<number, string> = {};
    const externalPgsSubtitles: Record<number, string> = {};
    for (const stream of source.MediaStreams ?? []) {
      if (stream.Type !== 'Subtitle' || stream.DeliveryMethod !== 'External' || !stream.DeliveryUrl) continue;
      const codec = stream.Codec?.toLowerCase();
      if (codec === 'ass' || codec === 'ssa') {
        try {
          const resolvedUrl = new URL(this.mediaUrl(stream.DeliveryUrl));
          if (resolvedUrl.origin === window.location.origin && /\/Stream\.(?:ass|ssa)$/i.test(resolvedUrl.pathname)) {
            externalAssSubtitles[stream.Index] = applyTicketIfScoped(resolvedUrl.href);
          }
        } catch { /* Ignore invalid or cross-origin ASS delivery URLs. */ }
        continue;
      }
      if (codec !== 'hdmv_pgs_subtitle') continue;
      try {
        const resolvedUrl = new URL(this.mediaUrl(stream.DeliveryUrl));
        if (resolvedUrl.origin === window.location.origin && /\/Stream\.sup$/i.test(resolvedUrl.pathname)) {
          externalPgsSubtitles[stream.Index] = applyTicketIfScoped(resolvedUrl.href);
        }
      } catch { /* Ignore invalid or cross-origin PGS delivery URLs. */ }
    }
    const fontAttachments = collectFontAttachments(source.MediaStreams, {
      baseOrigin: window.location.origin,
      resolveMediaUrl: path => this.mediaUrl(path),
    }).map(attachment => mediaTicket ? { ...attachment, url: applyTicketIfScoped(attachment.url) } : attachment);
    const subtitle = source.MediaStreams?.find(
      stream =>
        stream.Type === 'Subtitle' &&
        stream.Index === selectedSubtitle &&
        stream.DeliveryMethod === 'External' &&
        stream.Codec?.toLowerCase() !== 'hdmv_pgs_subtitle' &&
        externalAssSubtitles[stream.Index] === undefined,
    );
    const rawSubtitleUrl = method !== 'Transcode' && subtitle?.DeliveryUrl ? this.mediaUrl(subtitle.DeliveryUrl) : undefined;
    return {
      info,
      source,
      url: applyTicketIfScoped(ownedUrl.href),
      method,
      startTimeTicks: options.startTimeTicks ?? 0,
      timelineOffsetSeconds: 0,
      subtitleUrl: rawSubtitleUrl ? applyTicketIfScoped(rawSubtitleUrl) : undefined,
      ...(Object.keys(externalAssSubtitles).length > 0 ? { externalAssSubtitles } : {}),
      ...(Object.keys(externalPgsSubtitles).length > 0 ? { externalPgsSubtitles } : {}),
      ...(fontAttachments.length > 0 ? { fontAttachments } : {}),
      ...(mediaTicket ? { mediaTicket, mediaTicketPathPrefix } : {}),
    };
  }
  hlsExternalTextUrl(playback: PlaybackSession, itemId: string, index: number, raw: unknown): string | undefined {
    if (typeof raw !== 'string' || !this.session) return;
    try {
      const subtitle = new URL(raw, window.location.origin);
      const video = new URL(playback.url);
      const path = `/Videos/${encodeURIComponent(itemId)}/${encodeURIComponent(playback.source.Id)}/Subtitles/${index}/0/Stream.vtt`;
      if (subtitle.origin !== window.location.origin || subtitle.username || subtitle.password || subtitle.hash ||
          subtitle.pathname !== path && subtitle.pathname !== '/emby' + path) return;
      const hlsId = video.searchParams.get('GobyHlsId');
      if (!hlsId) return;
      const bindings = { GobyHlsId: hlsId, PlaySessionId: playback.info.PlaySessionId, DeviceId: this.deviceId, api_key: this.session.AccessToken };
      if (subtitle.searchParams.size !== Object.keys(bindings).length || Object.entries(bindings).some(([key, value]) => {
        const values = subtitle.searchParams.getAll(key);
        return !value || values.length !== 1 || values[0] !== value;
      })) return;
      return this.mediaUrl(subtitle.href);
    } catch { return; }
  }
  nativeHLSStartupClaim(playback: PlaybackSession, itemId: string, owner: AuthSession): ((signal: AbortSignal) => Promise<boolean>) | undefined {
    const source = playback.source;
    const path = source.GobyNativeHLSStartupRecovery?.ClaimUrl;
    if (typeof path !== 'string' || !source.TranscodingUrl || playback.method !== 'Transcode' ||
        source.TranscodingSubProtocol !== 'hls' || source.TranscodingContainer !== 'ts') return;
    const master = new URL(source.TranscodingUrl, window.location.origin);
    const base = `/emby/Videos/${encodeURIComponent(itemId)}`;
    if (master.origin !== window.location.origin || master.username || master.password || master.hash ||
        master.pathname !== `${base}/master.m3u8` || master.href !== playback.url || master.searchParams.has('GobyHlsProducerId') ||
        master.searchParams.has('GobyHlsWindowGraphId')) return;
    const hlsId = master.searchParams.get('GobyHlsId') ?? '';
    const attempt = master.searchParams.get('GobyHlsStartupAttempt') ?? '';
    const id = /^[a-f0-9]{32}$/;
    if (!id.test(hlsId) || !id.test(attempt) || path !== `${base}/hls2/${hlsId}/startup-recovery/${attempt}`) return;
    const bindings = { GobyHlsId: hlsId, GobyHlsStartupAttempt: attempt, MediaSourceId: source.Id,
      PlaySessionId: playback.info.PlaySessionId, StartTimeTicks: String(playback.startTimeTicks),
      DeviceId: this.deviceId, api_key: owner.AccessToken };
    if (Object.entries(bindings).some(([key, value]) => {
      const values = master.searchParams.getAll(key);
      return !value || values.length !== 1 || values[0] !== value;
    })) return;
    return async signal => {
      if (!this.matchesSession(owner) || signal.aborted) return false;
      const result = await this.request<{ RetryAfterMs?: unknown } | null>(path, { method: 'POST', signal, redirect: 'error', expectedStatus: 200 });
      return this.matchesSession(owner) && result?.RetryAfterMs === NATIVE_HLS_STARTUP_RETRY_MS;
    };
  }
  // A new player instance can reuse the same prepared play ID. Share pending
  // Stop work across instances before negotiating the same item on this account.
  trackPlaybackRetirement(id: string, owner: AuthSession, done: Promise<void>): void {
    const prior = this.retiringPlayback.get(id);
    const pending = { owner, done: prior && this.matchesSession(prior.owner) ? Promise.all([prior.done, done]).then(() => undefined) : done };
    this.retiringPlayback.set(id, pending);
    const release = () => { if (this.retiringPlayback.get(id) === pending) this.retiringPlayback.delete(id); };
    void pending.done.then(release, release);
  }
  reportPlayback(event: 'Started' | 'Progress' | 'Stopped', payload: PlaybackEvent): Promise<void> {
    return this.request(`/emby/Sessions/Playing${event === 'Started' ? '' : `/${event}`}`, { method: 'POST', body: payload, keepalive: event === 'Stopped' });
  }
  stopActiveEncoding(playSessionId: string): Promise<void> { return this.request('/emby/Videos/ActiveEncodings', { method: 'DELETE', query: { PlaySessionId: playSessionId, DeviceId: this.deviceId }, keepalive: true }); }
}

export const api = new GobyApi();
export const imageUrl = (item: MediaItem, type: 'Primary' | 'Backdrop' | 'Thumb' = 'Primary', width?: number): string => api.imageUrl(item, type, width);
