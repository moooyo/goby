const PROVIDER = 'https://ddplay-api.7o7o.cc/cors/https://api.dandanplay.net/api/v2';
const MAX_CANDIDATES = 200;
const MAX_COMMENTS = 20_000;
const MAX_COMMENT_LENGTH = 200;
const MAX_COMMENT_TIME = 24 * 60 * 60;
const PATH_PREFIX = /^(?:[\\/]|\.\.?[\\/]|[a-z]:[\\/]|(?:https?|file|smb|nfs|ftp|magnet):)/iu;
const VIDEO_EXTENSION = /\.(?:3gp|asf|avi|flv|iso|m2ts|m4v|mkv|mov|mp[4g]|mpeg|ogv|rmvb?|strm|ts|vob|webm|wmv)$/iu;
const HASH = /^[\da-f]{32,64}$/iu;

interface DanmakuMedia {
  readonly key: string;
  readonly title: string;
  readonly tmdbId?: number;
}

export type DanmakuTarget = DanmakuMedia & (
  | { readonly kind: 'movie' }
  | { readonly kind: 'episode'; readonly seasonNumber?: number; readonly episodeNumber?: number }
);

export interface DanmakuCandidate {
  readonly episodeId: number;
  readonly animeTitle: string;
  readonly episodeTitle: string;
}

export interface DanmakuComment {
  readonly time: number;
  readonly text: string;
  readonly color: string;
  readonly mode: 'scroll' | 'top' | 'bottom';
}

export interface DanmakuSearchQuery {
  readonly title: string;
  readonly episodeNumber?: number;
}

interface SearchResult {
  readonly candidates: readonly DanmakuCandidate[];
  readonly automatic: DanmakuCandidate | null;
}

function record(value: unknown): Record<string, unknown> | undefined {
  return value !== null && typeof value === 'object' ? value as Record<string, unknown> : undefined;
}

function isNumber(value: unknown, min: number): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value >= min;
}

function normalizeTitle(title: string): string {
  return title.normalize('NFKC').toLowerCase().replace(/[\p{P}\s]+/gu, ' ').trim();
}

function animeContext(title: string): { title: string; season?: number } {
  const normalized = normalizeTitle(title);
  const suffix = /(?:\s+(?:season\s*|s)(\d+)|\s*第\s*(\d+)\s*[季期])$/u.exec(normalized);
  return suffix && suffix.index > 0
    ? { title: normalized.slice(0, suffix.index), season: Number(suffix[1] ?? suffix[2]) }
    : { title: normalized };
}

function episodeContext(title: string): { number: number; season?: number } | null {
  const normalized = title.normalize('NFKC').trim().toLowerCase();
  const explicit = /^(?:s(?:eason\s*)?(\d+)\s*e(?:p(?:isode)?\s*)?\s*(\d+)(?=$|[\s:\-–—]|[.。](?!\d))|第\s*(\d+)\s*[季期]\s*第\s*(\d+)\s*[集话話回])/u.exec(normalized);
  if (explicit) return { season: Number(explicit[1] ?? explicit[3]), number: Number(explicit[2] ?? explicit[4]) };
  const episode = /^(?:第\s*(\d+)\s*[集话話回]|(?:e(?:p(?:isode)?)?\s*)?(\d+)(?=$|[\s:\-–—]|[.。](?!\d)))/u.exec(normalized);
  return episode ? { number: Number(episode[1] ?? episode[2]) } : null;
}

function matchesTarget(animeTitle: string, episodeTitle: string, anime: Record<string, unknown>, target: DanmakuTarget): boolean {
  const targetTitle = normalizeTitle(target.title);
  if (!targetTitle) return false;
  if (isNumber(target.tmdbId, 1) && isNumber(anime.tmdbId, 1) && anime.tmdbId !== target.tmdbId) return false;
  const type = typeof anime.type === 'string' ? anime.type.toLowerCase() : undefined;
  if (target.kind === 'movie') {
    if (normalizeTitle(animeTitle) !== targetTitle) return false;
    const label = normalizeTitle(episodeTitle);
    if (/\b(?:trailer|teaser|preview|special|pv|extra|bonus)\b|预告|預告|特典|花絮|番外/u.test(label)) return false;
    return type === 'movie' || (type === undefined && /^(?:movie|电影|電影|剧场版|劇場版)$/u.test(label));
  }
  if (type !== undefined && !['tvseries', 'web', 'tv'].includes(type)) return false;
  if (!isNumber(target.seasonNumber, 1) || !isNumber(target.episodeNumber, 1)) return false;
  const work = animeContext(animeTitle);
  if (work.title !== targetTitle && normalizeTitle(animeTitle) !== targetTitle) return false;
  const episode = episodeContext(episodeTitle);
  if (!episode || episode.number !== target.episodeNumber) return false;
  if (work.season !== undefined && work.season !== target.seasonNumber) return false;
  if (episode.season !== undefined && episode.season !== target.seasonNumber) return false;
  // An unnumbered parent title can match season one, but cannot establish a later season.
  return target.seasonNumber === 1 || work.season !== undefined || episode.season !== undefined;
}

