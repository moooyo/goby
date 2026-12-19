// URL hash query-string serialization and parsing for LibraryPage and SearchPage.

import { parsePositiveId } from '@goby/shared/hashRouter';
import type { ItemKind, SortField, VideoRange } from './api.ts';

export type LibraryStatusFilter = '' | 'unwatched' | 'watched';
export type LibraryResolutionFilter = '' | '2160' | '1080' | '720';
export type LibraryVideoRangeFilter = '' | VideoRange;
export type LibraryCodecFilter = '' | 'hevc' | 'h264' | 'av1';
export type LibraryDecadeFilter = '' | '2020s' | '2010s' | '2000s' | '1990s' | 'classic';

export interface LibraryQueryState {
  kind: ItemKind | '';
  sortBy: SortField;
  desc: boolean;
  status: LibraryStatusFilter;
  favoriteOnly: boolean;
  minHeight: LibraryResolutionFilter;
  videoRange: LibraryVideoRangeFilter;
  codec: LibraryCodecFilter;
  decade: LibraryDecadeFilter;
  genre: string;
  tag: string;
  page: number; // 1-indexed
}

export const DEFAULT_LIBRARY_QUERY: LibraryQueryState = {
  kind: '',
  sortBy: 'added_at',
  desc: true,
  status: '',
  favoriteOnly: false,
  minHeight: '',
  videoRange: '',
  codec: '',
  decade: '',
  genre: '',
  tag: '',
  page: 1,
};

function defaultSortDesc(sortBy: SortField): boolean {
  return sortBy !== 'sort_title';
}

const VALID_LIBRARY_KINDS = new Set<string>(['movie', 'series', 'episode', 'album', 'track']);
const VALID_SORT_FIELDS = new Set<string>([
  'sort_title',
  'added_at',
  'premiere_date',
  'community_rating',
]);
const VALID_STATUS = new Set<string>(['unwatched', 'watched']);
const VALID_RES = new Set<string>(['2160', '1080', '720']);
const VALID_VIDEO_RANGE = new Set<string>(['hdr', 'hlg', 'dv']);
const VALID_CODEC = new Set<string>(['hevc', 'h264', 'av1']);
const VALID_DECADE = new Set<string>(['2020s', '2010s', '2000s', '1990s', 'classic']);

export function parseLibraryQuery(rawQuery?: string | null): LibraryQueryState {
  if (!rawQuery) {
    return { ...DEFAULT_LIBRARY_QUERY };
  }
  const cleaned = rawQuery.startsWith('?') ? rawQuery.slice(1) : rawQuery;
  const params = new URLSearchParams(cleaned);

  const rawKind = (params.get('kind') ?? '').trim().toLowerCase();
  const kind = VALID_LIBRARY_KINDS.has(rawKind) ? (rawKind as ItemKind) : '';

  const rawSort = (params.get('sort') ?? '').trim().toLowerCase();
  const sortBy = VALID_SORT_FIELDS.has(rawSort) ? (rawSort as SortField) : DEFAULT_LIBRARY_QUERY.sortBy;

  const rawDescParam = params.get('desc');
  const rawDesc = rawDescParam !== null ? rawDescParam.trim().toLowerCase() : '';
  const desc =
    rawDesc === '1' || rawDesc === 'true'
      ? true
      : rawDesc === '0' || rawDesc === 'false'
        ? false
        : defaultSortDesc(sortBy);

  const rawStatus = (params.get('status') ?? '').trim().toLowerCase();
  const status = VALID_STATUS.has(rawStatus) ? (rawStatus as LibraryStatusFilter) : '';

  const rawFav = (params.get('fav') ?? '').trim().toLowerCase();
  const favoriteOnly = rawFav === '1' || rawFav === 'true';

  const rawRes = (params.get('res') ?? '').trim();
  const minHeight = VALID_RES.has(rawRes) ? (rawRes as LibraryResolutionFilter) : '';

  const rawRange = (params.get('range') ?? '').trim().toLowerCase();
  const videoRange = VALID_VIDEO_RANGE.has(rawRange) ? (rawRange as LibraryVideoRangeFilter) : '';

  const rawCodec = (params.get('codec') ?? '').trim().toLowerCase();
  const codec = VALID_CODEC.has(rawCodec) ? (rawCodec as LibraryCodecFilter) : '';

  const rawDecade = (params.get('decade') ?? '').trim().toLowerCase();
  const decade = VALID_DECADE.has(rawDecade) ? (rawDecade as LibraryDecadeFilter) : '';

  const genre = (params.get('genre') ?? '').trim();
  const tag = (params.get('tag') ?? '').trim();

  const rawPage = Number.parseInt(params.get('page') ?? '1', 10);
  const page = Number.isSafeInteger(rawPage) && rawPage >= 1 ? rawPage : 1;

  return {
    kind,
    sortBy,
    desc,
    status,
    favoriteOnly,
    minHeight,
    videoRange,
    codec,
    decade,
    genre,
    tag,
    page,
  };
}

