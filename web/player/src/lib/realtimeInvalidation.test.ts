import assert from 'node:assert/strict';
import test from 'node:test';
import { resolvePlayerRealtimeInvalidationKeys } from './realtimeInvalidation.ts';

test('resolvePlayerRealtimeInvalidationKeys scopes catalog_changed and playstate_changed to payload IDs', () => {
  // Single-item playstate update invalidates only home + that item (not collections or all libraries).
  assert.deepEqual(
    resolvePlayerRealtimeInvalidationKeys(
      { type: 'playstate_changed', item_id: 42 },
      'home',
    ),
    ['home', ['item', 42]],
  );

  // Library-scoped catalog_changed invalidates only home + that library + listed items.
  assert.deepEqual(
    resolvePlayerRealtimeInvalidationKeys(
      { type: 'catalog_changed', library_id: 7, item_ids: [101, 102] },
      'library',
    ),
    ['home', 'search-genres', ['library', 7], ['item', 101], ['item', 102]],
  );

  assert.deepEqual(
    resolvePlayerRealtimeInvalidationKeys(
      { type: 'playstate_changed', item_id: 42, library_id: 7 },
      'favorites',
    ),
    ['home', ['library', 'favorites'], ['item', 42], ['library', 7]],
  );

  // Library deletion falls back to full invalidation.
  assert.deepEqual(
    resolvePlayerRealtimeInvalidationKeys(
      { type: 'catalog_changed', library_id: 7, library_deleted: true },
      'home',
    ),
    ['home', 'library', 'collections', 'item', 'search-genres'],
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
