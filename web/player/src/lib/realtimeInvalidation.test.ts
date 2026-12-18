import assert from 'node:assert/strict';
import test from 'node:test';
import { resolvePlayerRealtimeInvalidationKeys } from './realtimeInvalidation.ts';

test('resolvePlayerRealtimeInvalidationKeys scopes catalog_changed and playstate_changed to payload IDs', () => {
  // An individual playstate update refreshes the personal aggregate and the affected item.
  assert.deepEqual(
    resolvePlayerRealtimeInvalidationKeys(
      { type: 'playstate_changed', item_id: 42 },
      'home',
    ),
    ['home', 'viewing-statistics', 'recent-viewing', ['item', 42]],
  );

  // Catalog changes also refresh aggregate and cross-library discovery queries.
  assert.deepEqual(
    resolvePlayerRealtimeInvalidationKeys(
      { type: 'catalog_changed', library_id: 7, item_ids: [101, 102] },
      'library',
    ),
    ['home', 'search-genres', 'item-recommendations', 'viewing-statistics', 'recent-viewing', 'video-browse', ['library', 7], ['item', 101], ['item', 102]],
  );

  assert.deepEqual(
    resolvePlayerRealtimeInvalidationKeys(
      { type: 'playstate_changed', item_id: 42, library_id: 7 },
      'favorites',
    ),
    ['home', 'viewing-statistics', 'recent-viewing', ['library', 'favorites'], ['item', 42], ['library', 7]],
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
    ['home', 'library', 'collections', 'item', 'search-genres', 'item-recommendations', 'viewing-statistics', 'recent-viewing', 'video-browse'],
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