function normalizeSearch(payload: unknown, target?: DanmakuTarget): SearchResult {
  const response = record(payload);
  if (response?.success === false || !Array.isArray(response?.animes)) throw new Error('Invalid danmaku search response');
  const candidates: DanmakuCandidate[] = [];
  const seen = new Set<number>();
  let automatic: DanmakuCandidate | null = null;
  let ambiguous = false;
  for (const rawAnime of response.animes) {
    const anime = record(rawAnime);
    if (!anime || typeof anime.animeTitle !== 'string' || !Array.isArray(anime.episodes)) continue;
    for (const rawEpisode of anime.episodes) {
      const episode = record(rawEpisode);
      if (!episode || !isNumber(episode.episodeId, 1) || typeof episode.episodeTitle !== 'string' || seen.has(episode.episodeId)) continue;
      if (candidates.length === MAX_CANDIDATES) return { candidates, automatic: null };
      const candidate = {
        episodeId: episode.episodeId,
        animeTitle: anime.animeTitle.trim().slice(0, MAX_COMMENT_LENGTH),
        episodeTitle: episode.episodeTitle.trim().slice(0, MAX_COMMENT_LENGTH),
      };
      if (!candidate.animeTitle || !candidate.episodeTitle) continue;
      candidates.push(candidate);
      seen.add(candidate.episodeId);
      if (target && matchesTarget(anime.animeTitle, episode.episodeTitle, anime, target)) {
        if (automatic) ambiguous = true;
        automatic = candidate;
      }
    }
  }
  return { candidates, automatic: ambiguous ? null : automatic };
}

export function normalizeDanmakuComments(payload: unknown): readonly DanmakuComment[] {
  const response = record(payload);
  if (response?.success === false || !Array.isArray(response?.comments)) throw new Error('Invalid danmaku comment response');
  const comments: DanmakuComment[] = [];
  for (const rawComment of response.comments) {
    const comment = record(rawComment);
    if (!comment || typeof comment.p !== 'string' || typeof comment.m !== 'string') continue;
    const [timestamp, modeCode, rgb] = comment.p.split(',', 3);
    if (!/^\d+(?:\.\d+)?$/u.test(timestamp) || !/^\d{1,8}$/u.test(rgb)) continue;
    const time = Number(timestamp);
    const color = Number(rgb);
    const mode = modeCode === '1' ? 'scroll' : modeCode === '5' ? 'top' : modeCode === '4' ? 'bottom' : null;
    if (time > MAX_COMMENT_TIME || color > 0xffffff || !mode) continue;
    const text = comment.m.replace(/[\u0000-\u001f\u007f]+/gu, ' ').trim().slice(0, MAX_COMMENT_LENGTH).replace(/[\uD800-\uDBFF]$/u, '').trimEnd();
    if (!text) continue;
    comments.push({ time, mode, text, color: `#${color.toString(16).padStart(6, '0')}` });
    if (comments.length === MAX_COMMENTS) break;
  }
  return comments.sort((a, b) => a.time - b.time);
}

async function get(path: string, params: URLSearchParams, signal: AbortSignal): Promise<unknown> {
  const response = await fetch(`${PROVIDER}/${path}?${params}`, {
    signal,
    credentials: 'omit',
    referrerPolicy: 'no-referrer',
    redirect: 'error',
    headers: { Accept: 'application/json' },
  });
  if (!response.ok) throw new Error(`Danmaku provider returned HTTP ${response.status}`);
  return response.json();
}

export async function searchDanmaku(target: DanmakuTarget, signal: AbortSignal, manual?: DanmakuSearchQuery): Promise<SearchResult> {
  const title = (manual?.title ?? target.title).trim();
  // Only metadata titles belong in a provider query, including user-entered replacements.
  if (!title || title.length > 200 || PATH_PREFIX.test(title) || title.includes('\\') || VIDEO_EXTENSION.test(title) || HASH.test(title)) {
    throw new Error('A media title is required for danmaku search');
  }
  const params = new URLSearchParams({ anime: title });
  if (target.kind === 'episode') {
    const episodeNumber = manual ? manual.episodeNumber : target.episodeNumber;
    if (isNumber(episodeNumber, 0)) params.set('episode', String(episodeNumber));
  }
  if (!manual && isNumber(target.tmdbId, 1)) {
    params.set('tmdbId', String(target.tmdbId));
    params.set('tmdbIdType', target.kind === 'movie' ? '1' : '0');
  }
  return normalizeSearch(await get('search/episodes', params, signal), manual ? undefined : target);
}

export async function fetchDanmakuComments(episodeId: number, signal: AbortSignal): Promise<readonly DanmakuComment[]> {
  if (!isNumber(episodeId, 1)) throw new Error('Invalid danmaku episode ID');
  const params = new URLSearchParams({ withRelated: 'true', chConvert: '1' });
  return normalizeDanmakuComments(await get(`comment/${episodeId}`, params, signal));
}