export function serializeLibraryQuery(state: LibraryQueryState): string {
  const params = new URLSearchParams();
  if (state.kind) params.set('kind', state.kind);
  if (state.sortBy !== DEFAULT_LIBRARY_QUERY.sortBy) params.set('sort', state.sortBy);
  if (state.desc !== defaultSortDesc(state.sortBy)) params.set('desc', state.desc ? '1' : '0');
  if (state.status) params.set('status', state.status);
  if (state.favoriteOnly) params.set('fav', '1');
  if (state.minHeight) params.set('res', state.minHeight);
  if (state.videoRange) params.set('range', state.videoRange);
  if (state.codec) params.set('codec', state.codec);
  if (state.decade) params.set('decade', state.decade);
  const genre = state.genre.trim();
  if (genre) params.set('genre', genre);
  const tag = state.tag.trim();
  if (tag) params.set('tag', tag);
  if (state.page > 1) params.set('page', String(Math.floor(state.page)));
  return params.toString();
}

export interface SearchQueryState {
  q: string;
  kind?: ItemKind;
}

const VALID_SEARCH_KINDS = new Set<string>(['movie', 'series', 'episode', 'album', 'track']);

export const GENRE_PAGE_SIZE = 40;
export const GENRE_OFFSET_LIMIT = 1_000_000;

export type VideoBrowseKind = 'movie' | 'series';

export function parseBrowseYear(value: string): number | undefined {
  const year = Number(value);
  return /^\d{4}$/.test(value) && year >= 1800 && year <= 2200 ? year : undefined;
}

export interface VideoBrowseState {
  kind?: VideoBrowseKind;
  libraryId?: number;
  genre?: string;
  personId?: number;
  personName?: string;
  year?: number;
  minHeight?: number;
  videoRange?: VideoRange;
  startsWith?: string;
  sortBy?: SortField;
  desc?: boolean;
  page: number;
}

