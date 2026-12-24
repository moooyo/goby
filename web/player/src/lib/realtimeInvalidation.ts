import type { QueryKey } from '@goby/shared/queryCache';
import type { RealtimeEvent } from '@goby/shared/generated/v1Types';

export const PLAYER_INVALIDATION_KEYS: readonly QueryKey[] = [
  'home',
  'library',
  'library-tab-counts',
  'collections',
  'item',
  'search-genres',
  'item-recommendations',
  'viewing-statistics',
  'recent-viewing',
  'search-browse',
];

export function libraryScopeQueryKey(libraryId: number): readonly ['library', string] {
  return ['library', `lib-${libraryId}`] as const;
}

/**
 * Computes the minimal set of QueryCache keys to invalidate for a native player
 * SSE event, scoping to the affected item/library whenever payload IDs are
 * present and avoiding active background refetches while in `#/play`.
 */
export function resolvePlayerRealtimeInvalidationKeys(
  event: Pick<RealtimeEvent, 'type' | 'item_id' | 'item_ids' | 'library_id' | 'library_deleted'>,
  currentPage: string,
): readonly QueryKey[] {
  const isCategoryView = currentPage === 'movies' || currentPage === 'series';

  if (event.type === 'playstate_changed') {
    if (currentPage === 'play') {
      return [];
    }
    const keys: QueryKey[] = ['home', 'viewing-statistics', 'recent-viewing'];
    if (currentPage === 'item') keys.push('item-recommendations');
    if (currentPage === 'favorites') keys.push(['library', 'favorites']);
    if (currentPage === 'search') keys.push('search-genres', 'search-browse');
    const ids = collectPositiveIds(event.item_id, event.item_ids);
    if (ids.length > 0 && ids.length <= 20) {
      for (const id of ids) {
        keys.push(['item', id]);
      }
    } else if (ids.length > 20 || !event.library_id) {
      keys.push('item');
    }
    if (isCategoryView) {
      keys.push('library', 'library-tab-counts');
    } else if (event.library_id && event.library_id > 0) {
      keys.push(
        libraryScopeQueryKey(event.library_id),
        ['library', 'cat-movie'],
        ['library', 'cat-series'],
        'library-tab-counts',
      );
    }
    return keys;
  }

  if (event.type === 'catalog_changed') {
    if (currentPage === 'play') {
      // Mark 'home' stale only; homeQuery is disabled while playing so zero
      // network requests fire during active playback, and exiting `#/play`
      // immediately refreshes fresh home data.
      return ['home'];
    }
    if (event.library_deleted) {
      return PLAYER_INVALIDATION_KEYS;
    }
    const ids = collectPositiveIds(event.item_id, event.item_ids);
    const hasLib = Boolean(event.library_id && event.library_id > 0);
    if (!hasLib && ids.length === 0) {
      return PLAYER_INVALIDATION_KEYS;
    }
    const keys: QueryKey[] = [
      'home',
      'search-genres',
      'item-recommendations',
      'viewing-statistics',
      'recent-viewing',
      'search-browse',
    ];
    if (isCategoryView) {
      keys.push('library', 'library-tab-counts');
    } else {
      if (currentPage === 'favorites') keys.push(['library', 'favorites']);
      if (hasLib) {
        keys.push(
          libraryScopeQueryKey(event.library_id!),
          ['library', 'cat-movie'],
          ['library', 'cat-series'],
          'library-tab-counts',
        );
      }
    }
    if (ids.length > 0 && ids.length <= 20) {
      for (const id of ids) {
        keys.push(['item', id]);
      }
    } else if (ids.length > 20) {
      keys.push('item');
    }
    return keys;
  }

  return [];
}

function collectPositiveIds(
  single: number | undefined,
  many: readonly number[] | undefined,
): number[] {
  const out: number[] = [];
  if (single && single > 0) {
    out.push(single);
  }
  if (many) {
    for (const id of many) {
      if (id > 0 && !out.includes(id)) {
        out.push(id);
      }
    }
  }
  return out;
}
