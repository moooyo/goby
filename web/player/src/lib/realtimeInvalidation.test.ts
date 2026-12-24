import assert from 'node:assert/strict';
import test from 'node:test';
import { QueryCache } from '@goby/shared/queryCache';
import {
  PLAYER_INVALIDATION_KEYS,
  resolvePlayerRealtimeInvalidationKeys,
} from './realtimeInvalidation.ts';

test('resolvePlayerRealtimeInvalidationKeys scopes catalog_changed and playstate_changed to payload IDs', () => {
  // An individual playstate update refreshes the personal aggregate and the affected item.
  assert.deepEqual(
    resolvePlayerRealtimeInvalidationKeys(
      { type: 'playstate_changed', item_id: 42 },
      'home',
    ),
    ['home', 'viewing-statistics', 'recent-viewing', ['item', 42]],
  );

  // Catalog changes align library keys to ['library', 'lib-${id}'] and invalidate search-browse.
  assert.deepEqual(
    resolvePlayerRealtimeInvalidationKeys(
      { type: 'catalog_changed', library_id: 7, item_ids: [101, 102] },
      'library',
    ),
    [
      'home',
      'search-genres',
      'item-recommendations',
      'viewing-statistics',
      'recent-viewing',
      'search-browse',
      ['library', 'lib-7'],
      ['library', 'cat-movie'],
      ['library', 'cat-series'],
      'library-tab-counts',
      ['item', 101],
      ['item', 102],
    ],
  );

  assert.deepEqual(
    resolvePlayerRealtimeInvalidationKeys(
      { type: 'playstate_changed', item_id: 42, library_id: 7 },
      'favorites',
    ),
    [
      'home',
      'viewing-statistics',
      'recent-viewing',
      ['library', 'favorites'],
      ['item', 42],
      ['library', 'lib-7'],
      ['library', 'cat-movie'],
      ['library', 'cat-series'],
      'library-tab-counts',
    ],
  );

  // Category views (#/movies, #/series) invalidate the full 'library' prefix and tab counts.
  assert.deepEqual(
    resolvePlayerRealtimeInvalidationKeys(
      { type: 'playstate_changed', item_id: 42 },
      'movies',
    ),
    ['home', 'viewing-statistics', 'recent-viewing', ['item', 42], 'library', 'library-tab-counts'],
  );

  // Search view invalidates 'search-browse' (not dead 'video-browse').
  assert.deepEqual(
    resolvePlayerRealtimeInvalidationKeys(
      { type: 'playstate_changed', item_id: 42 },
      'search',
    ),
    ['home', 'viewing-statistics', 'recent-viewing', 'search-genres', 'search-browse', ['item', 42]],
  );

  assert.deepEqual(
    resolvePlayerRealtimeInvalidationKeys({ type: 'playstate_changed', item_id: 42 }, 'item'),
    ['home', 'viewing-statistics', 'recent-viewing', 'item-recommendations', ['item', 42]],
  );

  // Library deletion falls back to full invalidation.
  assert.deepEqual(
    resolvePlayerRealtimeInvalidationKeys(
      { type: 'catalog_changed', library_id: 7, library_deleted: true },
      'home',
    ),
    PLAYER_INVALIDATION_KEYS,
  );

  // While actively in #/play, playstate_changed is suppressed and catalog_changed only marks home stale.
  assert.deepEqual(
    resolvePlayerRealtimeInvalidationKeys(
      { type: 'playstate_changed', item_id: 42 },
      'play',
    ),
    [],
  );
  assert.deepEqual(
    resolvePlayerRealtimeInvalidationKeys(
      { type: 'catalog_changed', library_id: 7, item_id: 42 },
      'play',
    ),
    ['home'],
  );
});

test('realtime invalidation keys match LibraryPage, FavoritesPage, and SearchPage QueryCache keys without touching sibling libraries', () => {
  const cache = new QueryCache({ defaultStaleTimeMs: 60_000 });
  cache.setQueryData(['library', 'lib-7', 'sort_by=added_at'], { items: [] });
  cache.setQueryData(['library', 'lib-99', 'sort_by=added_at'], { items: [] });
  cache.setQueryData(['library', 'cat-movie', 'sort_by=added_at'], { items: [] });
  cache.setQueryData(['library', 'favorites', 'all'], { items: [] });
  cache.setQueryData(['search-browse', '["movie",0,"",0,0,0,""]'], { items: [] });

  const keys = resolvePlayerRealtimeInvalidationKeys(
    { type: 'catalog_changed', library_id: 7, item_id: 42 },
    'library',
  );
  cache.invalidateMany(keys);

  assert.equal(cache.isFresh(['library', 'lib-7', 'sort_by=added_at']), false);
  assert.equal(cache.isFresh(['library', 'cat-movie', 'sort_by=added_at']), false);
  assert.equal(cache.isFresh(['search-browse', '["movie",0,"",0,0,0,""]']), false);
  assert.equal(
    cache.isFresh(['library', 'lib-99', 'sort_by=added_at']),
    true,
    'unrelated library must remain fresh',
  );
});