export function parseVideoBrowseQuery(rawQuery?: string, requireBrowseMode = true): VideoBrowseState | null {
  const params = new URLSearchParams(rawQuery);
  if (requireBrowseMode && params.get('browse') !== '1') return null;
  const kind = params.get('kind');
  const libraryId = parsePositiveId(params.get('library_id')) ?? undefined;
  const year = parseBrowseYear(params.get('year') ?? '');
  const minHeight = parsePositiveId(params.get('min_height'));
  const rawRange = (params.get('range') ?? '').trim().toLowerCase();
  const sortBy = params.get('sort_by');
  const prefix = params.get('starts_with')?.toUpperCase();
  return {
    kind: kind === 'movie' || kind === 'series' ? kind : undefined,
    libraryId,
    genre: params.get('genre')?.trim() || undefined,
    personId: parsePositiveId(params.get('person_id')) ?? undefined,
    personName: params.get('person')?.trim().slice(0, 100) || undefined,
    year,
    minHeight: minHeight && VALID_RES.has(String(minHeight)) ? minHeight : undefined,
    videoRange: VALID_VIDEO_RANGE.has(rawRange) ? (rawRange as VideoRange) : undefined,
    startsWith: prefix && /^[A-Z#]$/.test(prefix) ? prefix : undefined,
    sortBy: sortBy && VALID_SORT_FIELDS.has(sortBy) ? sortBy as SortField : undefined,
    desc: params.get('desc') === '1',
    page: Math.min(parsePositiveId(params.get('page')) ?? 1, Math.floor(GENRE_OFFSET_LIMIT / GENRE_PAGE_SIZE) + 1),
  };
}

export function serializeVideoBrowseQuery(state: VideoBrowseState, includeBrowseMode = true): string {
  const params = new URLSearchParams(includeBrowseMode ? { browse: '1' } : undefined);
  if (state.kind) params.set('kind', state.kind);
  if (state.libraryId) params.set('library_id', String(state.libraryId));
  if (state.genre) params.set('genre', state.genre);
  if (state.personId) {
    params.set('person_id', String(state.personId));
    if (state.personName) params.set('person', state.personName);
  }
  if (state.year) params.set('year', String(state.year));
  if (state.minHeight) params.set('min_height', String(state.minHeight));
  if (state.videoRange) params.set('range', state.videoRange);
  if (state.startsWith) params.set('starts_with', state.startsWith);
  if (state.sortBy) params.set('sort_by', state.sortBy);
  if (state.desc) params.set('desc', '1');
  if (state.page > 1) params.set('page', String(state.page));
  return params.toString();
}

export function parseGenreQuery(rawQuery?: string): { genre: string; page: number } | null {
  const params = new URLSearchParams(rawQuery);
  const genre = params.get('genre')?.trim();
  if (!genre) return null;
  const page = parsePositiveId(params.get('page')) ?? 1;
  return { genre, page: Math.min(page, Math.floor(GENRE_OFFSET_LIMIT / GENRE_PAGE_SIZE) + 1) };
}

export function serializeGenreQuery(genre: string, page = 1): string {
  const params = new URLSearchParams({ genre });
  if (page > 1) params.set('page', String(page));
  return params.toString();
}

export function parseSearchQuery(rawQuery?: string | null): SearchQueryState {
  if (!rawQuery) {
    return { q: '' };
  }
  const cleaned = rawQuery.startsWith('?') ? rawQuery.slice(1) : rawQuery;
  const params = new URLSearchParams(cleaned);
  const q = params.get('q') ?? '';
  const rawKind = (params.get('kind') ?? '').trim().toLowerCase();
  const kind = VALID_SEARCH_KINDS.has(rawKind) ? (rawKind as ItemKind) : undefined;
  return { q, kind };
}

export function serializeSearchQuery(state: SearchQueryState): string {
  const params = new URLSearchParams();
  const trimmed = state.q.trim();
  if (trimmed) params.set('q', trimmed);
  if (state.kind && VALID_SEARCH_KINDS.has(state.kind)) params.set('kind', state.kind);
  return params.toString();
}

export function parseItemSeasonQuery(rawQuery?: string | null): number | undefined {
  if (!rawQuery) {
    return undefined;
  }
  const cleaned = rawQuery.startsWith('?') ? rawQuery.slice(1) : rawQuery;
  const params = new URLSearchParams(cleaned);
  return parsePositiveId(params.get('season')) ?? undefined;
}

export function serializeItemSeasonQuery(seasonId?: number | null): string {
  if (typeof seasonId !== 'number' || !Number.isSafeInteger(seasonId) || seasonId <= 0) {
    return '';
  }
  const params = new URLSearchParams();
  params.set('season', String(seasonId));
  return params.toString();
}

/**
 * Bounded LRU cache mapping route hashes to saved vertical scroll offsets.
 */
export class ScrollPositionCache {
  private readonly maxEntries: number;
  private readonly entries = new Map<string, number>();

  constructor(maxEntries = 50) {
    this.maxEntries = Math.max(1, Math.floor(maxEntries));
  }

  save(hash: string, scrollY: number): void {
    if (!hash || !Number.isFinite(scrollY) || scrollY < 0) {
      return;
    }
    const normalizedY = Math.round(scrollY);
    this.entries.delete(hash);
    this.entries.set(hash, normalizedY);
    while (this.entries.size > this.maxEntries) {
      const oldestKey = this.entries.keys().next().value;
      if (oldestKey === undefined) break;
      this.entries.delete(oldestKey);
    }
  }

  get(hash: string): number | undefined {
    return this.entries.get(hash);
  }

  get size(): number {
    return this.entries.size;
  }
}
