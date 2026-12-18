const STORAGE_PREFIX = 'goby.player.recent-searches.v1';
const RECENT_LIMIT = 8;
const SUGGESTION_LIMIT = 6;

export const SEARCH_INPUT_LIMIT = 200;

type StorageReader = Pick<Storage, 'getItem'>;
type StorageWriter = Pick<Storage, 'setItem' | 'removeItem'>;

function storageKey(userId: number) {
  return `${STORAGE_PREFIX}.${userId}`;
}

function uniqueTerms(values: Iterable<unknown>, limit: number, excluded: readonly string[] = []): string[] {
  const seen = new Set(excluded.map((value) => value.toLowerCase()));
  const result: string[] = [];
  for (const value of values) {
    if (typeof value !== 'string') continue;
    const term = value.trim();
    const key = term.toLowerCase();
    if (!term || term.length > SEARCH_INPUT_LIMIT || seen.has(key)) continue;
    seen.add(key);
    result.push(term);
    if (result.length === limit) break;
  }
  return result;
}

export function loadRecentSearches(userId: number, storage?: StorageReader): string[] {
  try {
    const stored: unknown = JSON.parse((storage ?? globalThis.localStorage)?.getItem(storageKey(userId)) ?? 'null');
    return Array.isArray(stored) ? uniqueTerms(stored, RECENT_LIMIT) : [];
  } catch {
    return [];
  }
}

export function saveRecentSearches(userId: number, terms: readonly string[], storage?: StorageWriter) {
  try {
    const store = storage ?? globalThis.localStorage;
    if (terms.length) store?.setItem(storageKey(userId), JSON.stringify(terms));
    else store?.removeItem(storageKey(userId));
  } catch {
    // Search remains usable when history storage is not available.
  }
}

export function rememberSearch(terms: readonly string[], query: string): string[] {
  return uniqueTerms([query, ...terms], RECENT_LIMIT);
}

export function suggestSearchTitles(titles: readonly string[], query: string, recent: readonly string[]): string[] {
  return uniqueTerms(titles, SUGGESTION_LIMIT, [query.trim(), ...recent]);
}
